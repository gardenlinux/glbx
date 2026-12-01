package build

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// mustWrite writes content to path, creating parent dirs.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// storeManifestAndSBOM mimics the engine's post-build path for one artifact: it
// folds provenance into the outputs, writes the manifest blob + identity→manifest
// map entry, invokes the artifact's SBOM writer with a fully populated
// SBOMContext, and stores the SBOM blob under its map key. It returns the
// output-manifest hash and the serialized CycloneDX document. Inputs are the
// resolved build inputs the writer may consult.
func storeManifestAndSBOM(t *testing.T, store *objstore.Store, a artifact.Artifact, outputs []artifact.Output, inputs map[string]objstore.Hash) (objstore.Hash, []byte) {
	t.Helper()
	identity, err := a.Identity()
	if err != nil {
		t.Fatalf("%s identity: %v", a.Key(), err)
	}
	manifestHash := storeSerializedManifest(t, store, outputs)
	if err := store.Map.Set(identity, manifestHash, false); err != nil {
		t.Fatalf("set manifest map: %v", err)
	}
	doc, err := a.SBOM(artifact.SBOMContext{
		Ctx:       context.Background(),
		Store:     store,
		Inputs:    inputs,
		Outputs:   outputs,
		Identity:  identity,
		Manifest:  manifestHash,
		Namespace: "localhost",
	})
	if err != nil {
		t.Fatalf("%s SBOM: %v", a.Key(), err)
	}
	blobHash, err := store.Blobs.Store(strings.NewReader(string(doc)))
	if err != nil {
		t.Fatalf("store sbom blob: %v", err)
	}
	if err := store.Map.Set(artifact.SBOMMapKey("localhost", manifestHash), blobHash, false); err != nil {
		t.Fatalf("set sbom map: %v", err)
	}
	return manifestHash, doc
}

func storeSerializedManifest(t *testing.T, store *objstore.Store, outputs []artifact.Output) objstore.Hash {
	t.Helper()
	h, err := store.Blobs.Store(strings.NewReader(artifact.SerializeManifest(outputs)))
	if err != nil {
		t.Fatalf("store manifest: %v", err)
	}
	return h
}

// --- CycloneDX parse helpers ---------------------------------------------

// cdxProp is one name/value property on a component or the BOM metadata.
type cdxProp struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// cdxExtRef is one externalReference entry (we only care about bom-type links and
// their pinned hashes).
type cdxExtRef struct {
	Type   string `json:"type"`
	URL    string `json:"url"`
	Hashes []struct {
		Alg     string `json:"alg"`
		Content string `json:"content"`
	} `json:"hashes"`
}

// cdxComp is a parsed CycloneDX component. Components nest (contains/includes) via
// Components, and a byte-copy re-emission records its source in Pedigree.Ancestors.
type cdxComp struct {
	Type               string      `json:"type"`
	BomRef             string      `json:"bom-ref"`
	Name               string      `json:"name"`
	Version            string      `json:"version"`
	Purl               string      `json:"purl"`
	Properties         []cdxProp   `json:"properties"`
	ExternalReferences []cdxExtRef `json:"externalReferences"`
	Hashes             []struct {
		Alg     string `json:"alg"`
		Content string `json:"content"`
	} `json:"hashes"`
	Components []cdxComp `json:"components"`
	Pedigree   *struct {
		Ancestors []cdxComp `json:"ancestors"`
	} `json:"pedigree"`
}

// cdxResource is a workflow input/output resourceReference ({ resource: { ref } }).
type cdxResource struct {
	Resource struct {
		Ref string `json:"ref"`
	} `json:"resource"`
}

// cdxWorkflow is the build action: taskTypes + inputs/outputs by resource ref.
type cdxWorkflow struct {
	BomRef     string        `json:"bom-ref"`
	UID        string        `json:"uid"`
	Name       string        `json:"name"`
	TaskTypes  []string      `json:"taskTypes"`
	Inputs     []cdxResource `json:"inputs"`
	Outputs    []cdxResource `json:"outputs"`
	Properties []cdxProp     `json:"properties"`
}

// cdxFormula holds workflows.
type cdxFormula struct {
	BomRef    string        `json:"bom-ref"`
	Workflows []cdxWorkflow `json:"workflows"`
}

