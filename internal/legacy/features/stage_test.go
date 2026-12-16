package features

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gardenlinux/glbx/internal/dirhash"
)

// synthTree writes a small feature tree: platform p (includes e, _f),
// element e, flag _f (with builder.requires), unrelated u.
func synthTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	w := func(p, body string, mode os.FileMode) {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	w("p/info.yaml", "type: platform\nfeatures:\n  include: [e, _f]\n", 0644)
	w("p/README.md", "doc\n", 0644)
	w("p/exec.config", "#!/bin/sh\n", 0755)
	w("p/convert.qcow2", "#!/bin/sh\n", 0755)
	w("p/pkg.include", "a\n", 0644)
	w("p/file.include/etc/x.conf", "x\n", 0644)
	w("p/file.include.markers.yaml", "m\n", 0644)
	w("e/info.yaml", "type: element\n", 0644)
	w("e/fstab", "LABEL=ROOT / ext4 rw\n", 0644)
	w("e/initrd.include/etc/y", "y\n", 0644)
	w("e/exec.post", "#!/bin/sh\n", 0755)
	w("_f/info.yaml", "type: flag\n", 0644)
	w("_f/requirements.mod", "requirements[x]=1\n", 0644)
	w("_f/usi.config", "#!/bin/sh\n", 0755)
	w("_f/builder.requires", "image:\n  - \"{included_features}/initrd.include\"\n  - \"{self}/usi.config\"\nconfigure:\n  - \"{all_features}/data/**/*.key\"\n", 0644)
	w("u/info.yaml", "type: element\n", 0644)
	w("u/exec.config", "#!/bin/sh\n", 0755)
	w("u/data/a/b/c.key", "k\n", 0644)
	os.Symlink("../x.conf", filepath.Join(dir, "p/file.include/etc/link"))
	return dir
}

func TestStageSetScoping(t *testing.T) {
	dir := synthTree(t)
	tree, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tree.Resolve("p", false)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := StageSet(Configure, tree, r)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"_f/", "e/", "e/exec.post", "p/", "p/exec.config",
		"p/file.include/", "p/file.include/etc/", "p/file.include/etc/link -> ../x.conf", "p/file.include/etc/x.conf",
		"u/", "u/data/", "u/data/a/", "u/data/a/b/", "u/data/a/b/c.key",
	}
	if got := conf.Paths(); !reflect.DeepEqual(got, want) {
		t.Errorf("configure:\n got  %q\n want %q", got, want)
	}
	img, err := StageSet(Image, tree, r)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{
		"_f/", "_f/requirements.mod", "_f/usi.config", "e/", "e/fstab",
		"e/initrd.include/", "e/initrd.include/etc/", "e/initrd.include/etc/y",
		"p/", "p/convert.qcow2",
	}
	if got := img.Paths(); !reflect.DeepEqual(got, want) {
		t.Errorf("image:\n got  %q\n want %q", got, want)
	}

	// Edits outside the staged set change nothing; staged edits change only
	// their phase.
	h0c, h0i := conf.Hash(), img.Hash()
	rehash := func() (string, string) {
		c, _ := StageSet(Configure, tree, r)
		i, _ := StageSet(Image, tree, r)
		return c.Hash(), i.Hash()
	}
	os.WriteFile(filepath.Join(dir, "p/README.md"), []byte("changed\n"), 0644)
	os.WriteFile(filepath.Join(dir, "p/file.include.markers.yaml"), []byte("changed\n"), 0644)
	os.WriteFile(filepath.Join(dir, "u/exec.config"), []byte("#!/bin/sh\necho\n"), 0755)
	if c, i := rehash(); c != h0c || i != h0i {
		t.Error("unstaged edit changed a hash")
	}
	os.WriteFile(filepath.Join(dir, "p/convert.qcow2"), []byte("#!/bin/sh\necho\n"), 0755)
	if c, i := rehash(); c != h0c || i == h0i {
		t.Error("convert edit must change image only")
	}
	os.WriteFile(filepath.Join(dir, "p/file.include/etc/x.conf"), []byte("y\n"), 0644)
	if c, _ := rehash(); c == h0c {
		t.Error("file.include edit must change configure")
	}
	os.Chmod(filepath.Join(dir, "e/exec.post"), 0644)
	c1, _ := rehash()
	os.Chmod(filepath.Join(dir, "e/exec.post"), 0755)
	c2, _ := rehash()
	if c1 == c2 {
		t.Error("exec bit must fold")
	}
}

func TestStagedTreeHashMatchesExtractedDirhash(t *testing.T) {
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar")
	}
	dir := synthTree(t)
	tree, _ := Load(dir)
	r, _ := tree.Resolve("p", false)
	for _, ph := range []Phase{Configure, Image} {
		st, err := StageSet(ph, tree, r)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := st.WriteTar(&buf, 1700000000); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		cmd := exec.Command(tarBin, "-x", "-C", out)
		cmd.Stdin = &buf
		if o, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tar: %v %s", err, o)
		}
		h, err := dirhash.HashDirectory(out)
		if err != nil {
			t.Fatal(err)
		}
		if h != st.Hash() {
			t.Errorf("%s: staged hash %s != extracted dirhash %s", ph, st.Hash(), h)
		}
		fi, err := os.Stat(filepath.Join(out, "p"))
		if err != nil || fi.Mode().Perm() != 0755 {
			t.Errorf("dir mode %v %v", fi, err)
		}
	}
	// A file edited after hashing is refused at stage time.
	st, _ := StageSet(Configure, tree, r)
	os.WriteFile(filepath.Join(dir, "p/exec.config"), []byte("#!/bin/sh\nchanged\n"), 0755)
	if err := st.WriteTar(&bytes.Buffer{}, 0); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("want changed error, got %v", err)
	}
}

func TestRequiresValidation(t *testing.T) {
	for _, bad := range []string{"{self}/../x", "/abs", "{nope}/x", "{self}/", "{self}/a/./b", "{self}/[x"} {
		if _, _, err := splitRequire(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if !matchGlob("**/*.key", "a/b/c.key") || !matchGlob("**/*.key", "c.key") || matchGlob("*.key", "a/c.key") {
		t.Error("glob semantics")
	}
}

func TestStagedTreeDropFiles(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{"a.crt": "crt", "a.key": "key", "sub/b.key": "key"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../elsewhere.key", filepath.Join(dir, "c.key")); err != nil {
		t.Fatal(err)
	}
	full, err := NewStagedTree(dir, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	full.DropFiles("*.key")
	only, err := NewStagedTree(dir, []string{"a.crt", "sub"})
	if err != nil {
		t.Fatal(err)
	}
	only.DropFiles("*.key")
	for _, rel := range []string{"a.key", "c.key", "sub/b.key"} {
		if full.Has(rel) {
			t.Errorf("%s still staged", rel)
		}
	}
	if !full.Has("a.crt") || !full.Has("sub") {
		t.Errorf("non-key entries dropped: %v", full.Paths())
	}
	if full.Hash() != only.Hash() {
		t.Errorf("dropped keys still affect the hash")
	}
}
