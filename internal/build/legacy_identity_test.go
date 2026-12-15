package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyFixture is a minimal conf dir with a legacy-builder/ tree: one
// platform (kvm), one element (base), one flag (_prod) and an unrelated
// feature, over two local packages.
func legacyFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeSourcePkg(t, filepath.Join(root, "pkgs", "base-files"), "Source: base-files\n\nPackage: base-files\nArchitecture: any\n", "")
	writeSourcePkg(t, filepath.Join(root, "pkgs", "app"), "Source: app\n\nPackage: app-bin\nArchitecture: any\nProvides: app-virtual\n\nPackage: app-arm\nArchitecture: arm64\n", "")
	files := map[string]string{
		"legacy-builder/config.yml":                              "bootstrap: [base-files]\npackages:\n  skip: [\"gone # not built\"]\n",
		"legacy-builder/tooling/configure/conf.yml":              "debian_tooling: []\n",
		"legacy-builder/tooling/configure/tooling-deps.yml":      "tools: []\n",
		"legacy-builder/tooling/image/conf.yml":                  "debian_tooling: []\n",
		"legacy-builder/tooling/image/tooling-deps.yml":          "tools: []\n",
		"legacy-builder/requirements.defs":                       "requirements[uefi]=false\n",
		"legacy-builder/helpers/uuid_hash":                       "#!/bin/sh\n",
		"legacy-builder/cert/oci-sign.crt":                       "cert\n",
		"legacy-builder/features/kvm/info.yaml":                  "description: kvm\ntype: platform\n",
		"legacy-builder/features/kvm/pkg.include":                "app-bin\n",
		"legacy-builder/features/kvm/convert.qcow2":              "#!/bin/sh\nqemu-img convert\n",
		"legacy-builder/features/base/info.yaml":                 "description: base\ntype: element\n",
		"legacy-builder/features/base/pkg.include":               "# comment\napp-virtual\ngone\n",
		"legacy-builder/features/base/fstab":                     "LABEL=ROOT / ext4 rw\n",
		"legacy-builder/features/base/file.include/etc/x":        "x\n",
		"legacy-builder/features/base/README.md":                 "readme\n",
		"legacy-builder/features/base/file.include.markers.yaml": "m: 1\n",
		"legacy-builder/features/base/requirements.mod":          "requirements[uefi]=true\n",
		"legacy-builder/features/_prod/info.yaml":                "description: prod\ntype: flag\n",
		"legacy-builder/features/_prod/exec.config":              "#!/bin/sh\n",
		"legacy-builder/features/other/info.yaml":                "description: other\ntype: element\n",
		"legacy-builder/features/other/exec.config":              "#!/bin/sh\n",
	}
	for rel, data := range files {
		writeFixtureFile(t, filepath.Join(root, rel), data)
	}
	return root
}

func writeFixtureFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	mode := os.FileMode(0644)
	if strings.HasPrefix(data, "#!") {
		mode = 0755
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// legacyIDs returns the rootfs and disk identities of kvm-base_prod.
func legacyIDs(t *testing.T, root string) (rootfs, disk string) {
	t.Helper()
	ls, err := OpenLegacySet(GraphConfig{ConfDir: root, Arch: "amd64", Store: newStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	n, canon, err := ls.Node(LegacyDiskKind + ":kvm-base_prod:amd64")
	if err != nil {
		t.Fatal(err)
	}
	if canon != LegacyDiskKind+":kvm-base_prod:amd64" {
		t.Fatalf("canonical key %s", canon)
	}
	d := n.(*LegacyDisk)
	rid, err := d.Rootfs().Identity()
	if err != nil {
		t.Fatal(err)
	}
	did, err := d.Identity()
	if err != nil {
		t.Fatal(err)
	}
	return rid.String(), did.String()
}

func TestLegacyIdentityScoping(t *testing.T) {
	cases := []struct {
		name             string
		edit             func(root string)
		rootfsCh, diskCh bool
	}{
		{"convert edit changes the disk only", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/kvm/convert.qcow2"), "#!/bin/sh\nqemu-img convert -c\n")
		}, false, true},
		{"file.include edit changes rootfs and disk", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/file.include/etc/x"), "y\n")
		}, true, true},
		{"README edit changes nothing", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/README.md"), "other\n")
		}, false, false},
		{"markers edit changes nothing", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/file.include.markers.yaml"), "m: 2\n")
		}, false, false},
		{"unrelated feature edit changes nothing", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/other/exec.config"), "#!/bin/sh\necho\n")
		}, false, false},
		{"pkg.include comment edit changes nothing", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/pkg.include"), "# another comment\napp-virtual\n\ngone\n")
		}, false, false},
		{"requirements.mod edit changes the disk only", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/requirements.mod"), "requirements[uefi]=false\n")
		}, false, true},
		{"requirements.defs edit changes the disk only", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/requirements.defs"), "requirements[tpm2]=false\n")
		}, false, true},
		{"helpers edit changes the disk only", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/helpers/uuid_hash"), "#!/bin/sh\necho\n")
		}, false, true},
		{"fstab edit changes the disk only", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/fstab"), "LABEL=ROOT / ext4 ro\n")
		}, false, true},
		{"exec.config edit changes rootfs and disk", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/_prod/exec.config"), "#!/bin/sh\ntrue\n")
		}, true, true},
		{"cert edit changes rootfs and disk", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/cert/oci-sign.crt"), "cert2\n")
		}, true, true},
		{"package source edit changes rootfs and disk", func(r string) {
			writeSourcePkg(t, filepath.Join(r, "pkgs", "app"), "Source: app\n\nPackage: app-bin\nArchitecture: any\nProvides: app-virtual\nDescription: changed\n", "")
		}, true, true},
		{"dropping a package changes rootfs and disk", func(r string) {
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/kvm/pkg.include"), "\n")
			writeFixtureFile(t, filepath.Join(r, "legacy-builder/features/base/pkg.include"), "gone\n")
		}, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := legacyFixture(t)
			r1, d1 := legacyIDs(t, root)
			c.edit(root)
			r2, d2 := legacyIDs(t, root)
			if (r1 != r2) != c.rootfsCh {
				t.Errorf("rootfs identity changed=%v, want %v", r1 != r2, c.rootfsCh)
			}
			if (d1 != d2) != c.diskCh {
				t.Errorf("disk identity changed=%v, want %v", d1 != d2, c.diskCh)
			}
		})
	}
}