// cdxBOM is a minimal parse of a serialized CycloneDX BOM for assertions.
type cdxBOM struct {
	BomFormat    string `json:"bomFormat"`
	SpecVersion  string `json:"specVersion"`
	SerialNumber string `json:"serialNumber"`
	Version      int    `json:"version"`
	Metadata     struct {
		Component  cdxComp   `json:"component"`
		Properties []cdxProp `json:"properties"`
		Tools      struct {
			Components []cdxComp `json:"components"`
		} `json:"tools"`
	} `json:"metadata"`
	Components  []cdxComp    `json:"components"`
	Formulation []cdxFormula `json:"formulation"`
}

func parseCDX(t *testing.T, doc []byte) cdxBOM {
	t.Helper()
	var b cdxBOM
	if err := json.Unmarshal(doc, &b); err != nil {
		t.Fatalf("parse cyclonedx: %v\n%s", err, doc)
	}
	if b.BomFormat != "CycloneDX" || b.SpecVersion != "1.6" {
		t.Fatalf("not a CycloneDX 1.6 BOM: format=%q ver=%q", b.BomFormat, b.SpecVersion)
	}
	if len(b.Components) == 0 {
		t.Fatalf("cyclonedx has no components: %s", doc)
	}
	return b
}

// walkComps visits every component in the tree (top-level, nested components, and
// pedigree ancestors), calling fn with the parent bom-ref ("" for top-level).
func walkComps(cs []cdxComp, parent string, fn func(parent string, c cdxComp)) {
	for _, c := range cs {
		fn(parent, c)
		walkComps(c.Components, c.BomRef, fn)
		if c.Pedigree != nil {
			walkComps(c.Pedigree.Ancestors, c.BomRef, fn)
		}
	}
}

// bomRefs returns the set of every bom-ref present anywhere in the component tree.
func (b cdxBOM) bomRefs() map[string]bool {
	out := map[string]bool{}
	walkComps(b.Components, "", func(_ string, c cdxComp) {
		if c.BomRef != "" {
			out[c.BomRef] = true
		}
	})
	return out
}

// comp returns the component with the given bom-ref from anywhere in the tree.
func (b cdxBOM) comp(ref string) (cdxComp, bool) {
	var found cdxComp
	ok := false
	walkComps(b.Components, "", func(_ string, c cdxComp) {
		if !ok && c.BomRef == ref {
			found, ok = c, true
		}
	})
	return found, ok
}

// nests reports whether `child` is nested directly inside `parent` (a contains /
// includes / assembly relation, NOT a dependency).
func (b cdxBOM) nests(parent, child string) bool {
	hit := false
	walkComps(b.Components, "", func(p string, c cdxComp) {
		if p == parent && c.BomRef == child {
			hit = true
		}
	})
	return hit
}

// ancestorOf reports whether `ancestor` is a pedigree ancestor of component `ref`.
func (b cdxBOM) ancestorOf(ref, ancestor string) bool {
	c, ok := b.comp(ref)
	if !ok || c.Pedigree == nil {
		return false
	}
	for _, a := range c.Pedigree.Ancestors {
		if a.BomRef == ancestor {
			return true
		}
	}
	return false
}

// buildWorkflow returns the single build workflow (the build action).
func (b cdxBOM) buildWorkflow(t *testing.T) cdxWorkflow {
	t.Helper()
	for _, f := range b.Formulation {
		for _, w := range f.Workflows {
			for _, tt := range w.TaskTypes {
				if tt == "build" {
					return w
				}
			}
		}
	}
	t.Fatalf("no build workflow in formulation")
	return cdxWorkflow{}
}

// buildConsumes reports whether the build action has a workflow input with the
// given resource ref (a local bom-ref or a BOM-Link URN).
func (b cdxBOM) buildConsumes(t *testing.T, ref string) bool {
	for _, in := range b.buildWorkflow(t).Inputs {
		if in.Resource.Ref == ref {
			return true
		}
	}
	return false
}

