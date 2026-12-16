package importer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitInit creates a throwaway git repository with a committed base file and
// deterministic identity, returning its root.
func gitInit(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	runGit(t, root, "init", "-q", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.invalid")
	runGit(t, root, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-qm", "base")
	return root
}

func runGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// writeContent lays out a self-contained pkgs/<name> content tree under a fresh
// temp dir and returns its path.
func writeContent(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestImportMetadataRoundTrip asserts the import commit message carries the
// package, version, and the auto-update tag verbatim — including a tag that
// differs from the dist, as a snapshot replay records (e.g. pulling from a
// frozen snapshot while tagging the logical series).
func TestImportMetadataRoundTrip(t *testing.T) {
	for _, tag := range []string{"debian:testing", "debian:sid", "custom:replay"} {
		msg := formatImportMessage("glibc", "2.40-3", tag)

		if !strings.HasPrefix(msg, "import glibc 2.40-3 from debian\n") {
			t.Errorf("unexpected subject line in %q", msg)
		}

		fields, ok, err := parseImportMetadata(msg)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if !ok {
			t.Fatal("expected metadata to be recognized")
		}
		for k, want := range map[string]string{"pkg": "glibc", "version": "2.40-3", "auto_update": tag} {
			if got := fields[k]; got != want {
				t.Errorf("tag %q: %s = %q, want %q", tag, k, got, want)
			}
		}
	}
}

func TestParseImportMetadataExactMarkers(t *testing.T) {
	cases := []struct {
		name    string
		msg     string
		wantOK  bool
		wantErr bool
	}{
		{"no markers", "just a normal commit\n", false, false},
		{"wrong dash count", "subj\n\n--BEGIN PKG IMPORT METADATA--\npkg: x\n--END PKG IMPORT METADATA--\n", false, false},
		{"trailing space on begin", "subj\n\n" + importMetaBegin + " \npkg: x\n" + importMetaEnd + "\n", false, false},
		{"begin without end", "subj\n\n" + importMetaBegin + "\npkg: x\n", false, true},
		{"wrong end spacing", "subj\n\n" + importMetaBegin + "\npkg: x\n---END PKG IMPORT METADATA---\n", false, true},
		{"valid", "subj\n\n" + importMetaBegin + "\npkg: x\n" + importMetaEnd + "\n", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := parseImportMetadata(tc.msg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if ok != tc.wantOK {
				t.Errorf("ok = %v, want %v", ok, tc.wantOK)
			}
		})
	}
}

func TestCommitImportTreeDetached(t *testing.T) {
	root := gitInit(t)
	headBefore := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))

	content := writeContent(t, map[string]string{
		"debian/control": "Source: foo\n",
		"sources.yml":    "sources: []\n",
	})
	msg := formatImportMessage("foo", "1.0", "debian:testing")
	commit, err := commitImportTree(root, "pkgs", content, "foo", msg, "")
	if err != nil {
		t.Fatalf("commitImportTree: %v", err)
	}

	// HEAD, the index, and the working tree must be untouched.
	if headAfter := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD")); headAfter != headBefore {
		t.Errorf("HEAD moved: %s -> %s", headBefore, headAfter)
	}
	if status := runGit(t, root, "status", "--porcelain"); status != "" {
		t.Errorf("working tree/index dirtied: %q", status)
	}
	if _, err := os.Stat(filepath.Join(root, "pkgs")); !os.IsNotExist(err) {
		t.Errorf("pkgs/ should not exist in the working tree yet")
	}

	// The commit's tree must contain only pkgs/foo content and have no parent.
	tree := runGit(t, root, "ls-tree", "-r", "--name-only", commit)
	for _, p := range strings.Fields(tree) {
		if !strings.HasPrefix(p, "pkgs/foo/") {
			t.Errorf("unexpected path in import tree: %q", p)
		}
	}
	if parents := strings.TrimSpace(runGit(t, root, "rev-list", "--parents", "-n", "1", commit)); parents != commit {
		t.Errorf("first import should be an orphan, got parents line %q", parents)
	}
}

