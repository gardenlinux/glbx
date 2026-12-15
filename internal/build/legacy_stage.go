package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/legacy/features"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// builderPart is one staged tree placed under /builder: its entries land at
// /builder/<into>/<rel>.
type builderPart struct {
	tree *features.StagedTree
	into string
}

// legacyTrees are the non-feature staged inputs of legacy-builder/, built
// once per set. Each is hashed into identities and staged from the same
// value.
type legacyTrees struct {
	cert, helpers, defs *features.StagedTree
}

func (ls *LegacySet) staticTrees() (*legacyTrees, error) {
	if ls.trees != nil {
		return ls.trees, nil
	}
	cert, err := features.NewStagedTree(filepath.Join(ls.dir, "cert"), []string{"."})
	if err != nil {
		return nil, fmt.Errorf("legacy-builder/cert: %w", err)
	}
	// Private keys (<name>.key next to <name>.crt, as in Garden Linux's cert/)
	// are read only by the host-side signing service; they never enter a sandbox
	// or an identity.
	cert.DropFiles("*.key")
	helpers, err := features.NewStagedTree(filepath.Join(ls.dir, "helpers"), []string{"."})
	if err != nil {
		return nil, fmt.Errorf("legacy-builder/helpers: %w", err)
	}
	defs, err := features.NewStagedTree(ls.dir, []string{"requirements.defs"})
	if err != nil {
		return nil, fmt.Errorf("legacy-builder/requirements.defs: %w", err)
	}
	ls.trees = &legacyTrees{cert: cert, helpers: helpers, defs: defs}
	return ls.trees, nil
}

// extractTarStream runs `tar -x` in env with dir as target, feeding it the
// archive write produces. Running tar as the sandbox's root keeps the
// archive's owners and modes exactly, independent of any umask.
func extractTarStream(ctx context.Context, env container.ExecEnv, dir string, write func(io.Writer) error) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	_, stderr, closeFn := log.NewExecWriters(ctx, log.Exec)
	defer closeFn()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		pr.Close()
		pw.Close()
		return err
	}
	defer devNull.Close()
	pid, err := env.Exec(&container.ExecRequest{
		Argv: []string{"tar", "-x", "-f", "-", "-C", dir, "--same-owner", "--same-permissions"},
		Cwd:  "/",
		FDs:  []*os.File{pr, devNull, stderr},
	})
	pr.Close()
	stderr.Close()
	if err != nil {
		pw.Close()
		return fmt.Errorf("exec tar: %w", err)
	}
	werr := write(pw)
	pw.Close()
	code, err := env.Wait(pid)
	if werr != nil {
		return werr
	}
	if err != nil {
		return fmt.Errorf("wait tar: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("tar -x exited with code %d", code)
	}
	return nil
}

// builderDir is a staged /builder inside a container root: a tmpfs holding the
// phase's staged trees, remounted read-only, with the writable on-disk
// .build scratch directory bound over /builder/.build.
type builderDir struct {
	mountNS  *container.MountNS
	path     string // in the mount namespace
	hostDir  string // host scratch behind /builder/.build
	buildMnt string
}

// stageBuilder creates root+"/builder" and populates it. hostScratch is the
// on-disk directory exposed as /builder/.build.
func stageBuilder(ctx context.Context, mountNS *container.MountNS, root string, parts []builderPart, hostScratch string, mtime int64) (*builderDir, error) {
	b := &builderDir{mountNS: mountNS, path: root + "/builder", hostDir: hostScratch}
	if err := mountNS.Mkdir(b.path, 0755); err != nil {
		return nil, fmt.Errorf("mkdir /builder: %w", err)
	}
	if err := mountNS.Mount("tmpfs", b.path, "tmpfs", 0, "mode=0755,size=2g"); err != nil {
		return nil, fmt.Errorf("mount /builder tmpfs: %w", err)
	}
	for _, p := range parts {
		dst := b.path
		if p.into != "" {
			dst += "/" + p.into
			if err := mountNS.Mkdir(dst, 0755); err != nil {
				return nil, fmt.Errorf("mkdir /builder/%s: %w", p.into, err)
			}
		}
		tree := p.tree
		if err := extractTarStream(ctx, mountNS, dst, func(w io.Writer) error { return tree.WriteTar(w, mtime) }); err != nil {
			return nil, fmt.Errorf("stage /builder/%s: %w", p.into, err)
		}
	}
	b.buildMnt = b.path + "/.build"
	if err := mountNS.Mkdir(b.buildMnt, 0755); err != nil {
		return nil, fmt.Errorf("mkdir /builder/.build: %w", err)
	}
	if err := mountNS.Mount(hostScratch, b.buildMnt, "", syscall.MS_BIND, ""); err != nil {
		return nil, fmt.Errorf("bind /builder/.build: %w", err)
	}
	if err := mountNS.Mount("", b.path, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
		return nil, fmt.Errorf("remount /builder read-only: %w", err)
	}
	return b, nil
}