// buildProduces reports whether the build action has a workflow output with the ref.
func (b cdxBOM) buildProduces(t *testing.T, ref string) bool {
	for _, o := range b.buildWorkflow(t).Outputs {
		if o.Resource.Ref == ref {
			return true
		}
	}
	return false
}

// prop returns the first value of the named property on a component, or "".
func (c cdxComp) prop(name string) string {
	for _, p := range c.Properties {
		if p.Name == name {
			return p.Value
		}
	}
	return ""
}

// bomLinkOf returns the BOM-Link URL and whether the component pins producer hashes.
func (c cdxComp) bomLink() (url string, pinned bool, hash string) {
	for _, e := range c.ExternalReferences {
		if e.Type == "bom" {
			if len(e.Hashes) > 0 {
				return e.URL, true, e.Hashes[0].Content
			}
			return e.URL, false, ""
		}
	}
	return "", false, ""
}

// serialNumberFor mirrors the generator's deterministic serialNumber fold so tests
// can predict a producer's BOM-Link without hardcoding UUIDs.
func testSerialUUID(namespace string, m objstore.Hash) string {
	sn := serialNumberFor(namespace, m)
	return strings.TrimPrefix(sn, "urn:uuid:")
}

// TestSBOMCrossDocumentURIConsistency builds a source package and its binary
// validation through the real writers and asserts the binary document references
// the source document's output element by a byte-identical BOM-Link, pins the
// source document by checksum, and records the copiedTo/hasInput edges against it.
func TestSBOMCrossDocumentURIConsistency(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "pkgs", "fixture")
	writeSourcePkg(t, srcDir, "Source: fixture\nPackage: fixture\n", "")

	src := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "fixture", PkgDir: srcDir, Arch: "amd64", Store: store})
	bin := src.Binary("fixture")
	bin.depsResolved = true // no deps; skip build.yml resolution

	// Plant the source build's outputs: fixture.deb + control:fixture.
	debBlob, _ := store.Blobs.Store(strings.NewReader("fake deb bytes"))
	ctlBlob := storeControl(t, store, "Package: fixture\nVersion: 1\nArchitecture: all\nStatic-Built-Using: go-helper (= 1.2), bundled-lib (= 3.0)\n")
	srcOutputs := []artifact.Output{
		{Name: "fixture.deb", Hash: debBlob},
		{Name: "control:fixture", Hash: ctlBlob},
	}
	srcManifest, srcDoc := storeManifestAndSBOM(t, store, src, srcOutputs, nil)

	// The binary re-emits the same blobs; its inputs come from the source build.
	binInputs := map[string]objstore.Hash{"fixture.deb": debBlob, "control:fixture": ctlBlob}
	binOutputs := []artifact.Output{
		{Name: "fixture.deb", Hash: debBlob},
		{Name: "control:fixture", Hash: ctlBlob},
	}
	_, binDoc := storeManifestAndSBOM(t, store, bin, binOutputs, binInputs)

	sg := parseCDX(t, srcDoc)
	bg := parseCDX(t, binDoc)

	// The source document minted its .deb output under the bom-ref "outputs/fixture.deb".
	if _, ok := sg.comp("outputs/fixture.deb"); !ok {
		t.Fatalf("source doc missing its own output component outputs/fixture.deb")
	}

	// The binary document must carry a local proxy for the source .deb whose BOM-Link
	// targets the producer's bom-ref, computed from the producer's deterministic
	// serialNumber, and pin the source document's bytes by checksum.
	proxyRef := "imports/" + srcManifest.String() + "/outputs/fixture.deb"
	proxy, ok := bg.comp(proxyRef)
	if !ok {
		t.Fatalf("binary doc missing import proxy %s; comps=%v", proxyRef, bg.bomRefs())
	}
	wantLink := "urn:cdx:" + testSerialUUID("localhost", srcManifest) + "/1#outputs/fixture.deb"
	link, pinned, hash := proxy.bomLink()
	if link != wantLink {
		t.Errorf("proxy BOM-Link = %q, want %q", link, wantLink)
	}
	if !pinned {
		t.Errorf("proxy must pin the producer document bytes (hashes present)")
	}
	if hash != sha256HexBytes(srcDoc) {
		t.Errorf("pinned source-doc checksum = %s, want %s (sha256 of source doc bytes)", hash, sha256HexBytes(srcDoc))
	}
	// The proxy must carry the producer manifest hash verbatim for closure walking.
	if got := proxy.prop("glbx:import:manifest"); got != srcManifest.String() {
		t.Errorf("proxy glbx:import:manifest = %q, want %q", got, srcManifest.String())
	}

	// The binary build ACTION must consume that proxy as a workflow input, and the
	// re-emitted output must record the proxy as a pedigree ancestor (byte copy).
	if !bg.buildConsumes(t, proxyRef) {
		t.Errorf("binary build action does not consume %s as a workflow input", proxyRef)
	}
	if !bg.ancestorOf("outputs/fixture.deb", proxyRef) {
		t.Errorf("binary output outputs/fixture.deb missing pedigree ancestor %s", proxyRef)
	}

	// Static-link components must be nested inside the source build's .deb (contains),
	// each flagged as a static link — not modeled as a dependency.
	for _, decl := range []struct{ name, ver string }{{"bundled-lib", "3.0"}, {"go-helper", "1.2"}} {
		link := "static-link/" + decl.name + "/" + decl.ver
		if !sg.nests("outputs/fixture.deb", link) {
			t.Errorf("source doc: %s not nested inside outputs/fixture.deb", link)
		}
		c, ok := sg.comp(link)
		if !ok {
			t.Fatalf("source doc missing static-link component %s", link)
		}
		if c.prop("glbx:relationship") != "static-link" {
			t.Errorf("static-link component %s missing glbx:relationship=static-link property", link)
		}
	}
}