func TestFindPreviousImport(t *testing.T) {
	root := gitInit(t)

	// First import (orphan) merged in.
	c1content := writeContent(t, map[string]string{"debian/control": "Source: foo\nv1\n"})
	c1, err := commitImportTree(root, "pkgs", c1content, "foo", formatImportMessage("foo", "1.0", "debian:testing"), "")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "merge", "--no-edit", "--allow-unrelated-histories", c1)

	// A manual maintainer edit — the last commit touching pkgs/foo, but NOT an
	// import. findPreviousImport must skip it and find the real import.
	if err := os.WriteFile(filepath.Join(root, "pkgs/foo/debian/control"), []byte("Source: foo\nv1\nLOCAL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "commit", "-aqm", "local maintainer tweak")

	prev, err := findPreviousImport(root, "pkgs", "foo")
	if err != nil {
		t.Fatalf("findPreviousImport: %v", err)
	}
	if prev == nil {
		t.Fatal("expected to find the first import")
	}
	if prev.Hash != c1 {
		t.Errorf("found %s, want import commit %s", prev.Hash, c1)
	}
	if prev.Version != "1.0" {
		t.Errorf("version = %q, want 1.0", prev.Version)
	}

	// A package never imported returns nil, no error.
	none, err := findPreviousImport(root, "pkgs", "bar")
	if err != nil {
		t.Fatalf("findPreviousImport(bar): %v", err)
	}
	if none != nil {
		t.Errorf("expected nil for never-imported package, got %+v", none)
	}
}

// TestFindPreviousImportThroughPrunedMerge covers an import that reaches HEAD
// only through the non-first parent of a merge whose pkgs/<pkg> tree matches the
// first parent. Default git-log history simplification would follow the first
// parent alone and prune the side holding the import, making the package look
// never-imported and the next import an orphan with no common history. The walk
// must still find it.
func TestFindPreviousImportThroughPrunedMerge(t *testing.T) {
	root := gitInit(t)

	// Seed commit carries pkgs/foo but no import marker.
	writeFoo := func(body string) {
		dir := filepath.Join(root, "pkgs/foo/debian")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "control"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFoo("Source: foo\nv0\n")
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-qm", "seed foo")

	// The real import of foo: an orphan commit whose tree is exactly pkgs/foo,
	// built the way the importer builds it so it passes lineage validation.
	imp, err := commitImportTree(root, "pkgs", writeContent(t, map[string]string{
		"debian/control": "Source: foo\nv1\n",
	}), "foo", formatImportMessage("foo", "1.0", "debian:testing"), "")
	if err != nil {
		t.Fatal(err)
	}

	// Side branch off the seed, merge the import in, then restore pkgs/foo to
	// the seed content so the side tip's pkgs/foo tree matches the first parent.
	runGit(t, root, "checkout", "-q", "-b", "side")
	runGit(t, root, "merge", "--no-edit", "--allow-unrelated-histories", "-X", "theirs", imp)
	writeFoo("Source: foo\nv0\n")
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-qm", "restore foo on side")

	// First-parent spine advances without touching pkgs/foo, then merges the
	// side in keeping its own pkgs/foo (-X ours): the merge's pkgs/foo tree
	// equals the first parent, so default simplification prunes the side.
	runGit(t, root, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("spine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "commit", "-aqm", "advance spine")
	runGit(t, root, "merge", "--no-edit", "-X", "ours", "side")

	prev, err := findPreviousImport(root, "pkgs", "foo")
	if err != nil {
		t.Fatalf("findPreviousImport: %v", err)
	}
	if prev == nil {
		t.Fatal("import hidden behind a pruned merge was not found")
	}
	if prev.Hash != imp {
		t.Errorf("found %s, want import commit %s", prev.Hash, imp)
	}
	if prev.Version != "1.0" {
		t.Errorf("version = %q, want 1.0", prev.Version)
	}
}

func TestFindPreviousImportRejectsCorruptLineage(t *testing.T) {
	root := gitInit(t)

	// Craft a commit that carries the import markers but whose tree escapes
	// pkgs/foo (a file at the repo root). This is corrupt lineage: it must be a
	// hard error, not silently skipped.
	bad := writeContent(t, map[string]string{
		"debian/control": "Source: foo\n",
	})
	// Put a stray top-level file alongside pkgs/foo in the import tree by
	// committing a tree that mixes prefixes.
	idx := filepath.Join(t.TempDir(), "idx")
	strayWork := writeContent(t, map[string]string{
		"pkgs/foo/debian/control": "Source: foo\n",
		"evil.txt":                "outside\n",
	})
	addCmd := exec.Command("git", "-C", root, "add", "-A")
	addCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+idx, "GIT_WORK_TREE="+strayWork)
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("stage stray tree: %v\n%s", err, out)
	}
	writeTree := exec.Command("git", "-C", root, "write-tree")
	writeTree.Env = append(os.Environ(), "GIT_INDEX_FILE="+idx)
	treeOut, err := writeTree.Output()
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(treeOut))
	commitTree := exec.Command("git", "-C", root, "commit-tree", tree, "-m", formatImportMessage("foo", "9.9", "debian:testing"))
	commitOut, err := commitTree.Output()
	if err != nil {
		t.Fatal(err)
	}
	badCommit := strings.TrimSpace(string(commitOut))
	runGit(t, root, "merge", "--no-edit", "--allow-unrelated-histories", badCommit)
	_ = bad

	if _, err := findPreviousImport(root, "pkgs", "foo"); err == nil {
		t.Fatal("expected a hard error on corrupt import lineage, got nil")
	}
}

func TestIsGitRepo(t *testing.T) {
	if isGitRepo(t.TempDir()) {
		t.Error("empty temp dir should not be a git repo")
	}
	if !isGitRepo(gitInit(t)) {
		t.Error("initialized repo should be recognized")
	}
}

// importAndMerge builds an import commit for pkg/version and merges it into the
// current branch, returning the import commit hash. parent is the previous import
// commit hash, or empty for a first (orphan) import.
func importAndMerge(t *testing.T, root, pkg, ver, parent string) string {
	t.Helper()
	return importAndMergeTag(t, root, pkg, ver, parent, "debian:testing")
}

// importAndMergeTag is importAndMerge with an explicit auto_update tag.
func importAndMergeTag(t *testing.T, root, pkg, ver, parent, tag string) string {
	t.Helper()
	content := writeContent(t, map[string]string{
		"debian/control": "Source: " + pkg + "\n" + ver + "\n",
	})
	commit, err := commitImportTree(root, "pkgs", content, pkg, formatImportMessage(pkg, ver, tag), parent)
	if err != nil {
		t.Fatalf("commitImportTree(%s %s): %v", pkg, ver, err)
	}
	args := []string{"merge", "--no-edit"}
	if parent == "" {
		args = append(args, "--allow-unrelated-histories")
	}
	runGit(t, root, append(args, commit)...)
	return commit
}

func TestCollectPkgMetadata(t *testing.T) {
	root := gitInit(t)

	fooV1 := importAndMerge(t, root, "foo", "1.0", "")
	importAndMerge(t, root, "bar", "1.0", "")
	fooV2 := importAndMerge(t, root, "foo", "2.0", fooV1)

	// A non-import maintainer commit on top must not affect the result.
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "commit", "-aqm", "maintainer tweak")

	entries, err := CollectPkgMetadata(root)
	if err != nil {
		t.Fatalf("CollectPkgMetadata: %v", err)
	}

	got := map[string]PkgMetadata{}
	for _, e := range entries {
		got[e.Pkg] = e
	}
	if len(got) != 2 {
		t.Fatalf("got %d packages, want 2: %+v", len(got), entries)
	}
	if got["foo"].Version != "2.0" {
		t.Errorf("foo version = %q, want 2.0", got["foo"].Version)
	}
	if got["foo"].Commit != fooV2 {
		t.Errorf("foo commit = %s, want newest import %s (not stale %s)", got["foo"].Commit, fooV2, fooV1)
	}
	if got["bar"].Version != "1.0" {
		t.Errorf("bar version = %q, want 1.0", got["bar"].Version)
	}
}

