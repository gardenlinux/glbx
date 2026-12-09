package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/provider"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// importCommit creates a commit whose tree holds only pkgs/foo with files,
// parented on parent (or an orphan when empty), without touching main.
func importCommit(t *testing.T, root, parent string, files map[string]string) string {
	t.Helper()
	wt := t.TempDir()
	git(t, root, "worktree", "add", "-q", "--detach", wt)
	if parent == "" {
		git(t, wt, "checkout", "-q", "--orphan", "imp-"+filepath.Base(wt))
	} else {
		git(t, wt, "checkout", "-q", "--detach", parent)
	}
	git(t, wt, "rm", "-rqf", "--ignore-unmatch", ".")
	writeFiles(t, wt, files)
	git(t, wt, "add", "-A")
	git(t, wt, "commit", "-qm", "import")
	h := git(t, wt, "rev-parse", "HEAD")
	git(t, root, "worktree", "remove", "--force", wt)
	return h
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			got[rel] = string(b)
		}
		return nil
	})
	return got
}

// setupRemovedPkg: main imports pkgs/foo v1, then removes it.
func setupRemovedPkg(t *testing.T) (root, v1 string) {
	t.Helper()
	root = t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.email", "t@example.invalid")
	git(t, root, "config", "user.name", "t")
	writeFiles(t, root, map[string]string{"README": "x\n"})
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "base")
	v1 = importCommit(t, root, "", map[string]string{
		"pkgs/foo/a": "a1\n", "pkgs/foo/b": "b\n", "pkgs/foo/c/d": "d\n",
	})
	git(t, root, "merge", "-q", "--no-edit", "--allow-unrelated-histories", v1)
	git(t, root, "rm", "-rq", "pkgs/foo")
	git(t, root, "commit", "-qm", "remove foo")
	return root, v1
}

// Re-importing a newer version of a removed package restores the FULL tree,
// not only the files that changed upstream (which a plain merge would leave
// as modify/delete conflicts while silently keeping the rest deleted).
func TestRunRestoreMergeNewVersion(t *testing.T) {
	root, v1 := setupRemovedPkg(t)
	v2 := importCommit(t, root, v1, map[string]string{
		"pkgs/foo/a": "a2\n", "pkgs/foo/b": "b\n", "pkgs/foo/c/d": "d\n",
	})
	res := &provider.ImportResult{Name: "foo", Version: "2", Committed: true, CommitHash: v2, Path: "pkgs/foo", Restore: true}
	if err := runRestoreMerge(log.From(context.Background(), log.Importer), root, res); err != nil {
		t.Fatalf("runRestoreMerge: %v", err)
	}
	want := map[string]string{"a": "a2\n", "b": "b\n", filepath.Join("c", "d"): "d\n"}
	got := readTree(t, filepath.Join(root, "pkgs/foo"))
	if len(got) != len(want) {
		t.Fatalf("restored tree = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if s := git(t, root, "status", "--porcelain"); s != "" {
		t.Errorf("tree not clean after restore:\n%s", s)
	}
	if parents := git(t, root, "log", "-1", "--format=%P"); len(strings.Fields(parents)) != 2 {
		t.Errorf("expected a merge commit, parents=%q", parents)
	}
}

// Re-importing the SAME version of a removed package (import commit already an
// ancestor) restores it in a plain commit instead of "already present".
func TestRunRestoreMergeSameVersion(t *testing.T) {
	root, v1 := setupRemovedPkg(t)
	res := &provider.ImportResult{Name: "foo", Version: "1", Committed: true, CommitHash: v1, Path: "pkgs/foo", Restore: true}
	if err := runRestoreMerge(log.From(context.Background(), log.Importer), root, res); err != nil {
		t.Fatalf("runRestoreMerge: %v", err)
	}
	if got := readTree(t, filepath.Join(root, "pkgs/foo")); len(got) != 3 || got["a"] != "a1\n" {
		t.Fatalf("restored tree = %v", got)
	}
	if s := git(t, root, "status", "--porcelain"); s != "" {
		t.Errorf("tree not clean after restore:\n%s", s)
	}
}

// An uncommitted pkgs/foo in the working tree is never overwritten.
func TestRunRestoreMergeRefusesUncommittedDir(t *testing.T) {
	root, v1 := setupRemovedPkg(t)
	writeFiles(t, root, map[string]string{"pkgs/foo/local": "mine\n"})
	res := &provider.ImportResult{Name: "foo", Version: "1", Committed: true, CommitHash: v1, Path: "pkgs/foo", Restore: true}
	if err := runRestoreMerge(log.From(context.Background(), log.Importer), root, res); err == nil {
		t.Fatal("expected refusal with uncommitted pkgs/foo present")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "pkgs/foo/local")); string(b) != "mine\n" {
		t.Error("uncommitted file was clobbered")
	}
}
