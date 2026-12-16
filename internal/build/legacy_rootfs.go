package build

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/debian/index"
	"github.com/gardenlinux/glbx/internal/install"
	"github.com/gardenlinux/glbx/internal/legacy/features"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// legacyRootfsSeed is the per-type identity seed of legacy-builder-rootfs.
// Regenerate (openssl rand -hex 16) when a change makes its derivation
// incompatible with prior cache entries.
const legacyRootfsSeed = "3c0e5f2b9a7d41c68e2d0b5a7f19c4e3"

// LegacyRootfs is legacy-builder-rootfs:<cname>:<arch>: the builder's
// bootstrap + configure stages over a three-layer overlay. The bootstrap set
// is dpkg pass 1, exec.early runs between the passes, and the feature stages
// (file.include, file.include.stat, exec.config, exec.late, file.exclude,
// exec.post) run in the configured rootfs with /builder staged from the
// configure-phase tree.
type LegacyRootfs struct {
	set       *LegacySet
	res       *features.Resolution
	plan      *LegacyPlan
	bootstrap []*debianBinaryPkg // pass-1 roots
	pkgs      []*debianBinaryPkg // feature package roots not already in bootstrap
	identity  objstore.Hash
}

func (n *LegacyRootfs) Key() string {
	return LegacyRootfsKind + ":" + n.res.CName + ":" + n.set.arch
}

func (n *LegacyRootfs) ShortName() string { return "legacy-rootfs-" + n.res.CName }

func (n *LegacyRootfs) GroupKey() string { return n.ShortName() }

// Resolution is the resolved feature set of the node.
func (n *LegacyRootfs) Resolution() *features.Resolution { return n.res }

// Base is the builder artifact base name (<cname>-<arch>-untagged-local).
func (n *LegacyRootfs) Base() string { return legacyBase(n.res.CName, n.set.arch) }

func (n *LegacyRootfs) roots() []*debianBinaryPkg {
	return append(append([]*debianBinaryPkg(nil), n.bootstrap...), n.pkgs...)
}

// Depends are every mapped binary (bootstrap and feature packages).
func (n *LegacyRootfs) Depends() []artifact.Artifact {
	var deps []artifact.Artifact
	for _, bp := range n.roots() {
		deps = append(deps, bp)
	}
	return deps
}

func (n *LegacyRootfs) Includes() []artifact.Artifact { return nil }

func (n *LegacyRootfs) OutputRefs(store *objstore.Store) (objstore.Hash, []objstore.Hash, error) {
	return artifact.ResolveOutputRefs(n, store)
}

// Inputs are the .deb and control stanza of every binary in the closure.
func (n *LegacyRootfs) Inputs() []artifact.Input {
	var inputs []artifact.Input
	for _, bp := range walkBinaries(n.roots()) {
		inputs = append(inputs,
			artifact.Input{Source: bp, Name: bp.name + ".deb"},
			artifact.Input{Source: bp, Name: "control:" + bp.name})
	}
	return inputs
}

func (n *LegacyRootfs) configureLock() string {
	return filepath.Join(n.set.toolingDir("configure"), "tooling-deps.yml")
}

// Identity folds, in this order: the seeds, cname, arch, the resolved feature
// list with types, the configure-tooling lock's file hashes, the configure
// staged tree, the cert tree, the fixed env (version, commit, tempfs size),
// the pass-1 closure's binary identities and the whole closure's binary
// identities. pkg.include and info.yaml enter only through their effect.
func (n *LegacyRootfs) Identity() (objstore.Hash, error) {
	if !n.identity.IsZero() {
		return n.identity, nil
	}
	ls := n.set
	trees, err := ls.staticTrees()
	if err != nil {
		return objstore.Hash{}, err
	}
	parts := []string{artifact.IDSeed(), legacyRootfsSeed, n.res.CName, ls.arch}
	parts = append(parts, ls.featureParts(n.res)...)
	lock, err := lockParts(n.configureLock(), ls.arch)
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("legacy-builder/tooling/configure: %w", err)
	}
	parts = append(parts, "configure-tooling")
	parts = append(parts, lock...)
	parts = append(parts, "staged", n.plan.Configure.Hash())
	parts = append(parts, "cert", trees.cert.Hash())
	parts = append(parts, "env", legacyVersion, legacyCommit, ls.conf.TempfsSize)
	parts = append(parts, "bootstrap")
	for _, bp := range walkBinaries(n.bootstrap) {
		id, err := bp.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("identity of %s: %w", bp.Key(), err)
		}
		parts = append(parts, id.String())
	}
	parts = append(parts, "pkgs")
	for _, bp := range walkBinaries(n.roots()) {
		id, err := bp.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("identity of %s: %w", bp.Key(), err)
		}
		parts = append(parts, id.String())
	}
	n.identity = objstore.ConcatHash(parts...)
	return n.identity, nil
}

