package features

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func glTree(t *testing.T) *Tree {
	t.Helper()
	tree, err := Load("testdata/gl-features")
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func planString(p *ImagePlan) string {
	var parts []string
	for _, s := range p.Steps {
		who := "builtin"
		if !s.Builtin() {
			who = s.Feature + "/" + s.Script
		}
		parts = append(parts, s.In+">"+s.Ext+"("+who+")")
	}
	return strings.Join(parts, " ")
}

func TestImagePlan(t *testing.T) {
	tree := glTree(t)
	cases := map[string]string{
		"kvm-gardener_prod":             ".tar>.raw(builtin)",
		"aws-gardener_prod":             ".tar>.raw(builtin)",
		"ali-gardener_prod":             ".tar>.raw(builtin) .raw>.qcow2(ali/convert.qcow2)",
		"openstack-gardener_prod":       ".tar>.raw(builtin) .raw>.qcow2(openstack/convert.qcow2) .raw>.vmdk(openstack/convert.vmdk)",
		"azure-gardener_prod":           ".tar>.raw(builtin) .raw>.vhd(azure/convert.vhd)",
		"gcp-gardener_prod":             ".tar>.raw(builtin) .raw>.gcpimage.tar.gz(gcp/convert.gcpimage.tar.gz)",
		"vmware-gardener_prod":          ".tar>.raw(builtin) .raw>.ova(vmware/convert.ova)",
		"kvm-gardener_prod_usi":         ".tar>.esp.tar(_usi/image.esp.tar) .esp.tar>.raw(_usi/convert.raw~esp.tar) .esp.tar>.uki(_usi/convert.uki~esp.tar)",
		"kvm-gardener_prod_trustedboot": ".tar>.esp.tar(_usi/image.esp.tar) .esp.tar>.raw(_usi/convert.raw~esp.tar) .esp.tar>.uki(_usi/convert.uki~esp.tar)",
		"container":                     ".tar>.oci(container/image.oci)",
		"baremetal_pxe":                 ".tar>.pxe.tar.gz(_pxe/image.pxe.tar.gz)",
	}
	for cname, want := range cases {
		r, err := tree.Resolve(cname, false)
		if err != nil {
			t.Fatalf("%s: %v", cname, err)
		}
		p, err := tree.Plan(r)
		if err != nil {
			t.Fatalf("%s: %v", cname, err)
		}
		if got := planString(p); got != want {
			t.Errorf("%s:\n got  %s\n want %s", cname, got, want)
		}
	}
}

func TestImagePlanFrankenstein(t *testing.T) {
	tree := glTree(t)
	// No platform and no scripts: an empty plan (requirements only).
	r, err := tree.Resolve("server", true)
	if err != nil {
		t.Fatal(err)
	}
	p, err := tree.Plan(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 0 || len(p.Requested) != 0 {
		t.Fatalf("want empty plan, got %+v", p)
	}
	// Two platforms each with a qcow2 convert: the builder's conflict error.
	r, err = tree.Resolve("ali-openstack", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.Plan(r); err == nil || !strings.Contains(err.Error(), "conflicts with") {
		t.Fatalf("want conflict error, got %v", err)
	}
}

func TestImagePlanEmptyScriptIgnored(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "p"), 0755)
	os.WriteFile(filepath.Join(dir, "p/info.yaml"), []byte("type: platform\n"), 0644)
	os.WriteFile(filepath.Join(dir, "p/convert.qcow2"), nil, 0755)
	tree, _ := Load(dir)
	r, _ := tree.Resolve("p", false)
	if _, err := tree.Plan(r); err == nil || !strings.Contains(err.Error(), "no image or convert script found to build qcow2") {
		t.Fatalf("want missing-script error, got %v", err)
	}
}

func TestPlanPartitions(t *testing.T) {
	base, _ := os.ReadFile("testdata/gl-features/base/fstab")
	parts, err := PlanPartitions(string(base), "amd64", false)
	if err != nil {
		t.Fatal(err)
	}
	want := "LABEL=ROOT  /     ext4  rw,errors=remount-ro,prjquota,discard,x-systemd.growfs  0  2\n" +
		"LABEL=EFI   /efi  vfat  umask=0077                                              0  2\n"
	if got := RenderFstab(parts); got != want {
		t.Errorf("base fstab:\n%s\nwant\n%s", got, want)
	}
	if parts[0].Target != "/efi" || parts[0].Type != "uefi" || parts[0].Label != "EFI" || !parts[0].Resize {
		t.Errorf("efi partition: %+v", parts[0])
	}
	if parts[1].Type != RootTypeGUID["amd64"] || !parts[1].GrowFS() {
		t.Errorf("root partition: %+v", parts[1])
	}

	// cisPartition + gardener's fstab.mod output (as produced by bash).
	cis := "LABEL=EFI          /efi         vfat      umask=0077                               type=uefi\n" +
		"LABEL=ROOT         /            ext4      rw,errors=remount-ro,prjquota,discard size=1024MiB\n" +
		"LABEL=HOME         /home        ext4      defaults,nosuid,noexec,nodev size=64MiB\n" +
		"LABEL=VAR          /var         ext4      defaults,nosuid,noexec,nodev size=128MiB\n" +
		"LABEL=VARTMP       /var/tmp     ext4      defaults,nosuid,noexec,nodev size=64MiB\n" +
		"LABEL=VARLOG       /var/log     ext4      defaults,nosuid,noexec,nodev size=128MiB\n" +
		"LABEL=VARLOGAUD    /var/log/audit     ext4      defaults,nosuid,noexec,nodev size=64MiB\n" +
		"LABEL=USR          /usr         ext4      ro\n"
	parts, err = PlanPartitions(cis, "amd64", false)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, p := range parts {
		order = append(order, p.Target)
	}
	if want := []string{"/var/log/audit", "/var/tmp", "/var/log", "/var", "/usr", "/home", "/efi", "/"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order %v want %v", order, want)
	}
	wantFstab := "LABEL=ROOT       /               ext4  rw,errors=remount-ro,prjquota,discard,x-systemd.growfs  0  2\n" +
		"LABEL=EFI        /efi            vfat  umask=0077                                              0  2\n" +
		"LABEL=HOME       /home           ext4  defaults,nosuid,noexec,nodev                            0  2\n" +
		"LABEL=USR        /usr            ext4  ro                                                      0  2\n" +
		"LABEL=VAR        /var            ext4  defaults,nosuid,noexec,nodev                            0  2\n" +
		"LABEL=VARLOG     /var/log        ext4  defaults,nosuid,noexec,nodev                            0  2\n" +
		"LABEL=VARTMP     /var/tmp        ext4  defaults,nosuid,noexec,nodev                            0  2\n" +
		"LABEL=VARLOGAUD  /var/log/audit  ext4  defaults,nosuid,noexec,nodev                            0  2\n"
	if got := RenderFstab(parts); got != wantFstab {
		t.Errorf("cis fstab:\n%s\nwant\n%s", got, wantFstab)
	}
	if parts[7].Size != "1024MiB" || parts[7].Resize {
		t.Errorf("root size: %+v", parts[7])
	}

	// Swap first: the root line takes the swap's 0 0.
	parts, err = PlanPartitions("LABEL=SWAP none swap defaults\nLABEL=ROOT / ext4 rw\n", "arm64", false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := RenderFstab(parts), "LABEL=ROOT  /     ext4  rw,x-systemd.growfs  0  0\nLABEL=SWAP  none  swap  defaults             0  0\n"; got != want {
		t.Errorf("swap fstab:\n%q\nwant\n%q", got, want)
	}
	if parts[0].Type != "swap" || parts[1].Type != RootTypeGUID["arm64"] {
		t.Errorf("types: %+v", parts)
	}

	// syslinux: implicit for /efi with a syslinux rootfs, explicit via arg.
	parts, _ = PlanPartitions(string(base), "amd64", true)
	if !parts[0].Syslinux || parts[1].Syslinux {
		t.Errorf("implicit syslinux: %+v", parts)
	}
	if _, err := PlanPartitions("LABEL=X / ext4 rw bogus=1\n", "amd64", false); err == nil {
		t.Error("want unknown-arg error")
	}
}

func TestSizes(t *testing.T) {
	if got := ComputedSizeMiB(10 << 20); got != 64 {
		t.Errorf("min size: %d", got)
	}
	// 100 MiB * 1.5 = 150 MiB exactly -> 151 (makepart adds a full MiB).
	if got := ComputedSizeMiB(100 << 20); got != 151 {
		t.Errorf("aligned: %d", got)
	}
	if got := PaddedMiB(5<<20 + 1); got != 6 {
		t.Errorf("padded: %d", got)
	}
	if got := PaddedMiB(5 << 20); got != 6 {
		t.Errorf("padded aligned: %d", got)
	}
}
