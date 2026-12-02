package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gardenlinux/glbx/internal/objstore"
)

// storeControl writes a deb822 control stanza as a blob and returns its hash.
func storeControl(t *testing.T, store *objstore.Store, stanza string) objstore.Hash {
	t.Helper()
	h, err := store.Blobs.Store(strings.NewReader(stanza))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A binary whose runtime Depends are all in the local build set passes locality.
func TestValidateLocalityAcceptsLocalDeps(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	writeSourcePkg(t, filepath.Join(root, "pkgs", "app"), "Source: app\nPackage: app1\n", "")
	writeSourcePkg(t, filepath.Join(root, "pkgs", "lib"), "Source: lib\nPackage: lib1\n", "")

	app := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "app", PkgDir: filepath.Join(root, "pkgs", "app"), Arch: "amd64", Store: store})
	lib := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "lib", PkgDir: filepath.Join(root, "pkgs", "lib"), Arch: "amd64", Store: store})
	appBin := app.Binary("app1")
	appBin.extraDeps = []*debianBinaryPkg{lib.Binary("lib1")}
	appBin.depsResolved = true

	control := storeControl(t, store, "Package: app1\nVersion: 1\nArchitecture: amd64\nDepends: lib1 (>= 1)\n")
	if err := appBin.validateLocality(store, control, nil); err != nil {
		t.Fatalf("locality should pass when dep is local: %v", err)
	}
}

// A binary with a runtime dep that is neither locally built nor allowed via
// lockfile_deps fails locality.
func TestValidateLocalityRejectsExternalDep(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	writeSourcePkg(t, filepath.Join(root, "pkgs", "app"), "Source: app\nPackage: app1\n", "")

	app := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "app", PkgDir: filepath.Join(root, "pkgs", "app"), Arch: "amd64", Store: store})
	appBin := app.Binary("app1")
	appBin.depsResolved = true // no local deps

	control := storeControl(t, store, "Package: app1\nVersion: 1\nArchitecture: amd64\nDepends: libmystery1\n")
	err := appBin.validateLocality(store, control, nil)
	if err == nil {
		t.Fatal("locality should fail for a non-local dependency")
	}
	if !strings.Contains(err.Error(), "libmystery1") {
		t.Errorf("error should name the unsatisfied dep, got: %v", err)
	}
}

// lockfile_deps tolerate a named external dependency during locality.
func TestValidateLocalityAllowsLockfileDeps(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkgs", "app")
	writeSourcePkg(t, pkgDir, "Source: app\nPackage: app1\n", "")
	os.WriteFile(filepath.Join(pkgDir, "build.yml"), []byte("lockfile_deps:\n  app1: [libgcc-s1]\n"), 0644)

	app := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "app", PkgDir: pkgDir, Arch: "amd64", Store: store})
	appBin := app.Binary("app1")
	appBin.depsResolved = true

	control := storeControl(t, store, "Package: app1\nVersion: 1\nArchitecture: amd64\nDepends: libgcc-s1\n")
	if err := appBin.validateLocality(store, control, nil); err != nil {
		t.Fatalf("locality should pass when the external dep is in lockfile_deps: %v", err)
	}
}

// An alternative (A | B) is satisfied when either side is local.
func TestValidateLocalityAlternatives(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	writeSourcePkg(t, filepath.Join(root, "pkgs", "app"), "Source: app\nPackage: app1\n", "")
	writeSourcePkg(t, filepath.Join(root, "pkgs", "lib"), "Source: lib\nPackage: lib1\n", "")

	app := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "app", PkgDir: filepath.Join(root, "pkgs", "app"), Arch: "amd64", Store: store})
	lib := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "lib", PkgDir: filepath.Join(root, "pkgs", "lib"), Arch: "amd64", Store: store})
	appBin := app.Binary("app1")
	appBin.extraDeps = []*debianBinaryPkg{lib.Binary("lib1")}
	appBin.depsResolved = true

	control := storeControl(t, store, "Package: app1\nVersion: 1\nArchitecture: amd64\nDepends: notlocal | lib1\n")
	if err := appBin.validateLocality(store, control, nil); err != nil {
		t.Fatalf("locality should pass when one alternative is local: %v", err)
	}
}

// A dep satisfied only by a build-time-generated virtual Provides (e.g.
// perl-base's ${perlapi:Provides} -> perlapi-<ver>) passes locality when the
// dep's BUILT control (supplied via inputs) carries the expanded Provides, even
// though its source control has only the unexpanded substvar. Regression test
// for the locality check ignoring generated virtual provides.
func TestValidateLocalityBuiltProvidesSatisfiesVirtual(t *testing.T) {
	store := newStore(t)
	root := t.TempDir()
	writeSourcePkg(t, filepath.Join(root, "pkgs", "app"), "Source: app\nPackage: app1\n", "")
	// perl-base's SOURCE control only has the unexpanded substvar.
	writeSourcePkg(t, filepath.Join(root, "pkgs", "perl"), "Source: perl\nPackage: perl-base\nProvides: ${perlapi:Provides}\n", "")

	app := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "app", PkgDir: filepath.Join(root, "pkgs", "app"), Arch: "amd64", Store: store})
	perl := NewDebianPkgBuild(DebianPkgBuildConfig{Name: "perl", PkgDir: filepath.Join(root, "pkgs", "perl"), Arch: "amd64", Store: store})
	appBin := app.Binary("app1")
	appBin.extraDeps = []*debianBinaryPkg{perl.Binary("perl-base")}
	appBin.depsResolved = true

	// perl-base's BUILT control has the substvar expanded.
	builtPerlBase := storeControl(t, store, "Package: perl-base\nVersion: 5.44.0\nArchitecture: amd64\nProvides: perlapi-5.44.0\n")
	inputs := map[string]objstore.Hash{"control:perl-base": builtPerlBase}

	control := storeControl(t, store, "Package: app1\nVersion: 1\nArchitecture: amd64\nDepends: perlapi-5.44.0\n")

	// Without the built control (static source only), the virtual is invisible → fail.
	if err := appBin.validateLocality(store, control, nil); err == nil {
		t.Fatal("expected locality to fail without the built Provides (sanity check)")
	}
	// With the built control supplying the expanded Provides → pass.
	if err := appBin.validateLocality(store, control, inputs); err != nil {
		t.Fatalf("locality should pass when the dep's built control Provides the virtual: %v", err)
	}
}