// timestamp is BUILDER_TIMESTAMP: the newest top changelog date over the
// closure's source packages.
func (n *LegacyRootfs) timestamp() (int64, error) {
	return newestChangelogEpoch(walkBinaries(n.roots()))
}

// installSets narrows the closure to the runtime install sets of both passes
// (resolving against the local packages over the configure tooling) and
// returns pass 1, pass 2 and the Layer 1 tooling packages (the lock minus
// every name installed from Layer 0).
func (n *LegacyRootfs) installSets(store *objstore.Store, inputs map[string]objstore.Hash) (pass1, pass2 []rootfsLocalPkg, layer1 []*index.Package, err error) {
	ls := n.set
	tools, err := buildcfg.LoadBuildDeps(n.configureLock())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load configure tooling lock: %w", err)
	}
	toolingIdx, err := pinnedToolingIndex(store, tools, ls.arch)
	if err != nil {
		return nil, nil, nil, err
	}
	resolveIdx := toolingIdx.Merge(makeLocalIndex(n.roots(), store))
	names := func(bins []*debianBinaryPkg) []string {
		var out []string
		for _, bp := range bins {
			out = append(out, bp.name)
		}
		return out
	}
	resolved := func(roots []string) (map[string]bool, error) {
		pkgs, err := install.Resolve(resolveIdx, ls.arch, roots)
		if err != nil {
			return nil, err
		}
		m := make(map[string]bool, len(pkgs))
		for _, p := range pkgs {
			m[p.Name] = true
		}
		return m, nil
	}
	inBoot, err := resolved(names(n.bootstrap))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve bootstrap install set: %w", err)
	}
	inAll, err := resolved(names(n.roots()))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve install set: %w", err)
	}
	var local []rootfsLocalPkg
	for name, h := range inputs {
		if strings.HasSuffix(name, ".deb") {
			local = append(local, rootfsLocalPkg{name: strings.TrimSuffix(name, ".deb"), debHash: h})
		}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].name < local[j].name })
	inL0 := make(map[string]bool)
	for _, lp := range local {
		switch {
		case inBoot[lp.name]:
			pass1 = append(pass1, lp)
		case inAll[lp.name]:
			pass2 = append(pass2, lp)
		default:
			continue
		}
		inL0[lp.name] = true
	}
	if len(pass1) == 0 {
		return nil, nil, nil, fmt.Errorf("empty bootstrap install set")
	}
	for _, p := range toolingIdx.All() {
		if !inL0[p.Name] {
			layer1 = append(layer1, p)
		}
	}
	return pass1, pass2, layer1, nil
}

