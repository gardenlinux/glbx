package build

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// TestGenerateWorkedExample is a documentation-generation harness, not an
// assertion test. It reconstructs the SBOM concept chapter's worked example
// (a `fixture` source build on amd64 and its binary validation) through the REAL
// writers and dumps the two serialized CycloneDX documents plus every relevant
// hash to $GLBX_CDX_DUMP_DIR, so the docs can be updated from generated reality.
//
// It only runs when GLBX_CDX_DUMP_DIR is set; otherwise it is skipped so it never
// perturbs the normal suite.
func TestGenerateWorkedExample(t *testing.T) {
	dumpDir := os.Getenv("GLBX_CDX_DUMP_DIR")
	if dumpDir == "" {
		t.Skip("set GLBX_CDX_DUMP_DIR to regenerate the worked-example docs")
	}
	if err := os.MkdirAll(dumpDir, 0755); err != nil {
		t.Fatal(err)
	}

	store := newStore(t)

	// A git checkout so the packaging externalReference is deterministic. We pin the
	// repo via GLBX_SBOM_SOURCE_REPO and create one commit so HEAD is stable-ish; the
	// commit hash is recorded in the dump for the doc.
	root := t.TempDir()
	run := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=glbx", "GIT_AUTHOR_EMAIL=glbx@example.org",
			"GIT_COMMITTER_NAME=glbx", "GIT_COMMITTER_EMAIL=glbx@example.org",
			"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	run(root, "init", "-q", "-b", "main")

	srcDir := filepath.Join(root, "pkgs", "fixture")
	// control with a static-built-using so the static-link edge appears.
	writeSourcePkg(t, srcDir,
		"Source: fixture\nPackage: fixture\n",
		"sources:\n  - file: \"fixture_1.orig.tar.xz\"\n    sha256: \"bca208062fe3df8d9852f3747a7463c7c28f3369155dc8453d3aa7672b9d4ada\"\n",
	)
	// build.yml so a recipe file is pinned.
	mustWrite(t, filepath.Join(srcDir, "build.yml"), "build_profiles: []\n")

	// build-deps.yml pinning exactly one tool, dpkg, whose .deb we plant in the store.
	dpkgDeb := buildMinimalDeb(t, "dpkg", "1.22.11", "amd64")
	dpkgHash, err := store.Blobs.Store(strings.NewReader(string(dpkgDeb)))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(srcDir, "build-deps.yml"),
		"tools:\n  - name: dpkg\n    version: \"1.22.11\"\n    files:\n      - arch: amd64\n        sha256: \""+dpkgHash.String()+"\"\n",
	)

	run(root, "add", "-A")
	run(root, "commit", "-q", "-m", "fixture")
	commit := run(root, "rev-parse", "HEAD")

	t.Setenv("GLBX_SBOM_SOURCE_REPO", "https://git.example.org/gardenlinux/recipes.git")

	src := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "fixture", PkgDir: srcDir, Arch: "amd64", Store: store})
	bin := src.Binary("fixture")
	bin.depsResolved = true

	// Source build outputs: fixture.deb (arch=all, version 1) + control with static link.
	debBytes := "fixture deb bytes"
	debBlob, _ := store.Blobs.Store(strings.NewReader(debBytes))
	ctlBlob := storeControl(t, store,
		"Package: fixture\nVersion: 1\nArchitecture: all\nStatic-Built-Using: go-helper (= 1.2)\n")
	payload := []artifact.Output{
		{Name: "fixture.deb", Hash: debBlob},
		{Name: "control:fixture", Hash: ctlBlob},
	}
	// Fold the reserved .glbx-provenance output exactly as the engine does, so the
	// source build and the binary validation get DISTINCT output-manifest hashes
	// even though their payload bytes are identical — the real cross-document shape.
	srcOutputs := withProvenanceForDoc(t, store, src, payload)
	binOutputs := withProvenanceForDoc(t, store, bin, payload)

	srcManifest, srcDoc := storeManifestAndSBOM(t, store, src, srcOutputs, nil)

	binInputs := map[string]objstore.Hash{"fixture.deb": debBlob, "control:fixture": ctlBlob}
	binManifest, binDoc := storeManifestAndSBOM(t, store, bin, binOutputs, binInputs)

	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dumpDir, name), b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("source.cdx.json", srcDoc)
	write("binary.cdx.json", binDoc)

	meta := strings.Join([]string{
		"source_manifest=" + srcManifest.String(),
		"binary_manifest=" + binManifest.String(),
		"source_doc_sha256=" + sha256HexBytes(srcDoc),
		"binary_doc_sha256=" + sha256HexBytes(binDoc),
		"source_serial=" + serialNumberFor("localhost", srcManifest),
		"binary_serial=" + serialNumberFor("localhost", binManifest),
		"deb_sha256=" + debBlob.String(),
		"control_sha256=" + ctlBlob.String(),
		"dpkg_deb_sha256=" + dpkgHash.String(),
		"git_commit=" + commit,
		"",
	}, "\n")
	write("meta.txt", []byte(meta))
	t.Logf("wrote worked-example dump to %s", dumpDir)
}

// withProvenanceForDoc appends the reserved .glbx-provenance output to a build's
// payload, mirroring the engine's withProvenance so the harness reproduces real
// output-manifest hashes (distinct per build history). The blob body is the same
// deterministic JSON the engine stores: {"identity":"<id>","target":"<key>"}.
func withProvenanceForDoc(t *testing.T, store *objstore.Store, a artifact.Artifact, payload []artifact.Output) []artifact.Output {
	t.Helper()
	identity, err := a.Identity()
	if err != nil {
		t.Fatalf("%s identity: %v", a.Key(), err)
	}
	body, err := json.Marshal(struct {
		Identity string `json:"identity"`
		Target   string `json:"target"`
	}{Identity: identity.String(), Target: a.Key()})
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Blobs.Store(strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	out := append([]artifact.Output(nil), payload...)
	out = append(out, artifact.Output{Name: artifact.ProvenanceOutputName, Hash: h})
	return out
}

// buildMinimalDeb builds a tiny but real .deb (dpkg-deb --build) with the given
// control fields, returning its bytes. Used only by the doc-generation harness.
// It is made reproducible (SOURCE_DATE_EPOCH + fixed file mtimes + root owner) so
// the worked-example hashes in the docs stay stable across regenerations.
func buildMinimalDeb(t *testing.T, name, version, arch string) []byte {
	t.Helper()
	dir := t.TempDir()
	pkgRoot := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(filepath.Join(pkgRoot, "DEBIAN"), 0755); err != nil {
		t.Fatal(err)
	}
	ctl := "Package: " + name + "\nVersion: " + version + "\nArchitecture: " + arch +
		"\nMaintainer: glbx <glbx@example.org>\nDescription: fixture tool\n"
	ctlPath := filepath.Join(pkgRoot, "DEBIAN", "control")
	if err := os.WriteFile(ctlPath, []byte(ctl), 0644); err != nil {
		t.Fatal(err)
	}
	// Fix mtimes to the epoch so dpkg-deb's archive is byte-reproducible.
	epoch := time.Unix(0, 0)
	for _, p := range []string{ctlPath, filepath.Join(pkgRoot, "DEBIAN"), pkgRoot} {
		if err := os.Chtimes(p, epoch, epoch); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, name+".deb")
	cmd := exec.Command("dpkg-deb", "--root-owner-group", "--build", "-Znone", pkgRoot, out)
	cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dpkg-deb build: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
