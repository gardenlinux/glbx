package build

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// This file is the shared, CycloneDX-opinionated helper library that every
// artifact's SBOM writer builds on. A writer works in Go-native terms — "this
// build consumes these inputs and these tools and produces these outputs, and the
// outputs have these relations" — and this layer turns that into the concrete
// CycloneDX 1.6 JSON document described in doc/src/concepts/sbom.md. The helpers are
// deliberately not a general CycloneDX abstraction: they encode exactly the glbx
// shapes, bom-ref scheme and cross-document contract that the concept chapter fixes.
//
// The model, in CycloneDX terms:
//   - The build is an ACTION, not a thing. It is a `formulation` workflow/task with
//     taskTypes:["build"]; its consumed inputs/tools and produced outputs are the
//     workflow's `inputs`/`outputs`. There is no component that "is" the build, and
//     no `metadata.component` subject.
//   - The outputs and materials are THINGS: CycloneDX `components`. glbx does not
//     assert what kind of software any of them is, so every component is typed `file`
//     (a packaged artifact, a source-by-coordinates entry, the manifest) — the one
//     exception is a build environment, which is a `container`. A source entry carries
//     a glbx:purpose=source property and its coordinates (PURL / vcs ref) but no hash.
//   - Standing THING→THING relations that outlive the build action (a rootfs payload
//     contains its shipped packages, a .deb has its control stanza and its static
//     links, an image contains a rootfs payload, a validation output is a byte copy
//     of a producer output) are CycloneDX `dependencies` edges — untyped directed
//     ref→dependsOn.
//
// The one invariant everything leans on: a BOM's serialNumber is a pure function of
// (namespace, output-manifest hash), and a component/action bom-ref is a pure
// function of its element path. That lets a consumer reference a producer's elements
// with a byte-identical BOM-Link URN without the two ever coordinating — see
// serialNumberFor and bomLink.

const (
	cdxBOMFormat  = "CycloneDX"
	cdxSpecVer    = "1.6"
	cdxEpoch      = "1970-01-01T00:00:00Z"
	cdxAgentName  = "glbx"
	glbxVendor    = "gardenlinux"
	debVendor     = "debian"
	cdxMediaType  = "application/vnd.cyclonedx+json"
	hashAlgSHA256 = "SHA-256"
)

// buildTypeNS prefixes the build-type vocabulary value carried on the build
// workflow's glbx:build:typeUri property. The <kind> suffix (debian-pkg-build,
// tooling-pkg-build, rootfs, image, debian-binary-pkg) is the glbx build-type
// vocabulary.
const buildTypeNS = "urn:glbx:gardenlinux.io/glbx/build-types/"

// buildRef is the bom-ref / uid of the build workflow (the build action).
const buildRef = "artifact-build"

// cdxDoc is a document under construction for one artifact result. A writer records
// the build action's inputs/tools/outputs and the containment relations, then calls
// marshal. The namespace + output-manifest hash are fixed at construction; they fold
// into the BOM serialNumber, and every local bom-ref is a plain element path.
type cdxDoc struct {
	namespace string
	manifest  objstore.Hash // M: this result's output-manifest hash
	hasBuild  bool          // addArtifactBuild has been called

	// byRef holds every emitted component object keyed by bom-ref; order preserves
	// insertion for stable output among siblings before sorting.
	byRef map[string]map[string]any
	order []string

	// nestUnder[child] = parent records containment (CycloneDX component nesting:
	// the child is a sub-component "included in" the parent — NOT a dependency).
	// A component with no entry is top-level.
	nestUnder map[string]string
	children  map[string][]string // parent -> ordered child refs

	// ancestorOf[output] = producerProxyRef records a byte-copy re-emission: the
	// output's pedigree.ancestors is the producer component (see relate copiedTo).
	ancestorOf map[string]string

	// The build action (a formulation workflow). buildInputs/buildOutputs are the
	// resourceReference `ref` strings the workflow consumes / produces, each a local
	// bom-ref. Sets dedup by value.
	buildType    string
	arch         string
	buildName    string
	buildInputs  []string
	buildOutputs []string
	inSeen       map[string]bool
	outSeen      map[string]bool

	toolName string
}