// TestSBOMRootfsImportsBinaryOutputs builds a binary package then a rootfs over
// it, and asserts the rootfs document's payload depends on the binary's own
// .deb output element by a cross-document proxy + BOM-Link.
func TestSBOMRootfsImportsBinaryOutputs(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "pkgs", "glibc")
	writeSourcePkg(t, srcDir, "Source: glibc\nPackage: libc6\n", "")

	src := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "glibc", PkgDir: srcDir, Arch: "amd64", Store: store})
	bin := src.Binary("libc6")
	bin.depsResolved = true

	debBlob, _ := store.Blobs.Store(strings.NewReader("libc6 deb"))
	ctlBlob := storeControl(t, store, "Package: libc6\nVersion: 2.40-1\nArchitecture: amd64\n")
	outs := []artifact.Output{{Name: "libc6.deb", Hash: debBlob}, {Name: "control:libc6", Hash: ctlBlob}}
	storeManifestAndSBOM(t, store, src, outs, nil)
	binManifest, _ := storeManifestAndSBOM(t, store, bin, outs, map[string]objstore.Hash{"libc6.deb": debBlob, "control:libc6": ctlBlob})

	rootfs := newRootfsDirect("base", "amd64", []*debianBinaryPkg{bin}, store)
	rootfsTar, _ := store.Blobs.Store(strings.NewReader("rootfs tar bytes"))
	rootfsOuts := []artifact.Output{{Name: "rootfs.tar.gz", Hash: rootfsTar}}
	rootfsInputs := map[string]objstore.Hash{"libc6.deb": debBlob, "control:libc6": ctlBlob}
	_, rfsDoc := storeManifestAndSBOM(t, store, rootfs, rootfsOuts, rootfsInputs)

	rg := parseCDX(t, rfsDoc)
	proxyRef := "imports/" + binManifest.String() + "/outputs/libc6.deb"
	// The payload INCLUDES the shipped package (nesting), not depends on it.
	if !rg.nests("payload", proxyRef) {
		t.Errorf("rootfs payload does not include binary output proxy %s (nesting)", proxyRef)
	}
	// The rootfs.tar.gz contains (expands to) the payload — nested.
	if !rg.nests("outputs/rootfs.tar.gz", "payload") {
		t.Errorf("rootfs tar does not contain payload (nesting)")
	}
	// The proxy carries the binary's BOM-Link.
	proxy, ok := rg.comp(proxyRef)
	if !ok {
		t.Fatalf("rootfs doc missing import proxy %s", proxyRef)
	}
	wantLink := "urn:cdx:" + testSerialUUID("localhost", binManifest) + "/1#outputs/libc6.deb"
	if link, _, _ := proxy.bomLink(); link != wantLink {
		t.Errorf("proxy BOM-Link = %q, want %q", link, wantLink)
	}
}