// remove unmounts /builder and removes its mount point.
func (b *builderDir) remove() error {
	if err := b.mountNS.Umount(b.buildMnt, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("umount /builder/.build: %w", err)
	}
	if err := b.mountNS.Umount(b.path, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("umount /builder: %w", err)
	}
	if err := b.mountNS.Rmdir(b.path); err != nil {
		return fmt.Errorf("rmdir /builder: %w", err)
	}
	return nil
}

// legacyScratch creates the on-disk directory behind /builder/.build.
func (ls *LegacySet) legacyScratch() (string, error) {
	root := ls.scratchDir
	if root == "" {
		root = filepath.Join(objstore.DefaultRoot(), "tmp")
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, "glbx-legacy-")
}

// removeScratch removes a scratch directory, first from inside the mount
// namespace (a sandboxed process may have created files owned by a
// subordinate id the host user cannot remove).
func removeScratch(mountNS *container.MountNS, dir string) {
	if mountNS != nil {
		_ = container.Run(mountNS, &container.ExecRequest{Argv: []string{"rm", "-rf", "--one-file-system", dir}, Cwd: "/"})
	}
	_ = os.RemoveAll(dir)
}

// harvestScratch stores every regular file left in the scratch directory
// whose name is not in skip, as outputs named by file name.
func harvestScratch(ctx context.Context, store *objstore.Store, dir string, skip map[string]bool) ([]artifact.Output, error) {
	l := log.From(ctx, log.Build)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if skip[e.Name()] {
			continue
		}
		if !e.Type().IsRegular() {
			l.Warn("ignoring non-regular file %s left in /builder/.build", e.Name())
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	var outs []artifact.Output
	for _, n := range names {
		h, err := storeHostFile(store, filepath.Join(dir, n))
		if err != nil {
			return nil, fmt.Errorf("harvest %s: %w", n, err)
		}
		outs = append(outs, artifact.Output{Name: n, Hash: h})
	}
	return outs, nil
}

func storeHostFile(store *objstore.Store, path string) (objstore.Hash, error) {
	f, err := os.Open(path)
	if err != nil {
		return objstore.Hash{}, err
	}
	defer f.Close()
	return store.Blobs.Store(f)
}

// execToStore runs argv in env and streams its stdout into the store.
func execToStore(ctx context.Context, env container.ExecEnv, store *objstore.Store, envv []string, cwd string, argv ...string) (objstore.Hash, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return objstore.Hash{}, err
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		pr.Close()
		pw.Close()
		return objstore.Hash{}, err
	}
	defer devNull.Close()
	_, stderr, closeFn := log.NewExecWriters(ctx, log.Exec)
	pid, err := env.Exec(&container.ExecRequest{Argv: argv, Env: envv, Cwd: cwd, FDs: []*os.File{devNull, pw, stderr}})
	pw.Close()
	stderr.Close()
	if err != nil {
		closeFn()
		pr.Close()
		return objstore.Hash{}, fmt.Errorf("exec %s: %w", argv[0], err)
	}
	h, serr := store.Blobs.Store(pr)
	pr.Close()
	code, err := env.Wait(pid)
	closeFn()
	if serr != nil {
		return objstore.Hash{}, serr
	}
	if err != nil {
		return objstore.Hash{}, err
	}
	if code != 0 {
		return objstore.Hash{}, fmt.Errorf("%s exited with code %d", argv[0], code)
	}
	return h, nil
}

// lowerSize turns a builder TEMPFS_SIZE (e.g. 4G) into a tmpfs size option.
func lowerSize(s string) string { return strings.ToLower(s) }