// newCDXDoc starts a document for a result in a namespace, keyed by its
// output-manifest hash.
func newCDXDoc(namespace string, manifest objstore.Hash) *cdxDoc {
	return &cdxDoc{
		namespace:  namespace,
		manifest:   manifest,
		byRef:      map[string]map[string]any{},
		nestUnder:  map[string]string{},
		children:   map[string][]string{},
		ancestorOf: map[string]string{},
		inSeen:     map[string]bool{},
		outSeen:    map[string]bool{},
		toolName:   cdxAgentName,
	}
}

// --- identity: serialNumber and BOM-Link ----------------------------------

// serialNumberFor derives a document's serialNumber UUID directly from its SBOM
// object-store map key K(A,M) = ConcatHash(sbomSeed, namespace, M) — the same hash
// the store uses to address the document. The UUID is a version-8 RFC-4122 encoding
// of the first 16 bytes of that key. A consumer recomputes a producer's serialNumber
// from (namespace, N) alone (via the same map key), so cross-document BOM-Links need
// no coordination, and the serialNumber is scoped by the one SBOM seed, nothing extra.
// M is also carried verbatim elsewhere (the `manifest` component's hash, and the
// glbx:import:manifest property on any proxy), so this 122-bit fold never loses M.
func serialNumberFor(namespace string, manifest objstore.Hash) string {
	key := artifact.SBOMMapKey(namespace, manifest).String()
	b, _ := hex.DecodeString(key[:32]) // first 16 bytes of K(A,M)
	// Version 8 (0b1000) in the high nibble of byte 6, RFC-4122 variant (0b10) in
	// the high bits of byte 8.
	b[6] = (b[6] & 0x0f) | 0x80
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b)
	return fmt.Sprintf("urn:uuid:%s-%s-%s-%s-%s", s[0:8], s[8:12], s[12:16], s[16:20], s[20:32])
}

// serialNumber is this document's own serialNumber.
func (d *cdxDoc) serialNumber() string { return serialNumberFor(d.namespace, d.manifest) }

// bomLinkVersion is the version segment a CycloneDX BOM-Link URN grammar requires
// (`urn:cdx:<uuid>/<version>#<ref>`, version matching [1-9][0-9]*). glbx has no
// document-revision concept — a document's identity is its serialNumber, already a
// deterministic function of (namespace, M) via the SBOM map key — so this is a fixed,
// inert constant, never bumped and never ordered. It exists only because the URN
// grammar mandates a positive integer here; the BOM itself carries no top-level
// `version` field.
const bomLinkVersion = "1"

// bomLink mints the BOM-Link element URN that references bom-ref `ref` inside the
// BOM for (namespace, producer): urn:cdx:<uuid>/<bomLinkVersion>#<ref>, where the
// uuid is the bare serialNumber UUID. This is the pure function at the heart of
// cross-document consistency.
func (d *cdxDoc) bomLink(producer objstore.Hash, ref string) string {
	uuid := strings.TrimPrefix(serialNumberFor(d.namespace, producer), "urn:uuid:")
	return "urn:cdx:" + uuid + "/" + bomLinkVersion + "#" + ref
}

// bomRef returns an element path unchanged — the local bom-ref IS the element path
// (e.g. "outputs/fixture.deb"). Kept as a method so writers read uniformly.
func (d *cdxDoc) bomRef(path string) string { return path }

// segEscape percent-encodes a single path segment so names like "control:fixture"
// survive as one identifiable bom-ref segment (control%3Afixture), identically on
// both sides of a cross-document reference.
func segEscape(s string) string {
	esc := url.PathEscape(s)
	esc = strings.ReplaceAll(esc, "/", "%2F")
	esc = strings.ReplaceAll(esc, ":", "%3A")
	return esc
}

// --- the build action and component constructors --------------------------