// configureScript runs the builder's configure.chroot stages minus package
// installation, which glbx does with dpkg between "early" and "late".
const configureScript = `set -eufo pipefail
IFS=',' read -r -a features <<< "$BUILDER_FEATURES"

stage_exec() {
	for feature in "${features[@]}"; do
		if [ -e "/builder/features/$feature/$1" ]; then
			printf 'exec: %s\n' "/builder/features/$feature/$1"
			"/builder/features/$feature/$1" 2>&1 | sed 's/^/  /'
		fi
	done
}

case "$1" in
early)
	stage_exec exec.early
	;;
late)
	for feature in "${features[@]}"; do
		if [ -d "/builder/features/$feature/file.include" ]; then
			cp --recursive --no-target-directory --remove-destination --preserve=mode,link "/builder/features/$feature/file.include" /
			find "/builder/features/$feature/file.include" -mindepth 1 -printf '/%P\n' | while read -r file; do
				[ -L "$file" ] || chmod u+rw,go=u-w "$file"
				printf 'included %s\n' "$file"
			done
		fi
	done

	for feature in "${features[@]}"; do
		if [ -e "/builder/features/$feature/file.include.stat" ]; then
			sed 's/#.*$//;/^[[:space:]]*$/d' "/builder/features/$feature/file.include.stat" | while read -r user group perm files; do
				set +f
				shopt -s globstar
				shopt -s nullglob
				for file in $files; do
					old_stat="$(stat -c '%A %U:%G' "$file")"
					chown "$user:$group" "$file"
					chmod "$perm" "$file"
					new_stat="$(stat -c '%A %U:%G' "$file")"
					printf '%s: %s -> %s\n' "$file" "$old_stat" "$new_stat"
				done
			done
		fi
	done

	stage_exec exec.config
	stage_exec exec.late

	rm_files_list="$(mktemp)"
	for feature in "${features[@]}"; do
		if [ -e "/builder/features/$feature/file.exclude" ]; then
			sed 's/#.*$//;/^[[:space:]]*$/d' "/builder/features/$feature/file.exclude" | while read -r exclude; do
				set +f
				shopt -s globstar
				shopt -s nullglob
				for file in $exclude; do echo "$file"; done
			done
		fi
	done > "$rm_files_list"
	xargs rm -rf < "$rm_files_list"
	sed 's/^/removed /' "$rm_files_list"
	rm "$rm_files_list"
	;;
esac
`

// kernelLayoutScript gives every installed kernel the classic Debian /boot
// layout the features expect (/boot/vmlinuz-<kver>, config-<kver>,
// System.map-<kver>). The from-source kernel packages ship these only under
// /usr/lib/modules/<kver>/ and leave /boot to the image; this stands in for
// the linux-update-symlinks step of a stock kernel postinst (no hooks run,
// matching INITRD=No).
const kernelLayoutScript = `set -eu
shopt -s nullglob
for dir in /usr/lib/modules/*/; do
	kver="$(basename "$dir")"
	[ -f "$dir/vmlinuz" ] || continue
	[ -e "/boot/vmlinuz-$kver" ] || install -D -m 0644 "$dir/vmlinuz" "/boot/vmlinuz-$kver"
	[ ! -f "$dir/config" ] || [ -e "/boot/config-$kver" ] || install -D -m 0644 "$dir/config" "/boot/config-$kver"
	[ ! -f "$dir/System.map" ] || [ -e "/boot/System.map-$kver" ] || install -D -m 0644 "$dir/System.map" "/boot/System.map-$kver"
done
`

// postScript runs every exec.post with $1 = a non-recursive bind of the
// configured root (plus /proc, /sys and /dev, as the builder's configure
// leaves them mounted), from /builder.
const postScript = `set -eufo pipefail
IFS=',' read -r -a features <<< "$BUILDER_FEATURES"
root=/tmp/glbx-post-root
mkdir "$root"
mount --bind / "$root"
for d in proc sys dev; do mount --rbind "/$d" "$root/$d"; done
for feature in "${features[@]}"; do
	if [ -e "/builder/features/$feature/exec.post" ]; then
		printf 'exec: %s\n' "/builder/features/$feature/exec.post"
		"/builder/features/$feature/exec.post" "$root" 2>&1 | sed 's/^/  /'
	fi
done
for d in proc sys dev; do umount -l "$root/$d"; done
umount -l "$root"
rmdir "$root"
`

// Fixed contents for the files mmdebstrap leaves behind (hostname and
// resolv.conf come from the build host there; fstab is its placeholder).
const (
	legacyHostname   = "localhost\n"
	legacyResolvConf = "# no name resolution at image build time\n"
	legacyFstab      = "# UNCONFIGURED FSTAB FOR BASE SYSTEM\n"
)

