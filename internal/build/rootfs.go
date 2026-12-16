package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/debian/index"
	"github.com/gardenlinux/glbx/internal/dirhash"
	"github.com/gardenlinux/glbx/internal/install"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// rootfsSeed is the per-type identity seed for the rootfs, folded in after the
// global seed so regenerating it invalidates exactly the rootfs identities.
// Regenerate when a change makes rootfs derivation incompatible with prior cache
// entries:
//
//	openssl rand -hex 16
const rootfsSeed = "7660faeb2aa71b81e57e0fd70b9dc1d6"

// Rootfs represents a root filesystem artifact assembled via the three-layer
// overlay model:
//   - Layer 0: locally-built packages (raw extracted)
//   - Layer 1: lockfile packages for Debian infrastructure (raw extracted,
//     filtered to exclude anything already in Layer 0)
//   - Layer 2: upper dir capturing mutations from `dpkg --unpack` /
//     `dpkg --configure --pending` (postinst scripts, ldconfig,
//     update-alternatives, etc.)
//
// Final output = Layer 0 + Layer 2 (Layer 1 is discarded).
type Rootfs struct {
	Label      string
	Arch       string
	DirectDeps []*debianBinaryPkg
	store      *objstore.Store
	identity   objstore.Hash
	baseDir    string
	stubPath   string
}

// RootfsConfig holds the parameters for constructing a new Rootfs artifact.
type RootfsConfig struct {
	Label    string
	Arch     string
	Store    *objstore.Store
	PkgSet   *PackageSet
	BaseDir  string
	StubPath string
}

// NewRootfs creates a new Rootfs variant artifact. It reads
// rootfs-<label>.yml from BaseDir and resolves src:pkg entries to binary
// package artifacts via the PackageSet.
func NewRootfs(cfg RootfsConfig) (*Rootfs, error) {
	// Entries are already resolved for cfg.Arch: architecture-qualified ones
	// that do not apply are gone and the qualifiers are stripped.
	entries, err := buildcfg.LoadRootfsLabel(cfg.BaseDir, cfg.Label, cfg.Arch)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no rootfs-%s.yml found (or empty) in %s", cfg.Label, cfg.BaseDir)
	}

	var deps []*debianBinaryPkg
	for _, spec := range entries {
		parts := strings.SplitN(spec, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("rootfs-%s.yml: %q must be in src:pkg format", cfg.Label, spec)
		}
		bp, err := cfg.PkgSet.Binary(parts[0], parts[1])
		if err != nil {
			return nil, fmt.Errorf("rootfs-%s.yml: %w", cfg.Label, err)
		}
		deps = append(deps, bp)
	}

	return &Rootfs{
		Label:      cfg.Label,
		Arch:       cfg.Arch,
		DirectDeps: deps,
		store:      cfg.Store,
		baseDir:    cfg.BaseDir,
		stubPath:   cfg.StubPath,
	}, nil
}

func (r *Rootfs) Key() string {
	return fmt.Sprintf("rootfs:%s:%s", r.Label, r.Arch)
}

// newRootfsDirect creates a Rootfs with explicit deps (for testing).
func newRootfsDirect(label, arch string, deps []*debianBinaryPkg, store *objstore.Store) *Rootfs {
	return &Rootfs{
		Label:      label,
		Arch:       arch,
		DirectDeps: deps,
		store:      store,
	}
}

func (r *Rootfs) ShortName() string {
	return "rootfs-" + r.Label
}

func (r *Rootfs) GroupKey() string {
	return r.ShortName()
}

func (r *Rootfs) Depends() []artifact.Artifact {
	deps := make([]artifact.Artifact, len(r.DirectDeps))
	for i, bp := range r.DirectDeps {
		deps[i] = bp
	}
	return deps
}

// Includes returns no closure-only edges at the rootfs level — the rootfs
// already walks the full closure of its DirectDeps via Inputs() and
// allBinaryDeps(), pulling in sibling Includes transitively.
func (r *Rootfs) Includes() []artifact.Artifact { return nil }

func (r *Rootfs) OutputRefs(store *objstore.Store) (objstore.Hash, []objstore.Hash, error) {
	return artifact.ResolveOutputRefs(r, store)
}

// Inputs references the .deb and control outputs from each binary dependency.
func (r *Rootfs) Inputs() []artifact.Input {
	var inputs []artifact.Input
	for _, bp := range r.allBinaryDeps() {
		inputs = append(inputs, artifact.Input{
			Source: bp,
			Name:   bp.name + ".deb",
		})
		inputs = append(inputs, artifact.Input{
			Source: bp,
			Name:   "control:" + bp.name,
		})
	}
	return inputs
}