// addAgent records the creator tool name (metadata.tools). The agent is not a graph
// node in CycloneDX; the returned ref is a convenience and is never wired.
func (d *cdxDoc) addAgent() string {
	d.toolName = cdxAgentName
	return "agent"
}

// addArtifactBuild records the build action: a formulation workflow with
// taskTypes:["build"], bom-ref/uid "artifact-build", carrying the result name and
// the build type/arch as properties. It does NOT create a component — the build is
// an action, not a thing. The output-manifest is emitted as a `file` component and
// recorded as a build output (its hash is M). agentID is accepted for writer-call
// parity and ignored. Returns buildRef, the handle writers pass to relate().
func (d *cdxDoc) addArtifactBuild(kind, arch, name, agentID string) string {
	_ = agentID
	d.hasBuild = true
	d.buildType = kind
	d.arch = arch
	d.buildName = name

	manRef := d.bomRef("manifest")
	d.addComponent(map[string]any{
		"type":    "file",
		"bom-ref": manRef,
		"name":    "glbx output manifest",
		"hashes":  hashBlock(d.manifest),
		"properties": []map[string]any{
			{"name": "glbx:purpose", "value": "manifest"},
		},
	})
	// The build produces the manifest.
	d.relate(buildRef, "hasOutput", manRef, "")
	return buildRef
}

// debPackage adds a `file` component for a Debian binary .deb: name, version,
// architecture-bearing PURL (vendor-selectable), and the archive checksum. glbx does
// not assert whether the package is an app or a library; `file` + the PURL is the
// honest, minimal claim. Returns the bom-ref.
func (d *cdxDoc) debPackage(path, name, version, arch, vendor string, deb objstore.Hash) string {
	ref := d.bomRef(path)
	d.addComponent(map[string]any{
		"type":    "file",
		"bom-ref": ref,
		"name":    name,
		"version": version,
		"purl":    purl(vendor, name, version, arch),
		"hashes":  hashBlock(deb),
	})
	return ref
}

// sourcePackage adds a source-by-coordinates component: a source package named by
// PURL (arch=source) with no file bytes. glbx does not assert the nature of the
// package, so it is typed `file` (the uniform "nature not claimed" type) with
// glbx:purpose=source and no hash.
func (d *cdxDoc) sourcePackage(path, name, version, vendor string) string {
	ref := d.bomRef(path)
	d.addComponent(map[string]any{
		"type":       "file",
		"bom-ref":    ref,
		"name":       name,
		"version":    version,
		"purl":       purl(vendor, name, version, "source"),
		"properties": []map[string]any{{"name": "glbx:purpose", "value": "source"}},
	})
	return ref
}

// fileElement adds a `file` component identified by name and a byte checksum.
func (d *cdxDoc) fileElement(path, name string, hash objstore.Hash) string {
	ref := d.bomRef(path)
	d.addComponent(map[string]any{
		"type":    "file",
		"bom-ref": ref,
		"name":    name,
		"hashes":  hashBlock(hash),
	})
	return ref
}

// outputFile adds a `file` component with a checksum (rootfs/image file outputs).
func (d *cdxDoc) outputFile(path, name string, hash objstore.Hash) string {
	return d.fileElement(path, name, hash)
}

// gitPackagingElement adds the source-by-coordinates component describing a Debian
// packaging directory by a VCS externalReference (git+<repo>@<commit>#<subdir>); the
// @<commit> and #<subdir> parts are omitted when empty.
func (d *cdxDoc) gitPackagingElement(path, name, repo, commit, subdir string) string {
	ref := d.bomRef(path)
	locator := "git+" + repo
	if commit != "" {
		locator += "@" + commit
	}
	if subdir != "" {
		locator += "#" + subdir
	}
	d.addComponent(map[string]any{
		"type":    "file",
		"bom-ref": ref,
		"name":    name,
		"properties": []map[string]any{
			{"name": "glbx:purpose", "value": "source"},
		},
		"externalReferences": []map[string]any{
			{"type": "vcs", "url": locator},
		},
	})
	return ref
}