func TestLegacyPackageMapping(t *testing.T) {
	root := legacyFixture(t)
	ls, err := OpenLegacySet(GraphConfig{ConfDir: root, Arch: "amd64", Store: newStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := ls.Plan("kvm-base_prod")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range p.Pkgs {
		got = append(got, m.Name+"="+m.Key()+"/"+m.How)
	}
	want := "app-bin=app:app-bin/exact app-virtual=app:app-bin/provides"
	if strings.Join(got, " ") != want {
		t.Errorf("mapped %q, want %q", strings.Join(got, " "), want)
	}
	if len(p.Skipped) != 1 || p.Skipped[0].Name != "gone" || p.Skipped[0].Reason != "not built" {
		t.Errorf("skipped %+v", p.Skipped)
	}
	// An arm64-only binary does not exist on amd64.
	if _, _, err := ls.mapName("app-arm"); err == nil || !strings.Contains(err.Error(), "GL package app-arm has no local build") {
		t.Errorf("app-arm on amd64: %v", err)
	}
	// Non-canonical cnames resolve to the canonical node.
	_, canon, err := ls.Node(LegacyRootfsKind + ":base-kvm_prod:amd64")
	if err != nil || canon != LegacyRootfsKind+":kvm-base_prod:amd64" {
		t.Errorf("canonical %q, %v", canon, err)
	}
	// Other arches have no node in this graph.
	if n, _, err := ls.Node(LegacyRootfsKind + ":kvm-base_prod:arm64"); n != nil || err != nil {
		t.Errorf("arm64 node %v, %v", n, err)
	}
}

func TestLegacyFrankensteinGate(t *testing.T) {
	root := legacyFixture(t)
	ls, err := OpenLegacySet(GraphConfig{ConfDir: root, Arch: "amd64", Store: newStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(LegacyFrankensteinEnv, "")
	if _, _, err := ls.Node(LegacyRootfsKind + ":base:amd64"); err == nil || !strings.Contains(err.Error(), LegacyFrankensteinEnv+"=1") {
		t.Errorf("zero-platform cname without opt-in: %v", err)
	}
	t.Setenv(LegacyFrankensteinEnv, "yes")
	if _, _, err := ls.Node(LegacyRootfsKind + ":base:amd64"); err == nil {
		t.Error("invalid opt-in value accepted")
	}
	t.Setenv(LegacyFrankensteinEnv, "1")
	n, _, err := ls.Node(LegacyDiskKind + ":base:amd64")
	if err != nil {
		t.Fatal(err)
	}
	if steps := n.(*LegacyDisk).Rootfs().plan.ImagePlan.Steps; len(steps) != 0 {
		t.Errorf("zero-platform plan has steps %+v", steps)
	}
	id1, _ := n.Identity()
	t.Setenv(LegacyFrankensteinEnv, "")
	t.Setenv(LegacyFrankensteinEnv, "1")
	ls2, _ := OpenLegacySet(GraphConfig{ConfDir: root, Arch: "amd64", Store: newStore(t)})
	n2, _, _ := ls2.Node(LegacyDiskKind + ":base:amd64")
	id2, _ := n2.Identity()
	if id1 != id2 {
		t.Error("identity must not depend on the opt-in")
	}
}