// allBinaryDeps walks the transitive closure of binary package dependencies
// (DirectDeps + their extraDeps + their sibling includes, recursively).
func (r *Rootfs) allBinaryDeps() []*debianBinaryPkg {
	return walkBinaries(r.DirectDeps)
}

func (r *Rootfs) Identity() (objstore.Hash, error) {
	if !r.identity.IsZero() {
		return r.identity, nil
	}

	parts := []string{artifact.IDSeed(), rootfsSeed, r.Label, r.Arch}

	// Fold the content hash of every pinned image-tooling file.
	if tools, err := r.loadImageToolingPins(); err == nil {
		for _, t := range tools {
			for _, f := range t.Files {
				parts = append(parts, f.Hash.String())
			}
		}
	}

	// Fold the content of the variant's setup-script directory. A symlinked
	// script folds its target string (not the pointed-to content), which is
	// deterministic; absence folds a fixed marker so it is stable and distinct.
	confDir := filepath.Join(r.baseDir, "rootfs-"+r.Label+".conf.d")
	if h, err := dirhash.HashDirectory(confDir); err == nil {
		parts = append(parts, "conf.d:"+h)
	} else {
		parts = append(parts, "conf.d:none")
	}

	for _, bp := range r.allBinaryDeps() {
		id, err := bp.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("get binary package identity for %s: %w", bp.name, err)
		}
		parts = append(parts, id.String())
	}

	hash := objstore.ConcatHash(parts...)
	r.identity = hash
	return hash, nil
}

// loadImageToolingPins reads the explicit rootfs-deps.yml pins.
func (r *Rootfs) loadImageToolingPins() ([]buildcfg.PinnedTool, error) {
	return buildcfg.LoadBuildDeps(filepath.Join(r.baseDir, "rootfs-deps.yml"))
}

// loadLockfileIndex builds a metadata-bearing index of the pinned image-
// configuration tooling (Layer 1) for the target architecture from the explicit
// rootfs-deps.yml pins (control stanzas read from the .deb blobs).
func (r *Rootfs) loadLockfileIndex() (*index.Index, error) {
	tools, err := r.loadImageToolingPins()
	if err != nil {
		return nil, err
	}
	return pinnedToolingIndex(r.store, tools, r.Arch)
}

// rootfsLocalPkg holds a local package's name and .deb blob hash.
type rootfsLocalPkg struct {
	name    string
	debHash objstore.Hash
}

// buildLocalIndex constructs a package index from the source-build manifests of
// every binary in the build closure. Used to drive install.Resolve so we can
// narrow Layer 0 + Layer 2 to the actual runtime install closure of DirectDeps,
// dropping -dev / -static siblings that the build closure pulls in.
func (r *Rootfs) buildLocalIndex(store *objstore.Store) *index.Index {
	return makeLocalIndex(r.DirectDeps, store)
}

// rootfsPaths captures the layout of the in-MountNS workspace used during
// rootfs assembly.
type rootfsPaths struct {
	work       string
	layer0     string
	layer1     string
	layer2     string
	layer2work string
	merged     string
	final      string
}

// Build assembles the rootfs using the three-layer overlay model.
func (r *Rootfs) Build(ctx artifact.BuildContext) ([]artifact.Output, error) {
	store := ctx.Store
	l := log.From(ctx.Ctx, log.Rootfs)
	l.Info("building rootfs")

	localPkgs, err := r.collectLocalPkgs(ctx.Inputs)
	if err != nil {
		return nil, err
	}
	l.Info("%d local packages available", len(localPkgs))

	installPkgs, err := r.narrowInstallSet(localPkgs, store)
	if err != nil {
		return nil, err
	}
	l.Info("%d packages in runtime install set (Layer 0 + Layer 2)", len(installPkgs))

	installNames := make(map[string]bool, len(installPkgs))
	for _, lp := range installPkgs {
		installNames[lp.name] = true
	}
	layer1Pkgs, err := r.loadLayer1Pkgs(installNames)
	if err != nil {
		return nil, err
	}
	l.Info("%d lockfile packages for Layer 1 (after filtering)", len(layer1Pkgs))

	stubPath := r.stubPath
	if stubPath == "" {
		stubPath = container.StubPath()
	}
	stack, err := container.NewStack(container.StackConfig{
		Ctx:      ctx.Ctx,
		StubPath: stubPath,
	})
	if err != nil {
		return nil, err
	}
	defer stack.Close()
	mountNS := stack.MountNS

	asm, err := newOverlayAssembly(mountNS, "4g")
	if err != nil {
		return nil, err
	}

	if err := asm.extractLayers(ctx.Ctx, store, installPkgs, layer1Pkgs); err != nil {
		return nil, err
	}

	if err := r.runDpkg(ctx.Ctx, asm, store, installPkgs, ctx.Inputs, stubPath); err != nil {
		return nil, err
	}

	return r.packFinal(ctx.Ctx, asm, store)
}

