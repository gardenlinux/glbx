package features

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEvalPkgLine(t *testing.T) {
	cases := []struct {
		line, arch string
		want       []string
	}{
		{"curl", "amd64", []string{"curl"}},
		{"  curl  ", "amd64", []string{"curl"}},
		{"# comment", "amd64", nil},
		{"", "amd64", nil},
		{"nftables # trailing comment", "amd64", []string{"nftables"}},
		{"nftables#notacomment", "amd64", []string{"nftables#notacomment"}},
		{"linux-image-$arch", "arm64", []string{"linux-image-arm64"}},
		{"linux-image-${arch}", "amd64", []string{"linux-image-amd64"}},
		{"$(if [ $arch = amd64 ]; then echo syslinux; fi)", "amd64", []string{"syslinux"}},
		{"$(if [ $arch = amd64 ]; then echo syslinux; fi)", "arm64", nil},
		{"$(if [ $arch != amd64 ]; then echo grub-efi-$arch; fi)", "arm64", []string{"grub-efi-arm64"}},
	}
	for _, c := range cases {
		got, err := EvalPkgLine(c.line, c.arch)
		if err != nil {
			t.Errorf("%q: %v", c.line, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q (%s): got %q want %q", c.line, c.arch, got, c.want)
		}
	}
	for _, bad := range []string{"$foo", "$(rm -rf /)", "a b", "`id`", "a;b", "$archx"} {
		if _, err := EvalPkgLine(bad, "amd64"); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

// TestEvalPkgLineMatchesBash compares the evaluator with the builder's own
// expansion (`eval "echo $line"` under PATH="" and set -r) for every line of
// the mirrored GL pkg.include/pkg.exclude files.
func TestEvalPkgLineMatchesBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	files, _ := filepath.Glob("testdata/gl-features/*/pkg.*")
	if len(files) == 0 {
		t.Fatal("no pkg files in testdata")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, f := range files {
			fh, err := os.Open(f)
			if err != nil {
				t.Fatal(err)
			}
			sc := bufio.NewScanner(fh)
			for sc.Scan() {
				line := sc.Text()
				got, err := EvalPkgLine(line, arch)
				if err != nil {
					t.Errorf("%s: %q: %v", f, line, err)
					continue
				}
				cmd := exec.Command(bash, "-c", `arch="$1"; PATH=""; set -r; read -r line; eval "echo $line"`, "x", arch)
				cmd.Stdin = strings.NewReader(line + "\n")
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("bash: %v", err)
				}
				want := strings.TrimSpace(string(out))
				if strings.Join(got, " ") != want {
					t.Errorf("%s (%s): %q: got %q bash %q", f, arch, line, got, want)
				}
			}
			fh.Close()
		}
	}
}

func TestPackagesMultisetDifference(t *testing.T) {
	dir := t.TempDir()
	write := func(p, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0755)
		os.WriteFile(filepath.Join(dir, p), []byte(body), 0644)
	}
	write("p/info.yaml", "type: platform\nfeatures:\n  include: [e, f]\n")
	write("e/info.yaml", "type: element\n")
	write("f/info.yaml", "type: flag\n")
	write("p/pkg.include", "a\nb\n$(if [ $arch = arm64 ]; then echo c; fi)\n")
	write("e/pkg.include", "a\nd")
	write("f/pkg.exclude", "a\nb\n")
	tree, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tree.Resolve("p", false)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := tree.Packages(res, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	// a is included twice and excluded once: comm keeps one copy.
	if want := []string{"a", "c", "d"}; !reflect.DeepEqual(pl.Packages, want) {
		t.Fatalf("got %v want %v", pl.Packages, want)
	}
	write("e/pkg.include", "$(whoami)\n")
	if _, err := tree.Packages(res, "arm64"); err == nil || !strings.Contains(err.Error(), "e/pkg.include:1") {
		t.Fatalf("want file:line error, got %v", err)
	}
}