// environment adds a `container` component grouping the packages present in one
// build environment. role is the element-path segment; purpose, when non-empty, is
// recorded as a glbx property.
func (d *cdxDoc) environment(role, name, purpose string) string {
	ref := d.bomRef("environment/" + role)
	obj := map[string]any{
		"type":    "container",
		"bom-ref": ref,
		"name":    name,
	}
	if purpose != "" {
		obj["properties"] = []map[string]any{{"name": "glbx:purpose", "value": purpose}}
	}
	d.addComponent(obj)
	return ref
}

// payload adds the logical-filesystem component a rootfs archive expands to, typed
// `file`-generic like the other packaged artifacts, marked with a glbx purpose.
func (d *cdxDoc) payload(name string) string {
	ref := d.bomRef("payload")
	d.addComponent(map[string]any{
		"type":       "file",
		"bom-ref":    ref,
		"name":       name,
		"properties": []map[string]any{{"name": "glbx:purpose", "value": "filesystemImage"}},
	})
	return ref
}

// --- relations: build-action I/O, containment (nesting), byte-copy -------

// relate records a relationship the writer expresses with an SPDX-style verb. glbx
// models almost nothing as a CycloneDX dependency (`dependsOn`); the verbs map to the
// mechanism that is actually true:
//
//   - build-action I/O (an endpoint is the build): hasInput / usesTool / configures
//     become workflow `inputs`, hasOutput becomes a workflow `output`.
//   - containment / assembly: contains / hasMetadata / hasStaticLink / expandsTo nest
//     the `to` component INSIDE the `from` component (CycloneDX component nesting —
//     "included in", explicitly not a dependency).
//   - byte-copy re-emission: copiedTo records the `from` producer element as a
//     pedigree ancestor of the `to` re-emitted output.
//
// hasStaticLink additionally stamps glbx:relationship=static-link on the nested
// component. scope is unused.
func (d *cdxDoc) relate(from, relType, to, scope string) {
	_ = scope
	switch relType {
	case "hasInput", "usesTool", "configures":
		consumed := to
		if to == buildRef {
			consumed = from // configures: recipe -> build
		}
		d.addBuildInput(consumed)
	case "hasOutput":
		d.addBuildOutput(to)
	case "contains", "hasMetadata", "expandsTo":
		d.nest(from, to)
	case "hasStaticLink":
		d.flagProperty(to, "glbx:relationship", "static-link")
		d.nest(from, to)
	case "copiedTo":
		// `from` is the producer element (an import proxy); `to` is our re-emitted
		// output. Record the producer as a pedigree ancestor of the output.
		d.ancestorOf[to] = from
	default:
		// No other verb is emitted; ignore defensively rather than invent an edge.
	}
}

// nest records that child is a sub-component of parent (CycloneDX nesting). A child
// may be nested under only one parent; the first wins.
func (d *cdxDoc) nest(parent, child string) {
	if _, done := d.nestUnder[child]; done {
		return
	}
	d.nestUnder[child] = parent
	d.children[parent] = append(d.children[parent], child)
}

func (d *cdxDoc) addBuildInput(ref string) {
	if d.inSeen[ref] {
		return
	}
	d.inSeen[ref] = true
	d.buildInputs = append(d.buildInputs, ref)
}

func (d *cdxDoc) addBuildOutput(ref string) {
	if d.outSeen[ref] {
		return
	}
	d.outSeen[ref] = true
	d.buildOutputs = append(d.buildOutputs, ref)
}

// flagProperty appends a name/value property to an already-added component.
func (d *cdxDoc) flagProperty(ref, name, value string) {
	c := d.byRef[ref]
	if c == nil {
		return
	}
	props, _ := c["properties"].([]map[string]any)
	for _, p := range props {
		if p["name"] == name && p["value"] == value {
			return
		}
	}
	c["properties"] = append(props, map[string]any{"name": name, "value": value})
}

// --- cross-document references --------------------------------------------