// collectLocalPkgs separates the .deb inputs from ctx.Inputs into a slice,
// returning an error if no .debs are present.
func (r *Rootfs) collectLocalPkgs(inputs map[string]objstore.Hash) ([]rootfsLocalPkg, error) {
	var localPkgs []rootfsLocalPkg
	for name, hash := range inputs {
		if strings.HasSuffix(name, ".deb") {
			pkgName := strings.TrimSuffix(name, ".deb")
			localPkgs = append(localPkgs, rootfsLocalPkg{name: pkgName, debHash: hash})
		}
	}
	if len(localPkgs) == 0 {
		return nil, fmt.Errorf("rootfs: no .deb packages to install")
	}
	return localPkgs, nil
}

// narrowInstallSet runs install.Resolve against the local index merged with the
// image-configuration tooling to drop build-only siblings (-dev, -static) from
// the runtime install closure while still resolving externals (e.g. libc6) that
// Layer 1 supplies.
func (r *Rootfs) narrowInstallSet(localPkgs []rootfsLocalPkg, store *objstore.Store) ([]rootfsLocalPkg, error) {
	localIdx := r.buildLocalIndex(store)
	resolveIdx := localIdx
	if toolingIdx, err := r.loadLockfileIndex(); err == nil {
		// Local packages override same-named tooling: the shipping set resolves
		// against the locally-built packages' own dependency metadata, which is
		// what the image actually installs.
		resolveIdx = toolingIdx.Merge(localIdx)
	}
	directNames := make([]string, len(r.DirectDeps))
	for i, bp := range r.DirectDeps {
		directNames[i] = bp.name
	}
	resolved, err := install.Resolve(resolveIdx, r.Arch, directNames)
	if err != nil {
		return nil, fmt.Errorf("resolve rootfs install set: %w", err)
	}
	resolvedNames := make(map[string]bool, len(resolved))
	for _, pkg := range resolved {
		resolvedNames[pkg.Name] = true
	}
	// Keep only locally-built packages in the install set; Layer 1 externals
	// stay in Layer 1 and are discarded from the final image.
	var installPkgs []rootfsLocalPkg
	for _, lp := range localPkgs {
		if resolvedNames[lp.name] {
			installPkgs = append(installPkgs, lp)
		}
	}
	return installPkgs, nil
}

// loadLayer1Pkgs returns the lockfile packages minus those already provided by
// Layer 0 (matched by name). The filter set must be the names actually
// extracted into Layer 0 (the narrowed install set), not the full build
// closure: a package can appear in the build closure as a sibling-include
// (e.g. libc-bin pulled in by libc6's runtime_depends for source-build
// install-check coupling) without being part of the rootfs's runtime install
// set, in which case the lockfile-mirror copy is still what belongs in Layer 1.
func (r *Rootfs) loadLayer1Pkgs(installNames map[string]bool) ([]*index.Package, error) {
	lockfileIdx, err := r.loadLockfileIndex()
	if err != nil {
		return nil, fmt.Errorf("load rootfs lockfile: %w", err)
	}
	var layer1Pkgs []*index.Package
	for _, pkg := range lockfileIdx.All() {
		if !installNames[pkg.Name] {
			layer1Pkgs = append(layer1Pkgs, pkg)
		}
	}
	return layer1Pkgs, nil
}