// TestSBOMImageContainsIncludedImage builds two images where one includes the
// other (disk includes initrd) and asserts the including image's output depends on
// the included image's output element by a cross-document proxy.
func TestSBOMImageContainsIncludedImage(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()

	mkType := func(name string) string {
		dir := filepath.Join(root, "images.d", name)
		mustWrite(t, filepath.Join(dir, "build"), "#!/bin/sh\n")
		mustWrite(t, filepath.Join(dir, "conf.yml"), "type: "+name+"\n")
		return dir
	}

	srcDir := filepath.Join(root, "pkgs", "base-files")
	writeSourcePkg(t, srcDir, "Source: base-files\nPackage: base-files\n", "")
	src := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "base-files", PkgDir: srcDir, Arch: "amd64", Store: store})
	bin := src.Binary("base-files")
	bin.depsResolved = true
	debBlob, _ := store.Blobs.Store(strings.NewReader("bf deb"))
	ctlBlob := storeControl(t, store, "Package: base-files\nVersion: 1\nArchitecture: amd64\n")
	bfOuts := []artifact.Output{{Name: "base-files.deb", Hash: debBlob}, {Name: "control:base-files", Hash: ctlBlob}}
	storeManifestAndSBOM(t, store, src, bfOuts, nil)
	storeManifestAndSBOM(t, store, bin, bfOuts, map[string]objstore.Hash{"base-files.deb": debBlob, "control:base-files": ctlBlob})

	rootfs := newRootfsDirect("base", "amd64", []*debianBinaryPkg{bin}, store)
	rootfsTar, _ := store.Blobs.Store(strings.NewReader("rootfs tar"))
	storeManifestAndSBOM(t, store, rootfs, []artifact.Output{{Name: "rootfs.tar.gz", Hash: rootfsTar}}, map[string]objstore.Hash{"base-files.deb": debBlob, "control:base-files": ctlBlob})

	initrd := newImage(ImageConfig{Name: "initrd", Arch: "amd64", TypeDir: mkType("initrd"), Rootfs: rootfs, BaseDir: root, Store: store})
	initrdBlob, _ := store.Blobs.Store(strings.NewReader("initrd image bytes"))
	initrdManifest, _ := storeManifestAndSBOM(t, store, initrd, []artifact.Output{{Name: imageOutputName, Hash: initrdBlob}}, map[string]objstore.Hash{"rootfs.tar.gz": rootfsTar})

	disk := newImage(ImageConfig{Name: "disk", Arch: "amd64", TypeDir: mkType("disk"), Rootfs: rootfs, BaseDir: root, Store: store})
	disk.setInputs([]imageInput{{label: "initrd", imageDep: initrd}})
	diskBlob, _ := store.Blobs.Store(strings.NewReader("disk image bytes"))
	_, diskDoc := storeManifestAndSBOM(t, store, disk, []artifact.Output{{Name: imageOutputName, Hash: diskBlob}}, map[string]objstore.Hash{"rootfs.tar.gz": rootfsTar, imageOutputName: initrdBlob})

	dg := parseCDX(t, diskDoc)
	diskImgRef := "outputs/" + segEscape(imageOutputName)
	initrdProxyRef := "imports/" + initrdManifest.String() + "/outputs/" + segEscape(imageOutputName)
	// The disk image output CONTAINS the included initrd image (nesting), not depends.
	if !dg.nests(diskImgRef, initrdProxyRef) {
		t.Errorf("disk image output does not contain included initrd image proxy %s (nesting)", initrdProxyRef)
	}
}

// storeManifestOnly writes an artifact's identity→manifest map entry (as a cache
// hit / cross-namespace pull would leave it) WITHOUT storing its SBOM document or
// SBOM map entry. It returns the output-manifest hash. A consumer SBOM that imports
// this producer must then resolve the manifest but find no document checksum.
func storeManifestOnly(t *testing.T, store *objstore.Store, a artifact.Artifact, outputs []artifact.Output) objstore.Hash {
	t.Helper()
	identity, err := a.Identity()
	if err != nil {
		t.Fatalf("%s identity: %v", a.Key(), err)
	}
	manifestHash := storeSerializedManifest(t, store, outputs)
	if err := store.Map.Set(identity, manifestHash, false); err != nil {
		t.Fatalf("set manifest map: %v", err)
	}
	return manifestHash
}

