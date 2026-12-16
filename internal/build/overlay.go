package build

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/debian/index"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// overlayAssembly is the shared mechanics of every overlay-based rootfs build
// (the plain rootfs and the legacy-builder rootfs): a tmpfs workspace with the
// three layers, the build overlay (Layer 0 + Layer 1 lower, Layer 2 upper),
// .deb staging under /pkgs, the dpkg install steps, teardown, and the
// deterministic pack of Layer 2 over Layer 0 (Layer 1 is discarded).
type overlayAssembly struct {
	mountNS   *container.MountNS
	paths     *rootfsPaths
	pkgMounts []string
	pkgsDir   bool
	// userXattrFinal mounts the final overlay with userxattr, so directories
	// made opaque in Layer 2 (removed, then recreated) hide their Layer 0
	// content.
	userXattrFinal bool
}

// newOverlayAssembly mounts a tmpfs workspace of the given size (e.g. "4g")
// and creates the layer directories.
func newOverlayAssembly(mountNS *container.MountNS, size string) (*overlayAssembly, error) {
	work, err := mountNS.MkTempDir("/tmp", "glbx-rootfs-")
	if err != nil {
		return nil, fmt.Errorf("mktempdir: %w", err)
	}
	if err := mountNS.Mount("tmpfs", work, "tmpfs", 0, "size="+size); err != nil {
		return nil, fmt.Errorf("mount tmpfs: %w", err)
	}
	p := &rootfsPaths{
		work:       work,
		layer0:     work + "/layer0",
		layer1:     work + "/layer1",
		layer2:     work + "/layer2",
		layer2work: work + "/layer2.work",
		merged:     work + "/merged",
		final:      work + "/final",
	}
	for _, d := range []string{p.layer0, p.layer1, p.layer2, p.layer2work, p.merged, p.final} {
		if err := mountNS.Mkdir(d, 0755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	return &overlayAssembly{mountNS: mountNS, paths: p}, nil
}

// extractLayers populates layer0 (local install set) and layer1 (filtered
// lockfile packages) by raw-extracting each .deb. Also creates the proc/sys/dev
// mount point dirs in layer0 — base-files supplies the rest of the layout.
func (o *overlayAssembly) extractLayers(ctx context.Context, store *objstore.Store, installPkgs []rootfsLocalPkg, layer1Pkgs []*index.Package) error {
	l := log.From(ctx, log.Rootfs)

	l.Info("extracting Layer 0 (local packages)")
	for _, lp := range installPkgs {
		blobPath, err := store.Blobs.Path(lp.debHash)
		if err != nil {
			return fmt.Errorf("local deb blob %s (%s) not in store", lp.debHash, lp.name)
		}
		if err := container.Run(o.mountNS, &container.ExecRequest{
			Argv: []string{"dpkg-deb", "-x", blobPath, o.paths.layer0},
			Env:  []string{"DEBIAN_FRONTEND=noninteractive"},
			Cwd:  "/",
		}); err != nil {
			return fmt.Errorf("extract layer0 %s: %w", lp.name, err)
		}
	}

	l.Info("extracting Layer 1 (lockfile packages)")
	if err := extractDebsRaw(ctx, o.mountNS, store, layer1Pkgs, o.paths.layer1, log.Rootfs); err != nil {
		return err
	}

	for _, d := range []string{"proc", "sys", "dev"} {
		o.mountNS.Mkdir(o.paths.layer0+"/"+d, 0755)
	}
	return nil
}

// mountBuild mounts the build overlay (layer0 + layer1 lower, layer2 upper) at
// the merged directory.
func (o *overlayAssembly) mountBuild(ctx context.Context) error {
	p := o.paths
	overlayOpts := fmt.Sprintf("lowerdir=%s:%s,upperdir=%s,workdir=%s,userxattr", p.layer0, p.layer1, p.layer2, p.layer2work)
	if err := o.mountNS.Mount("overlay", p.merged, "overlay", 0, overlayOpts); err != nil {
		return fmt.Errorf("mount overlay: %w", err)
	}
	log.From(ctx, log.Rootfs).Debug("overlay mounted at %s", p.merged)
	return nil
}

// stageDebs bind-mounts each locally-built .deb into merged/pkgs/ at its
// canonical <name>_<ver>_<arch>.deb path (see setupRootfsRepo) and returns the
// in-container paths, in the given order. It may be called more than once;
// every staged .deb is unbound by teardownDebs.
func (o *overlayAssembly) stageDebs(store *objstore.Store, pkgs []rootfsLocalPkg, inputs map[string]objstore.Hash) ([]string, error) {
	if !o.pkgsDir {
		if err := o.mountNS.Mkdir(o.paths.merged+"/pkgs", 0755); err != nil {
			return nil, fmt.Errorf("mkdir /pkgs: %w", err)
		}
		o.pkgsDir = true
	}
	mounted, err := bindRootfsDebs(o.mountNS, store, pkgs, inputs, o.paths.merged)
	if err != nil {
		return nil, err
	}
	o.pkgMounts = append(o.pkgMounts, mounted...)
	var inContainer []string
	for _, m := range mounted {
		inContainer = append(inContainer, m[len(o.paths.merged):])
	}
	return inContainer, nil
}

// newContainer pivots a container into the merged overlay.
func (o *overlayAssembly) newContainer(ctx context.Context, stubPath string) (*container.Container, error) {
	cont, err := container.NewContainer(container.ContainerConfig{
		Ctx:      ctx,
		Parent:   o.mountNS,
		StubPath: stubPath,
		Rootfs:   o.paths.merged,
	})
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}
	return cont, nil
}

// dpkgInstall runs the unpack-all-then-configure install: unpackArgv (a dpkg
// --unpack --force-depends invocation over the staged .debs) and then
// `dpkg --configure --pending`.
func dpkgInstall(ctx context.Context, cont *container.Container, env []string, n int, unpackArgv ...string) error {
	l := log.From(ctx, log.Rootfs)
	l.Info("dpkg --unpack --force-depends (%d local packages)", n)
	if err := execIn(ctx, cont, env, nil, "/", unpackArgv...); err != nil {
		return fmt.Errorf("dpkg --unpack: %w", err)
	}
	l.Info("dpkg --configure --pending")
	if err := execIn(ctx, cont, env, nil, "/", "dpkg", "--configure", "--pending"); err != nil {
		return fmt.Errorf("dpkg --configure --pending: %w", err)
	}
	return nil
}

// removeInstallerLogs drops dpkg's own install logs, which record wall-clock
// timestamps, as mmdebstrap does.
func (o *overlayAssembly) removeInstallerLogs() error {
	for _, p := range installerLogs {
		if err := removeIfExists(o.mountNS, o.paths.merged+p); err != nil {
			return err
		}
	}
	return nil
}

// teardownDebs tears down the /pkgs staging area before the overlay is
// unmounted so its removal is recorded in the writable upper layer and it does
// not appear in the packed rootfs: unmount each per-deb bind, unlink its
// target, then remove the now-empty directory.
func (o *overlayAssembly) teardownDebs() error {
	for _, p := range o.pkgMounts {
		if err := o.mountNS.Umount(p, syscall.MNT_DETACH); err != nil {
			return fmt.Errorf("unmount staged deb %s: %w", p, err)
		}
		if err := o.mountNS.Unlink(p); err != nil {
			return fmt.Errorf("remove staged deb %s: %w", p, err)
		}
	}
	o.pkgMounts = nil
	if o.pkgsDir {
		if err := o.mountNS.Rmdir(o.paths.merged + "/pkgs"); err != nil {
			return fmt.Errorf("remove /pkgs staging dir: %w", err)
		}
		o.pkgsDir = false
	}
	return nil
}

// unmountBuild unmounts the build overlay.
func (o *overlayAssembly) unmountBuild() error {
	if err := o.mountNS.Umount(o.paths.merged, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("umount overlay: %w", err)
	}
	return nil
}

// dropToolingTraces removes what deleting Layer 1 content left in Layer 2:
// whiteouts with no Layer 0 counterpart (in a directory Layer 0 lacks they
// would surface as bogus entries of the final overlay) and directories that
// exist only because Layer 1 had them and are now empty. Must run after
// unmountBuild.
func (o *overlayAssembly) dropToolingTraces(ctx context.Context) error {
	stdout, stderr, closeFn := log.NewExecWriters(ctx, log.Rootfs)
	defer closeFn()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devNull.Close()
	return container.Run(o.mountNS, &container.ExecRequest{
		Argv: []string{"bash", "-c", dropToolingTracesScript, "drop-tooling-traces", o.paths.layer2, o.paths.layer0, o.paths.layer1},
		Cwd:  "/",
		FDs:  []*os.File{devNull, stdout, stderr},
	})
}

const dropToolingTracesScript = `set -euo pipefail
upper="$1" l0="$2" l1="$3"
cd "$upper"
while IFS= read -r -d '' p; do
	[ "$(stat -c %t:%T "$p")" = 0:0 ] || continue
	if [ ! -e "$l0/$p" ] && [ ! -L "$l0/$p" ]; then
		rm -f "$p"
	fi
done < <(find . -type c -print0)
while IFS= read -r -d '' p; do
	[ -z "$(ls -A "$p")" ] || continue
	if [ ! -e "$l0/$p" ] && [ -d "$l1/$p" ] && [ ! -L "$l1/$p" ]; then
		rmdir "$p"
	fi
done < <(find . -mindepth 1 -depth -type d -print0)
`

// mountFinal mounts the final read-only overlay (layer2 on top of layer0) and
// returns its path.
func (o *overlayAssembly) mountFinal(ctx context.Context) (string, error) {
	finalOpts := fmt.Sprintf("lowerdir=%s:%s", o.paths.layer2, o.paths.layer0)
	if o.userXattrFinal {
		finalOpts += ",userxattr"
	}
	if err := o.mountNS.Mount("overlay", o.paths.final, "overlay", 0, finalOpts); err != nil {
		return "", fmt.Errorf("mount final overlay: %w", err)
	}
	log.From(ctx, log.Rootfs).Debug("final overlay (layer0 + layer2) mounted at %s", o.paths.final)
	return o.paths.final, nil
}

// packFromMountNS runs argv (a command writing an archive of the final tree to
// stdout) in the mount namespace and streams its stdout into the object store.
func packFromMountNS(ctx context.Context, mountNS *container.MountNS, store *objstore.Store, argv []string) (objstore.Hash, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("create pipe: %w", err)
	}

	devNull, err := os.Open("/dev/null")
	if err != nil {
		pr.Close()
		pw.Close()
		return objstore.Hash{}, fmt.Errorf("open /dev/null: %w", err)
	}
	defer devNull.Close()

	_, stderrFD, closeFn := log.NewExecWriters(ctx, log.Rootfs)

	pid, err := mountNS.Exec(&container.ExecRequest{
		Argv: argv,
		Cwd:  "/",
		FDs:  []*os.File{devNull, pw, stderrFD},
	})
	pw.Close()
	stderrFD.Close()
	if err != nil {
		closeFn()
		pr.Close()
		return objstore.Hash{}, fmt.Errorf("exec %s: %w", argv[0], err)
	}

	hash, err := store.Blobs.Store(pr)
	pr.Close()
	if err != nil {
		mountNS.Wait(pid)
		closeFn()
		return objstore.Hash{}, fmt.Errorf("store archive blob: %w", err)
	}

	exitCode, err := mountNS.Wait(pid)
	closeFn()
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("wait %s: %w", argv[0], err)
	}
	if exitCode != 0 {
		return objstore.Hash{}, fmt.Errorf("%s exited with code %d", argv[0], exitCode)
	}
	return hash, nil
}