// runDpkg mounts the build overlay (layer0 + layer1 lower, layer2 upper),
// bind-mounts local .debs into /pkgs, runs `dpkg --unpack` and
// `dpkg --configure --pending` inside the resulting container, then unmounts
// the overlay so packFinal can re-mount layer0 + layer2 read-only.
func (r *Rootfs) runDpkg(ctx context.Context, asm *overlayAssembly, store *objstore.Store, installPkgs []rootfsLocalPkg, inputs map[string]objstore.Hash, stubPath string) error {
	mountNS := asm.mountNS
	paths := asm.paths

	if err := asm.mountBuild(ctx); err != nil {
		return err
	}

	if _, err := asm.stageDebs(store, installPkgs, inputs); err != nil {
		return fmt.Errorf("setup rootfs repo: %w", err)
	}

	cont, err := asm.newContainer(ctx, stubPath)
	if err != nil {
		return err
	}

	epoch, err := r.sourceDateEpoch()
	if err != nil {
		cont.Close()
		return err
	}
	rootEnv := []string{
		"HOME=/root",
		"LANG=C.UTF-8",
		"DEBIAN_FRONTEND=noninteractive",
		fmt.Sprintf("SOURCE_DATE_EPOCH=%d", epoch),
	}

	if err := dpkgInstall(ctx, cont, rootEnv, len(installPkgs), "sh", "-c",
		"dpkg --unpack --force-depends /pkgs/*.deb"); err != nil {
		cont.Close()
		return err
	}

	if err := r.runConfScripts(ctx, cont, mountNS, rootEnv, paths); err != nil {
		cont.Close()
		return err
	}

	cont.Close()

	if err := asm.removeInstallerLogs(); err != nil {
		return err
	}
	if err := asm.teardownDebs(); err != nil {
		return err
	}

	// Tear down the conf.d staging area the same way, before the overlay is
	// unmounted, so the setup scripts are not recorded in the packed rootfs. The
	// directory is always present (runConfScripts creates it unconditionally),
	// empty when the variant ships no scripts.
	if err := removeDirContents(mountNS, paths.merged+confScriptDir); err != nil {
		return fmt.Errorf("clear conf.d staging: %w", err)
	}
	if err := mountNS.Rmdir(paths.merged + confScriptDir); err != nil {
		return fmt.Errorf("remove conf.d staging dir: %w", err)
	}

	return asm.unmountBuild()
}

// installerLogs are written by the rootfs install step itself and carry
// install-time timestamps.
var installerLogs = []string{"/var/log/dpkg.log", "/var/log/alternatives.log"}

// sourceDateEpoch is the newest changelog date among the rootfs's locally
// built source packages, exported as SOURCE_DATE_EPOCH while installing so
// tools that stamp the current date (sysusers, useradd) stay deterministic.
func (r *Rootfs) sourceDateEpoch() (int64, error) {
	return newestChangelogEpoch(r.allBinaryDeps())
}

// newestChangelogEpoch is the newest top changelog date over the source builds
// of the given binaries.
func newestChangelogEpoch(bins []*debianBinaryPkg) (int64, error) {
	var newest int64
	seen := make(map[*DebianPkgBuild]bool)
	for _, bp := range bins {
		if seen[bp.sourceBuild] {
			continue
		}
		seen[bp.sourceBuild] = true
		e, err := bp.sourceBuild.changelogEpoch()
		if err != nil {
			return 0, fmt.Errorf("changelog date of %s: %w", bp.sourceBuild.Name, err)
		}
		if e > newest {
			newest = e
		}
	}
	return newest, nil
}

// removeIfExists unlinks path through the mount namespace; a missing file is
// not an error.
func removeIfExists(mountNS *container.MountNS, path string) error {
	f, err := mountNS.Open(path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	f.Close()
	if err := mountNS.Unlink(path); err != nil {
		return fmt.Errorf("unlink %s: %w", path, err)
	}
	return nil
}

// confScriptDir is the in-rootfs staging path the variant's setup scripts are
// copied to for execution. It is removed before the rootfs is packed, so it
// never appears in the output.
const confScriptDir = "/glbx-conf.d"

// runConfScripts creates the conf.d staging directory in the merged overlay,
// then copies the executable files of the variant's rootfs-<label>.conf.d
// directory into it and runs each inside the container, in byte-wise name order,
// with the rootfs as /. Scripts are run by their shebang (#!/bin/bash); a
// non-zero exit fails the build. A missing or empty conf.d directory leaves the
// staging directory empty. A script reached through a symlink is read with the
// symlink followed, so one variant's conf.d may link to another's to share a
// single source. The staging directory is always created so the caller's
// teardown can remove it unconditionally.
func (r *Rootfs) runConfScripts(ctx context.Context, cont *container.Container, mountNS *container.MountNS, env []string, paths *rootfsPaths) error {
	l := log.From(ctx, log.Rootfs)

	if err := mountNS.Mkdir(paths.merged+confScriptDir, 0755); err != nil {
		return fmt.Errorf("mkdir conf.d staging: %w", err)
	}

	confDir := filepath.Join(r.baseDir, "rootfs-"+r.Label+".conf.d")
	entries, err := os.ReadDir(confDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", confDir, err)
	}

	var names []string
	for _, e := range entries {
		// Stat follows symlinks: a linked script resolves to its regular-file
		// target, and only regular files are run.
		info, err := os.Stat(filepath.Join(confDir, e.Name()))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)

	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(confDir, name))
		if err != nil {
			return fmt.Errorf("read conf.d script %s: %w", name, err)
		}
		if err := writeThroughMountNS(mountNS, paths.merged+confScriptDir+"/"+name, data, 0755); err != nil {
			return fmt.Errorf("stage conf.d script %s: %w", name, err)
		}
	}

	for _, name := range names {
		l.Info("running conf.d script %s", name)
		if err := execIn(ctx, cont, env, nil, "/", confScriptDir+"/"+name); err != nil {
			return fmt.Errorf("conf.d script %s: %w", name, err)
		}
	}
	return nil
}