// Build runs the builder's bootstrap and configure stages (see LegacyRootfs).
func (n *LegacyRootfs) Build(ctx artifact.BuildContext) ([]artifact.Output, error) {
	ls := n.set
	store := ctx.Store
	l := log.From(ctx.Ctx, log.Rootfs)
	base := n.Base()

	ts, err := n.timestamp()
	if err != nil {
		return nil, err
	}
	trees, err := ls.staticTrees()
	if err != nil {
		return nil, err
	}
	pass1, pass2, layer1, err := n.installSets(store, ctx.Inputs)
	if err != nil {
		return nil, err
	}
	l.Info("%d bootstrap packages, %d feature packages, %d configure-tooling packages", len(pass1), len(pass2), len(layer1))
	for _, s := range n.plan.Skipped {
		l.Info("skipped %s (%s)", s.Name, s.Reason)
	}

	stubPath := ls.stubPath
	if stubPath == "" {
		stubPath = container.StubPath()
	}
	stack, err := container.NewStack(container.StackConfig{Ctx: ctx.Ctx, StubPath: stubPath})
	if err != nil {
		return nil, err
	}
	defer stack.Close()
	mountNS := stack.MountNS

	scratch, err := ls.legacyScratch()
	if err != nil {
		return nil, fmt.Errorf("create .build scratch: %w", err)
	}
	defer removeScratch(mountNS, scratch)

	asm, err := newOverlayAssembly(mountNS, lowerSize(ls.conf.TempfsSize))
	if err != nil {
		return nil, err
	}
	if err := asm.extractLayers(ctx.Ctx, store, append(append([]rootfsLocalPkg(nil), pass1...), pass2...), layer1); err != nil {
		return nil, err
	}
	if err := asm.mountBuild(ctx.Ctx); err != nil {
		return nil, err
	}
	paths1, err := n.stage(asm, store, pass1, ctx.Inputs)
	if err != nil {
		return nil, err
	}
	paths2, err := n.stage(asm, store, pass2, ctx.Inputs)
	if err != nil {
		return nil, err
	}
	merged := asm.paths.merged

	env := legacyEnv(n.res, ls.arch, ls.conf.TempfsSize, ts)
	dpkgEnv := append(append([]string(nil), env...), "DEBIAN_FRONTEND=noninteractive")

	// Pass 1: the bootstrap.
	l.Info("pass 1: bootstrap")
	c1, err := asm.newContainer(ctx.Ctx, stubPath)
	if err != nil {
		return nil, err
	}
	err = dpkgInstall(ctx.Ctx, c1, dpkgEnv, len(paths1), append([]string{"dpkg", "--unpack", "--force-depends"}, paths1...)...)
	c1.Close()
	if err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	for _, f := range []struct{ path, data string }{{"/etc/hostname", legacyHostname}, {"/etc/resolv.conf", legacyResolvConf}, {"/etc/fstab", legacyFstab}} {
		if err := removeIfExists(mountNS, merged+f.path); err != nil {
			return nil, err
		}
		if err := writeThroughMountNS(mountNS, merged+f.path, []byte(f.data), 0644); err != nil {
			return nil, fmt.Errorf("write %s: %w", f.path, err)
		}
	}

	bdir, err := stageBuilder(ctx.Ctx, mountNS, merged, []builderPart{
		{tree: n.plan.Configure, into: "features"},
		{tree: trees.cert, into: "cert"},
	}, scratch, ts)
	if err != nil {
		return nil, err
	}

	outs, err := n.configure(ctx.Ctx, asm, stubPath, store, env, dpkgEnv, paths2, base)
	if err != nil {
		return nil, err
	}

	if err := bdir.remove(); err != nil {
		return nil, err
	}
	if err := asm.removeInstallerLogs(); err != nil {
		return nil, err
	}
	if err := asm.teardownDebs(); err != nil {
		return nil, err
	}
	for _, d := range []string{"proc", "sys", "dev", "run", "tmp"} {
		if err := removeDirContents(mountNS, merged+"/"+d); err != nil {
			return nil, fmt.Errorf("empty /%s: %w", d, err)
		}
	}
	if err := asm.unmountBuild(); err != nil {
		return nil, err
	}
	if err := asm.dropToolingTraces(ctx.Ctx); err != nil {
		return nil, fmt.Errorf("drop configure-tooling traces: %w", err)
	}
	asm.userXattrFinal = true
	final, err := asm.mountFinal(ctx.Ctx)
	if err != nil {
		return nil, err
	}
	l.Info("packing %s.tar.gz", base)
	tarHash, err := packFromMountNS(ctx.Ctx, mountNS, store, []string{"bash", "-c",
		`set -o pipefail; tar --create --mtime="@$1" --sort name --xattrs --xattrs-include 'security.*' --numeric-owner --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime --transform 's|^\./||' --directory "$2" . | gzip -n`,
		"pack", fmt.Sprint(ts), final})
	if err != nil {
		return nil, fmt.Errorf("pack rootfs: %w", err)
	}
	outs = append(outs, artifact.Output{Name: base + ".tar.gz", Hash: tarHash})

	extras, err := harvestScratch(ctx.Ctx, store, scratch, nil)
	if err != nil {
		return nil, err
	}
	outs = append(outs, extras...)
	sort.Slice(outs, func(i, j int) bool { return outs[i].Name < outs[j].Name })
	return outs, nil
}