// importProxy declares a local proxy `component` standing in for a foreign producer
// element, to be used as a nested child (containment) or a pedigree ancestor. The
// proxy's bom-ref is "imports/<N>/<path>"; its `bom` externalReference carries the
// BOM-Link to the real element and (when found) pins the producer document by hash.
// The producer manifest hash N is carried verbatim as a glbx:import:manifest property
// for the closure walker. Returns the proxy bom-ref.
//
// When !found (producer SBOM unresolvable in this namespace) the proxy and BOM-Link
// are still emitted (the URN is a pure function of namespace, N, path) but the hashes
// are dropped and glbx:import:unavailable is set.
func (d *cdxDoc) importProxy(producer objstore.Hash, path string, docChecksum objstore.Hash, found bool) string {
	proxyRef := "imports/" + producer.String() + "/" + path
	if _, ok := d.byRef[proxyRef]; ok {
		return proxyRef
	}
	extRef := map[string]any{"type": "bom", "url": d.bomLink(producer, path)}
	props := []map[string]any{
		{"name": "glbx:import:manifest", "value": producer.String()},
		{"name": "glbx:import:element", "value": path},
	}
	if found {
		extRef["hashes"] = hashBlock(docChecksum)
	} else {
		props = append(props, map[string]any{"name": "glbx:import:unavailable", "value": "true"})
	}
	d.addComponent(map[string]any{
		"type":               "file",
		"bom-ref":            proxyRef,
		"name":               path,
		"properties":         props,
		"externalReferences": []map[string]any{extRef},
	})
	return proxyRef
}

// --- assembly -------------------------------------------------------------

// addComponent registers a component object by bom-ref (idempotent on repeat).
func (d *cdxDoc) addComponent(obj map[string]any) {
	ref, _ := obj["bom-ref"].(string)
	if ref == "" || d.byRef[ref] != nil {
		return
	}
	d.byRef[ref] = obj
	d.order = append(d.order, ref)
}

// marshal finalizes the document: metadata (epoch timestamp, glbx tool, no subject
// component), the component assembly tree (nesting = containment), pedigree ancestors
// for byte copies, and the build action as a formulation workflow. No `dependencies`
// are emitted — glbx models containment and build I/O, not runtime depends.
// Deterministic ordering throughout. Called once, last.
func (d *cdxDoc) marshal() ([]byte, error) {
	if !d.hasBuild {
		return nil, fmt.Errorf("cyclonedx document has no build action")
	}

	// Apply pedigree ancestors: the re-emitted output carries the producer component
	// (the proxy) as a pedigree ancestor, and that proxy is consumed from the flat
	// set (it lives inside the output's pedigree, not at top level).
	consumedAsAncestor := map[string]bool{}
	for out, anc := range d.ancestorOf {
		oc := d.byRef[out]
		ac := d.byRef[anc]
		if oc == nil || ac == nil {
			continue
		}
		ped, _ := oc["pedigree"].(map[string]any)
		if ped == nil {
			ped = map[string]any{}
			oc["pedigree"] = ped
		}
		anclist, _ := ped["ancestors"].([]map[string]any)
		ped["ancestors"] = append(anclist, ac)
		consumedAsAncestor[anc] = true
	}

	// Build the component assembly tree: top-level = components with no parent and not
	// consumed as a pedigree ancestor; each parent gets a nested `components` array.
	var build func(ref string) map[string]any
	build = func(ref string) map[string]any {
		c := d.byRef[ref]
		kids := append([]string(nil), d.children[ref]...)
		sort.Strings(kids)
		var nested []map[string]any
		for _, k := range kids {
			if consumedAsAncestor[k] {
				continue
			}
			nested = append(nested, build(k))
		}
		if len(nested) > 0 {
			c["components"] = nested
		}
		return c
	}
	topRefs := make([]string, 0, len(d.order))
	for _, ref := range d.order {
		if _, nested := d.nestUnder[ref]; nested {
			continue
		}
		if consumedAsAncestor[ref] {
			continue
		}
		topRefs = append(topRefs, ref)
	}
	sort.Strings(topRefs)
	comps := make([]map[string]any, 0, len(topRefs))
	for _, ref := range topRefs {
		comps = append(comps, build(ref))
	}

	// No top-level `version` field: it is optional in CycloneDX and would imply a
	// document-revision concept glbx does not have (identity is already scoped by the
	// artifact and SBOM seeds). The only version that must exist is the constant in a
	// BOM-Link URN, whose grammar requires one — see bomLink / bomLinkVersion.
	out := map[string]any{
		"bomFormat":    cdxBOMFormat,
		"specVersion":  cdxSpecVer,
		"serialNumber": d.serialNumber(),
		"metadata": map[string]any{
			"timestamp": cdxEpoch,
			"tools": map[string]any{
				"components": []map[string]any{
					{"type": "application", "name": d.toolName},
				},
			},
			"properties": []map[string]any{
				{"name": "glbx:sbom:type", "value": "build"},
			},
		},
		"components":  comps,
		"formulation": []map[string]any{d.buildFormula()},
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal cyclonedx: %w", err)
	}
	b = append(b, '\n')
	return b, nil
}