func TestCollectPkgMetadataUnborn(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-q", "-b", "main")

	entries, err := CollectPkgMetadata(root)
	if err != nil {
		t.Fatalf("CollectPkgMetadata on unborn branch: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected no entries on unborn branch, got %+v", entries)
	}
}

func TestCollectPkgMetadataFiltersByPresentDir(t *testing.T) {
	root := gitInit(t)

	importAndMerge(t, root, "foo", "1.0", "")
	importAndMerge(t, root, "bar", "1.0", "")

	// Remove bar's directory in the working tree (not even committed). Its import
	// lineage is still reachable, but with no pkgs/bar it must drop out.
	if err := os.RemoveAll(filepath.Join(root, "pkgs", "bar")); err != nil {
		t.Fatal(err)
	}

	entries, err := CollectPkgMetadata(root)
	if err != nil {
		t.Fatalf("CollectPkgMetadata: %v", err)
	}
	if len(entries) != 1 || entries[0].Pkg != "foo" {
		t.Fatalf("expected only foo after removing pkgs/bar, got %+v", entries)
	}

	// A package directory with no import lineage yields nothing, not an error.
	if err := os.MkdirAll(filepath.Join(root, "pkgs", "baz"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err = CollectPkgMetadata(root)
	if err != nil {
		t.Fatalf("CollectPkgMetadata with uncommitted dir: %v", err)
	}
	for _, e := range entries {
		if e.Pkg == "baz" {
			t.Errorf("baz has no import commit and must not appear: %+v", entries)
		}
	}
}

func TestCollectPkgMetadataRejectsCorruptLineage(t *testing.T) {
	root := gitInit(t)

	// A commit carrying the begin marker but no matching end marker: parsing it
	// is a hard error that must propagate rather than being silently skipped.
	bad := "import foo 9.9 from debian\n\n" + importMetaBegin + "\npkg: foo\n"
	runGit(t, root, "commit", "--allow-empty", "-qm", bad)

	if _, err := CollectPkgMetadata(root); err == nil {
		t.Fatal("expected an error on a commit with an unterminated metadata block")
	}
}

func TestPathInHEAD(t *testing.T) {
	root := gitInit(t)
	if !pathInHEAD(root, "README") {
		t.Error("README should be in HEAD")
	}
	if pathInHEAD(root, "pkgs/foo") {
		t.Error("pkgs/foo should not be in HEAD")
	}
	if pathInHEAD(t.TempDir(), "x") {
		t.Error("non-repo should report absent")
	}
}

// TestValidateImportCommitQuotedPath asserts that a path git would C-quote in
// plain output (here a systemd unit name with a \x2d escape) is still seen as
// lying under pkgs/<name>/.
func TestValidateImportCommitQuotedPath(t *testing.T) {
	root := gitInit(t)
	content := writeContent(t, map[string]string{
		"debian/control":                    "Source: foo\n",
		`debian/local/run-vm\x2dfuse.mount`: "[Mount]\n",
	})
	commit, err := commitImportTree(root, "pkgs", content, "foo", formatImportMessage("foo", "1.0", "debian:testing"), "")
	if err != nil {
		t.Fatalf("commitImportTree: %v", err)
	}
	if err := validateImportCommit(root, commit, "pkgs", "foo"); err != nil {
		t.Fatalf("validateImportCommit: %v", err)
	}
}
