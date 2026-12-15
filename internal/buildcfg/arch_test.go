package buildcfg

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestArchRef(t *testing.T) {
	cases := []struct {
		name, in, arch, ref string
		ok                  bool
	}{
		{"unqualified applies everywhere", "glibc:libc6", "arm64", "glibc:libc6", true},
		{"single arch match", "syslinux:syslinux [amd64]", "amd64", "syslinux:syslinux", true},
		{"single arch miss", "syslinux:syslinux [amd64]", "arm64", "syslinux:syslinux", false},
		{"list match", "qemu:qemu-utils [amd64 arm64]", "arm64", "qemu:qemu-utils", true},
		{"list miss", "qemu:qemu-utils [amd64 arm64]", "riscv64", "qemu:qemu-utils", false},
		{"negated excludes listed", "a:b [!arm64]", "arm64", "a:b", false},
		{"negated keeps others", "a:b [!arm64]", "amd64", "a:b", true},
		{"negated list", "a:b [!arm64 !riscv64]", "riscv64", "a:b", false},
		{"no space before qualifier", "a:b[amd64]", "amd64", "a:b", true},
		{"extra whitespace", "  a:b   [ amd64  ]  ", "amd64", "a:b", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, ok, err := ArchRef(tc.in, tc.arch)
			if err != nil {
				t.Fatalf("ArchRef(%q): %v", tc.in, err)
			}
			if ref != tc.ref || ok != tc.ok {
				t.Errorf("ArchRef(%q, %q) = (%q, %v), want (%q, %v)", tc.in, tc.arch, ref, ok, tc.ref, tc.ok)
			}
		})
	}
}

func TestArchRefMalformed(t *testing.T) {
	for _, in := range []string{
		"a:b [amd64",
		"a:b amd64]",
		"a:b []",
		"a:b [ ]",
		"a:b [amd64 !arm64]",
		"a:b [!]",
		"a:b [amd64] trailing",
		"[amd64]",
		"a:b [[amd64]]",
	} {
		if _, _, err := ArchRef(in, "amd64"); err == nil {
			t.Errorf("ArchRef(%q): want error, got nil", in)
		}
	}
}

func TestFilterArch(t *testing.T) {
	in := []string{
		"glibc:libc6",
		"linux:linux-image-cloud-amd64 [amd64]",
		"linux:linux-image-cloud-arm64 [arm64]",
		"syslinux:syslinux [!arm64]",
	}
	got, err := FilterArch(in, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"glibc:libc6", "linux:linux-image-cloud-arm64"}; !reflect.DeepEqual(got, want) {
		t.Errorf("arm64: got %v, want %v", got, want)
	}
	got, err = FilterArch(in, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"glibc:libc6", "linux:linux-image-cloud-amd64", "syslinux:syslinux"}; !reflect.DeepEqual(got, want) {
		t.Errorf("amd64: got %v, want %v", got, want)
	}
}

func TestBuildYMLForArch(t *testing.T) {
	b := BuildYML{
		BuildProfiles: []string{"nocheck", "pkg.x.x86-only [amd64]", "pkg.x.aarch64-only [arm64]"},
		BuildOptions:  []string{"nocheck", "parallel=1 [!arm64]"},
		BuildDepends:  []string{"x:x-dev [amd64]", "y:y-dev"},
		RuntimeDepends: map[string][]string{
			"binutils": {"binutils:binutils-common", "binutils:binutils-x86-64-linux-gnu [amd64]", "binutils:binutils-aarch64-linux-gnu [arm64]"},
		},
		LockfileDeps: map[string][]string{"binutils": {"ext [!arm64]"}},
	}
	got, err := b.ForArch("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"nocheck", "pkg.x.aarch64-only"}; !reflect.DeepEqual(got.BuildProfiles, want) {
		t.Errorf("BuildProfiles = %v, want %v", got.BuildProfiles, want)
	}
	if want := []string{"nocheck"}; !reflect.DeepEqual(got.BuildOptions, want) {
		t.Errorf("BuildOptions = %v, want %v", got.BuildOptions, want)
	}
	if want := []string{"y:y-dev"}; !reflect.DeepEqual(got.BuildDepends, want) {
		t.Errorf("BuildDepends = %v, want %v", got.BuildDepends, want)
	}
	if want := []string{"binutils:binutils-common", "binutils:binutils-aarch64-linux-gnu"}; !reflect.DeepEqual(got.RuntimeDepends["binutils"], want) {
		t.Errorf("RuntimeDepends = %v, want %v", got.RuntimeDepends["binutils"], want)
	}
	if len(got.LockfileDeps["binutils"]) != 0 {
		t.Errorf("LockfileDeps = %v, want empty", got.LockfileDeps["binutils"])
	}
	// The receiver is not mutated.
	if len(b.RuntimeDepends["binutils"]) != 3 {
		t.Errorf("ForArch mutated its receiver: %v", b.RuntimeDepends["binutils"])
	}
}

func TestBuildYMLQualifiedKeyRejected(t *testing.T) {
	b := BuildYML{RuntimeDepends: map[string][]string{"foo [amd64]": {"a:b"}}}
	if _, err := b.ForArch("amd64"); err == nil {
		t.Error("want error for qualified runtime_depends key")
	}
}

func TestLoadBuildYMLRejectsMalformedQualifier(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "build.yml"), []byte("runtime_depends:\n  foo: [\"a:b [amd64\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBuildYML(dir); err == nil {
		t.Error("want error for malformed qualifier")
	}
}

func TestLoadRootfsLabelFiltersArch(t *testing.T) {
	dir := t.TempDir()
	yml := "packages:\n  - glibc:libc6\n  - syslinux:syslinux [amd64]\n  - qemu:qemu-system-arm [arm64]\n"
	if err := os.WriteFile(filepath.Join(dir, "rootfs-x.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRootfsLabel(dir, "x", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"glibc:libc6", "qemu:qemu-system-arm"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestImageTypeConfForArch(t *testing.T) {
	c := ImageTypeConf{
		DebianTooling: []string{"dosfstools", "grub-efi-amd64-bin [amd64]", "grub-efi-arm64-bin [arm64]"},
		LocalTooling:  []string{"mkfat32:mkfat32", "foo:foo [!arm64]"},
	}
	got, err := c.ForArch("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"dosfstools", "grub-efi-arm64-bin"}; !reflect.DeepEqual(got.DebianTooling, want) {
		t.Errorf("DebianTooling = %v, want %v", got.DebianTooling, want)
	}
	if want := []string{"mkfat32:mkfat32"}; !reflect.DeepEqual(got.LocalTooling, want) {
		t.Errorf("LocalTooling = %v, want %v", got.LocalTooling, want)
	}
}

func TestLoadRootfsLabelNotForArch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rootfs-x86only.yml"), []byte("packages:\n  - syslinux:syslinux [amd64]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRootfsLabel(dir, "x86only", "arm64"); !errors.Is(err, ErrRootfsNotForArch) {
		t.Errorf("arm64: want ErrRootfsNotForArch, got %v", err)
	}
	if got, err := LoadRootfsLabel(dir, "x86only", "amd64"); err != nil || len(got) != 1 {
		t.Errorf("amd64: got %v, %v", got, err)
	}
}