// buildFormula renders the build action as a CycloneDX formula holding one workflow
// (taskTypes:["build"]) whose inputs/outputs are the consumed and produced resources.
func (d *cdxDoc) buildFormula() map[string]any {
	inputs := make([]map[string]any, 0, len(d.buildInputs))
	ins := append([]string(nil), d.buildInputs...)
	sort.Strings(ins)
	for _, r := range ins {
		inputs = append(inputs, map[string]any{"resource": resourceRef(r)})
	}
	outputs := make([]map[string]any, 0, len(d.buildOutputs))
	outs := append([]string(nil), d.buildOutputs...)
	sort.Strings(outs)
	for _, r := range outs {
		outputs = append(outputs, map[string]any{"resource": resourceRef(r)})
	}

	workflow := map[string]any{
		"bom-ref":   buildRef,
		"uid":       d.buildName,
		"name":      d.buildName,
		"taskTypes": []string{"build"},
		"properties": []map[string]any{
			{"name": "glbx:build:type", "value": d.buildType},
			{"name": "glbx:build:arch", "value": d.arch},
			{"name": "glbx:build:typeUri", "value": buildTypeNS + d.buildType},
		},
	}
	if len(inputs) > 0 {
		workflow["inputs"] = inputs
	}
	if len(outputs) > 0 {
		workflow["outputs"] = outputs
	}
	return map[string]any{
		"bom-ref":   "formula/" + buildRef,
		"workflows": []map[string]any{workflow},
	}
}

// resourceRef builds a CycloneDX resourceReferenceChoice from a ref string that is
// either a local bom-ref or a cross-document BOM-Link URN; both are valid `ref`
// values (refLinkType | bomLinkElementType).
func resourceRef(ref string) map[string]any {
	return map[string]any{"ref": ref}
}

// --- small value helpers --------------------------------------------------

func hashBlock(h objstore.Hash) []map[string]any {
	return []map[string]any{
		{"alg": hashAlgSHA256, "content": h.String()},
	}
}

func purl(vendor, name, version, arch string) string {
	return fmt.Sprintf("pkg:deb/%s/%s@%s?arch=%s", vendor, name, version, arch)
}

// producerManifest resolves a dependency artifact's output-manifest hash N and the
// checksum D of its CycloneDX document in this namespace, for cross-document
// references. found=false (D undefined, no error) means the producer's SBOM is not
// resolvable in this namespace (cache-only or other-namespace); N is still returned
// so the caller can mint the BOM-Link. A hard error means the producer has no output
// manifest at all.
func producerManifest(a artifact.Artifact, store *objstore.Store, namespace string) (manifest, docChecksum objstore.Hash, found bool, err error) {
	m, _, err := a.OutputRefs(store)
	if err != nil {
		return objstore.Hash{}, objstore.Hash{}, false, fmt.Errorf("%s output refs: %w", a.Key(), err)
	}
	key := artifact.SBOMMapKey(namespace, m)
	dc, err := store.Map.Get(key)
	if err != nil {
		return m, objstore.Hash{}, false, nil
	}
	return m, dc, true, nil
}