// stage binds a pass's .debs into /pkgs and returns their in-container paths.
func (n *LegacyRootfs) stage(asm *overlayAssembly, store *objstore.Store, pkgs []rootfsLocalPkg, inputs map[string]objstore.Hash) ([]string, error) {
	if len(pkgs) == 0 {
		return nil, nil
	}
	paths, err := asm.stageDebs(store, pkgs, inputs)
	if err != nil {
		return nil, fmt.Errorf("stage .debs: %w", err)
	}
	if len(paths) != len(pkgs) {
		return nil, fmt.Errorf("staged %d of %d .debs", len(paths), len(pkgs))
	}
	return paths, nil
}

// configure runs exec.early, dpkg pass 2, the feature stages and exec.post in
// one container, then records .manifest and .release.
func (n *LegacyRootfs) configure(ctx context.Context, asm *overlayAssembly, stubPath string, store *objstore.Store, env, dpkgEnv, paths2 []string, base string) ([]artifact.Output, error) {
	l := log.From(ctx, log.Rootfs)
	c, err := asm.newContainer(ctx, stubPath)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	l.Info("exec.early")
	if err := execIn(ctx, c, env, nil, "/", "bash", "-c", configureScript, "configure.chroot", "early"); err != nil {
		return nil, fmt.Errorf("exec.early: %w", err)
	}
	if len(paths2) > 0 {
		l.Info("pass 2: feature packages")
		if err := dpkgInstall(ctx, c, append(dpkgEnv, "INITRD=No"), len(paths2), append([]string{"dpkg", "--unpack", "--force-depends"}, paths2...)...); err != nil {
			return nil, fmt.Errorf("feature packages: %w", err)
		}
		if err := execIn(ctx, c, env, nil, "/", "bash", "-c", kernelLayoutScript, "kernel-layout"); err != nil {
			return nil, fmt.Errorf("kernel layout: %w", err)
		}
	}
	l.Info("file.include, file.include.stat, exec.config, exec.late, file.exclude")
	if err := execIn(ctx, c, env, nil, "/", "bash", "-c", configureScript, "configure.chroot", "late"); err != nil {
		return nil, fmt.Errorf("configure: %w", err)
	}
	l.Info("exec.post")
	if err := execIn(ctx, c, env, nil, "/builder", "bash", "-c", postScript, "configure"); err != nil {
		return nil, fmt.Errorf("exec.post: %w", err)
	}
	manifest, err := execToStore(ctx, c, store, env, "/", "dpkg-query", "--show", "--showformat=${binary:Package} ${Version}\n")
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	release, err := pipeFromContainer(c, store, "/etc/os-release")
	if err != nil {
		return nil, fmt.Errorf("release: %w", err)
	}
	return []artifact.Output{
		{Name: base + ".manifest", Hash: manifest},
		{Name: base + ".release", Hash: release},
	}, nil
}
