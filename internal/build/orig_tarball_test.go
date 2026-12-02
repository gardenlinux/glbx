package build

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// writeTarGz builds a gzipped tar from a dir tree described by paths (dirs end
// with "/") and returns the archive bytes. Member names are exactly as given.
func writeTarGz(t *testing.T, root string, entries []string) string {
	t.Helper()
	base := t.TempDir()
	for _, e := range entries {
		p := filepath.Join(base, e)
		if len(e) > 0 && e[len(e)-1] == '/' {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "orig.tar.gz")
	// Create from within base so member paths are relative to root.
	cmd := exec.Command("tar", "czf", out, "-C", base, root)
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Run(); err != nil {
		t.Fatalf("tar create: %v", err)
	}
	return out
}

func TestOrigTarballTopDir(t *testing.T) {
	// Wrapped tarball: single <pkg>-<ver>/ wrapper -> returns that name.
	wrapped := writeTarGz(t, "dracut-113", []string{
		"dracut-113/",
		"dracut-113/debian/control",
		"dracut-113/dracut.conf.d/debian/01-debian.conf",
		"dracut-113/Makefile",
	})
	if got, err := origTarballTopDir(wrapped, "dracut_113.orig.tar.gz"); err != nil || got != "dracut-113" {
		t.Fatalf("wrapped: got (%q, %v), want (\"dracut-113\", nil)", got, err)
	}
}

func TestOrigTarballTopDirFlat(t *testing.T) {
	// Flat tarball: members at several distinct top-level entries -> "".
	base := t.TempDir()
	for _, f := range []string{"Makefile", "africa", "europe", "zone.tab"} {
		if err := os.WriteFile(filepath.Join(base, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "flat.tar.gz")
	cmd := exec.Command("tar", "czf", out, "-C", base, ".")
	if err := cmd.Run(); err != nil {
		t.Fatalf("tar create: %v", err)
	}
	got, err := origTarballTopDir(out, "tzdata_2026f.orig.tar.gz")
	if err != nil || got != "" {
		t.Fatalf("flat: got (%q, %v), want (\"\", nil)", got, err)
	}
}