// writeThroughMountNS creates (or truncates) a file inside the mount namespace
// and writes data to it, via the fd the namespace hands back — the bytes land in
// the overlay without routing through an in-container process.
func writeThroughMountNS(mountNS *container.MountNS, path string, data []byte, mode uint32) error {
	f, err := mountNS.Open(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// removeDirContents recursively removes everything under dir, leaving dir itself
// in place. It operates through the mount namespace so removals land in the
// writable overlay layer; directory entries are read from the fd the namespace
// returns. A missing dir is not an error.
func removeDirContents(mountNS *container.MountNS, dir string) error {
	f, err := mountNS.Open(dir, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open %s: %w", dir, err)
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}

	for _, e := range entries {
		path := dir + "/" + e.Name()
		if e.IsDir() {
			if err := removeDirContents(mountNS, path); err != nil {
				return err
			}
			if err := mountNS.Rmdir(path); err != nil {
				return fmt.Errorf("rmdir %s: %w", path, err)
			}
		} else {
			if err := mountNS.Unlink(path); err != nil {
				return fmt.Errorf("unlink %s: %w", path, err)
			}
		}
	}
	return nil
}

// packFinal mounts the final read-only overlay (layer2 on top of layer0) and
// packs it as a deterministic tar.gz blob in the object store.
func (r *Rootfs) packFinal(ctx context.Context, asm *overlayAssembly, store *objstore.Store) ([]artifact.Output, error) {
	l := log.From(ctx, log.Rootfs)

	final, err := asm.mountFinal(ctx)
	if err != nil {
		return nil, err
	}

	l.Info("packing as tar.gz")
	tarHash, err := packFromMountNS(ctx, asm.mountNS, store, []string{"tar", "-czf", "-", "--mtime=@0", "--sort=name",
		"--numeric-owner", "-C", final, "."})
	if err != nil {
		return nil, fmt.Errorf("pack rootfs tar: %w", err)
	}

	return []artifact.Output{
		{Name: "rootfs.tar.gz", Hash: tarHash},
	}, nil
}

// bindRootfsDebs bind-mounts each locally-built .deb into rootfs/pkgs/ (which
// must exist) at its canonical <name>_<ver>_<arch>.deb path so an
// in-container `dpkg --unpack` step has every package available. No apt repo
// metadata is written — installation is dpkg-only. It returns the target paths
// it mounted, in input order, so the staging area can be torn down before the
// image is packed.
func bindRootfsDebs(mountNS *container.MountNS, store *objstore.Store, localPkgs []rootfsLocalPkg, inputs map[string]objstore.Hash, rootfs string) ([]string, error) {

	var mounted []string
	for _, lp := range localPkgs {
		blobPath, err := store.Blobs.Path(lp.debHash)
		if err != nil {
			continue
		}

		controlKey := "control:" + lp.name
		controlHash, hasControl := inputs[controlKey]

		var pkg *index.Package
		if hasControl {
			if cp, err := store.Blobs.Path(controlHash); err == nil {
				f, err := os.Open(cp)
				if err == nil {
					idx, err := index.Load(f)
					f.Close()
					if err == nil && idx.Len() > 0 {
						pkg = idx.All()[0]
					}
				}
			}
		}

		var debName string
		if pkg != nil {
			debName = fmt.Sprintf("%s_%s_%s.deb", pkg.Name, pkg.Version, pkg.Architecture)
		} else {
			debName = lp.name + ".deb"
		}

		targetPath := rootfs + "/pkgs/" + debName
		if err := mountNS.CreateFile(targetPath, 0644); err != nil {
			continue
		}
		if err := mountNS.Mount(blobPath, targetPath, "", syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			continue
		}
		mounted = append(mounted, targetPath)
	}

	return mounted, nil
}