// TestSBOMImportUndefinedWhenProducerSBOMMissing covers the cache-hit / cross-
// namespace case: the producer's manifest resolves but its SBOM document is not in
// the local store under this namespace. The consumer SBOM must still build; the
// cross-document reference must survive as a proxy with the BOM-Link URN, no pinned
// hashes, a glbx:import:unavailable property, and every structural edge unchanged.
func TestSBOMImportUndefinedWhenProducerSBOMMissing(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "pkgs", "glibc")
	writeSourcePkg(t, srcDir, "Source: glibc\nPackage: libc6\n", "")

	src := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "glibc", PkgDir: srcDir, Arch: "amd64", Store: store})
	bin := src.Binary("libc6")
	bin.depsResolved = true

	debBlob, _ := store.Blobs.Store(strings.NewReader("libc6 deb"))
	ctlBlob := storeControl(t, store, "Package: libc6\nVersion: 2.40-1\nArchitecture: amd64\n")
	srcOuts := []artifact.Output{{Name: "libc6.deb", Hash: debBlob}, {Name: "control:libc6", Hash: ctlBlob}}
	// Give the binary validation byte-distinct outputs so its output-manifest hash
	// differs from the source build's: the test helpers do not fold provenance, so
	// identical outputs would collide on one shared SBOM map key.
	binDebBlob, _ := store.Blobs.Store(strings.NewReader("libc6 deb (binary validation re-emit)"))
	binOuts := []artifact.Output{{Name: "libc6.deb", Hash: binDebBlob}, {Name: "control:libc6", Hash: ctlBlob}}
	storeManifestAndSBOM(t, store, src, srcOuts, nil)
	binManifest := storeManifestOnly(t, store, bin, binOuts)

	rootfs := newRootfsDirect("base", "amd64", []*debianBinaryPkg{bin}, store)
	rootfsTar, _ := store.Blobs.Store(strings.NewReader("rootfs tar bytes"))
	rootfsOuts := []artifact.Output{{Name: "rootfs.tar.gz", Hash: rootfsTar}}
	rootfsInputs := map[string]objstore.Hash{"libc6.deb": binDebBlob, "control:libc6": ctlBlob}

	// The rootfs SBOM must generate without error despite the missing producer SBOM.
	_, rfsDoc := storeManifestAndSBOM(t, store, rootfs, rootfsOuts, rootfsInputs)
	rg := parseCDX(t, rfsDoc)

	proxyRef := "imports/" + binManifest.String() + "/outputs/libc6.deb"
	proxy, ok := rg.comp(proxyRef)
	if !ok {
		t.Fatalf("rootfs doc dropped the import proxy %s; comps=%v", proxyRef, rg.bomRefs())
	}
	// BOM-Link present; NO pinned hashes; unavailable property set.
	link, pinned, _ := proxy.bomLink()
	wantLink := "urn:cdx:" + testSerialUUID("localhost", binManifest) + "/1#outputs/libc6.deb"
	if link != wantLink {
		t.Errorf("undefined-import proxy BOM-Link = %q, want %q", link, wantLink)
	}
	if pinned {
		t.Errorf("undefined-import proxy must NOT pin producer bytes")
	}
	if proxy.prop("glbx:import:unavailable") != "true" {
		t.Errorf("undefined-import proxy must carry glbx:import:unavailable=true: %+v", proxy.Properties)
	}

	// Structure is unchanged by the missing producer: the payload still INCLUDES the
	// proxy (nesting), and the build action still consumes it (workflow input).
	if !rg.nests("payload", proxyRef) {
		t.Errorf("rootfs payload must still include %s (nesting)", proxyRef)
	}
	if !rg.buildConsumes(t, proxyRef) {
		t.Errorf("rootfs build action must still consume %s as a workflow input", proxyRef)
	}
}
