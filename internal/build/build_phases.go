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
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
	"github.com/gardenlinux/glbx/internal/stream"
)

// buildLocalIndexForBuild creates a package index for the build chroot by
// walking DepArtifacts transitively through their extraDeps and includes. Each
// package reachable along a dep chain (runtime_depends + global depends + same-
// source includes) is loaded into the index from its source-build manifest.
// Source-build manifests are used directly so that sibling Includes — whose
// own validation may not yet have completed when this source build runs — are
// still resolvable.
func (s *DebianPkgBuild) buildLocalIndexForBuild(store *objstore.Store) *index.Index {
	var roots []*debianBinaryPkg
	for _, dep := range s.DepArtifacts {
		if bp, ok := dep.(*debianBinaryPkg); ok {
			roots = append(roots, bp)
		}
	}
	return makeLocalIndex(roots, store)
}

// setupBuildEnv creates the full container stack (BaseExecEnv → UserNS →
// MountNS → Container). Inside the MountNS it mounts a tmpfs, extracts the
// chroot packages via dpkg-deb, copies in the source tree and pinned orig
// archives, and stamps the local-version changelog. The Container is created
// with the tmpfs rootfs as its root.
func (s *DebianPkgBuild) setupBuildEnv(ctx context.Context, store *objstore.Store, pkgs []*index.Package, refs []buildcfg.SourceArchive) (*container.Container, func(), error) {
	l := log.From(ctx, log.Container)

	stubPath := s.StubPath
	if stubPath == "" {
		stubPath = container.StubPath()
	}

	l.Debug("creating namespace stack (stub=%s)", stubPath)
	stack, err := container.NewStack(container.StackConfig{
		Ctx:      ctx,
		StubPath: stubPath,
	})
	if err != nil {
		return nil, nil, err
	}
	mountNS := stack.MountNS

	workPath, err := mountNS.MkTempDir("/tmp", "glbx-build-")
	if err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("mktempdir: %w", err)
	}
	if err := mountNS.Mount("tmpfs", workPath, "tmpfs", 0, "size=8g"); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("mount tmpfs on %s: %w", workPath, err)
	}

	rootfsPath := workPath + "/rootfs"
	if err := mountNS.Mkdir(rootfsPath, 0755); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("mkdir %s: %w", rootfsPath, err)
	}

	srcRoot := rootfsPath + "/src"
	if err := mountNS.Mkdir(srcRoot, 0755); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("mkdir %s: %w", srcRoot, err)
	}
	// The source tree and the whole compile run on scratchRoot/glbx-src-<rand>,
	// a disk-backed directory bind-mounted over srcRoot. It lives under the cache
	// dir (objstore.DefaultRoot()/tmp by default) so large builds spill to disk
	// instead of filling RAM. The directory is created on the host via the base
	// context and removed, along with its contents, in cleanup.
	hostFs := container.NewBaseFsContext()
	scratchRoot := s.ScratchDir
	if scratchRoot == "" {
		scratchRoot = filepath.Join(objstore.DefaultRoot(), "tmp")
	}
	if err := hostFs.Mkdir(scratchRoot, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		stack.Close()
		return nil, nil, fmt.Errorf("mkdir scratch root %s: %w", scratchRoot, err)
	}
	hostScratch, err := hostFs.MkTempDir(scratchRoot, "glbx-src-")
	if err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("mktempdir scratch %s: %w", scratchRoot, err)
	}
	if err := mountNS.Mount(hostScratch, srcRoot, "", syscall.MS_BIND, ""); err != nil {
		hostFs.Rmdir(hostScratch)
		stack.Close()
		return nil, nil, fmt.Errorf("bind-mount scratch on %s: %w", srcRoot, err)
	}

	l.Debug("extracting %d build-dep packages", len(pkgs))
	for _, pkg := range pkgs {
		if pkg.SHA256 == "" {
			continue
		}
		hash, err := objstore.NewHash(pkg.SHA256)
		if err != nil {
			continue
		}
		blobPath, err := store.Blobs.Path(hash)
		if err != nil {
			continue
		}
		if err := container.Run(mountNS, &container.ExecRequest{
			Argv: []string{"dpkg-deb", "-x", blobPath, rootfsPath},
			Env:  []string{"DEBIAN_FRONTEND=noninteractive"},
			Cwd:  "/",
		}); err != nil {
			stack.Close()
			return nil, nil, fmt.Errorf("dpkg-deb -x %s: %w", pkg.Name, err)
		}
	}

	if err := setupDirsInMountNS(mountNS, rootfsPath); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("setup dirs: %w", err)
	}

	if err := setupLocalRepoInMountNS(mountNS, store, pkgs, rootfsPath); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("setup local repo: %w", err)
	}

	srcDir := filepath.Join(s.PkgDir, "src")
	srcDst := rootfsPath + "/src/" + s.Name
	l.Debug("copying source tree to %s", srcDst)
	if err := container.Run(mountNS, &container.ExecRequest{
		Argv: []string{"cp", "-a", srcDir, srcDst},
		Cwd:  "/",
	}); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("copy source: %w", err)
	}

	if err := s.stampLocalChangelog(mountNS, srcDst); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("stamp gl changelog: %w", err)
	}

	// cp -a carries the checkout's working-tree mtimes, which are not part of
	// the identity. Normalise the staged tree to the changelog date (the
	// SOURCE_DATE_EPOCH dpkg-buildpackage uses). Orig tarballs are extracted
	// afterwards and keep their own deterministic mtimes.
	epoch, err := s.changelogEpoch()
	if err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("changelog date: %w", err)
	}
	if err := container.Run(mountNS, &container.ExecRequest{
		Argv: []string{"find", srcDst, "-exec", "touch", "-h", "-d", fmt.Sprintf("@%d", epoch), "{}", "+"},
		Cwd:  "/",
	}); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("normalise source mtimes: %w", err)
	}

	var origBinds []string
	hostBlobPaths := make(map[string]string)
	for _, ref := range refs {
		if strings.HasSuffix(ref.File, ".asc") || strings.HasSuffix(ref.File, ".sig") {
			continue
		}
		blobPath, err := store.Blobs.Path(ref.Hash)
		if err != nil {
			l.Warn("orig tarball %s: %v", ref.File, err)
			continue
		}
		hostBlobPaths[ref.File] = blobPath
		tarDst := rootfsPath + "/src/" + ref.File
		if err := mountNS.CreateFile(tarDst, 0644); err != nil {
			l.Warn("create %s: %v", ref.File, err)
			continue
		}
		if err := mountNS.Mount(blobPath, tarDst, "", syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			l.Warn("bind-mount orig tarball %s: %v", ref.File, err)
			continue
		}
		origBinds = append(origBinds, tarDst)
	}

	for _, ref := range refs {
		if strings.HasSuffix(ref.File, ".asc") || strings.HasSuffix(ref.File, ".sig") {
			continue
		}
		tarPath := rootfsPath + "/src/" + ref.File
		// Classify by filename, matching dpkg-source: a component tarball is
		// named <pkg>_<ver>.orig-<component>.tar.<ext>; the main tarball is
		// <pkg>_<ver>.orig.tar.<ext>. Position in the refs list is meaningless.
		// Strip the single top-level wrapper directory only when the archive has
		// exactly one (flat tarballs, e.g. IANA tzdata, have none).
		topDir, err := origTarballTopDir(hostBlobPaths[ref.File], ref.File)
		if err != nil {
			stack.Close()
			return nil, nil, fmt.Errorf("inspect orig tarball %s: %w", ref.File, err)
		}
		strip := 1
		if topDir == "" {
			strip = 0
		}
		stripArg := fmt.Sprintf("--strip-components=%d", strip)
		if strings.Contains(ref.File, ".orig-") {
			parts := strings.SplitN(ref.File, ".orig-", 2)
			if len(parts) == 2 {
				component := strings.SplitN(parts[1], ".tar", 2)[0]
				componentDir := srcDst + "/" + component
				mountNS.Mkdir(componentDir, 0755)
				if err := container.Run(mountNS, &container.ExecRequest{
					Argv: []string{"tar", "-xf", tarPath, "--no-same-owner", stripArg, "-C", componentDir},
					Cwd:  "/",
				}); err != nil {
					stack.Close()
					return nil, nil, fmt.Errorf("extract component orig tarball %s: %w", ref.File, err)
				}
				continue
			}
		}
		// Exclude ONLY the source-root debian/ so the orig's packaging does not
		// clobber the imported (and possibly edited) src/debian/ (issue-02),
		// while preserving any nested */debian/ that is real upstream content
		// (issue-08, e.g. dracut's dracut.conf.d/debian/). tar's exclude `*`
		// spans slashes, so a `*/debian` wildcard over-matches at every depth;
		// an anchored literal of the exact top-level path matches only it.
		// The exclude path is pre-strip: <wrapper>/debian for a wrapped tarball,
		// or just debian for a flat one. Both the bare and ./-prefixed forms are
		// excluded since archives may list members either way.
		excludeDebian := "debian"
		if topDir != "" {
			excludeDebian = topDir + "/debian"
		}
		if err := container.Run(mountNS, &container.ExecRequest{
			Argv: []string{"tar", "-xf", tarPath, "--no-same-owner", "--anchored", "--no-wildcards",
				"--exclude=" + excludeDebian, "--exclude=./" + excludeDebian, stripArg, "-C", srcDst},
			Cwd: "/",
		}); err != nil {
			stack.Close()
			return nil, nil, fmt.Errorf("extract orig tarball %s: %w", ref.File, err)
		}
	}

	// Bind the signing sockets in the parent mount namespace (so the host-side
	// socket paths are still visible as mount sources) and at a path the
	// container does not later overmount.
	if err := s.bindSigningMounts(mountNS.RemoteExecEnv, rootfsPath); err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("bind signing mounts: %w", err)
	}

	l.Debug("creating container (rootfs on tmpfs)")
	cont, err := container.NewContainer(container.ContainerConfig{
		Ctx:      ctx,
		Parent:   mountNS,
		StubPath: stubPath,
		Rootfs:   rootfsPath,
	})
	if err != nil {
		stack.Close()
		return nil, nil, fmt.Errorf("create container: %w", err)
	}
	l.Debug("container ready")

	cleanup := func() {
		cont.Close()
		// The orig-tarball blobs are bind-mounted into the scratch tree; unmount
		// them so the scratch contents can be removed. The contents are owned by
		// mapped subuids and so must be removed by the namespace-root stub while
		// the mount namespace is still alive. Tearing down the stack then unmounts
		// the src bind, leaving the empty host-owned scratch directory to remove.
		for _, bind := range origBinds {
			if err := mountNS.Umount(bind, 0); err != nil {
				l.Warn("unmount orig bind %s: %v", bind, err)
			}
		}
		if err := removeDirContents(mountNS, srcRoot); err != nil {
			l.Warn("remove scratch contents %s: %v", srcRoot, err)
		}
		stack.Close()
		if err := hostFs.Rmdir(hostScratch); err != nil {
			l.Warn("rmdir scratch %s: %v", hostScratch, err)
		}
	}
	return cont, cleanup, nil
}

// origTarballTopDir returns the single common top-level directory shared by
// every member of the orig tarball at hostPath (the conventional <pkg>-<ver>/
// wrapper), or "" if the members do not share one — a "flat" tarball (e.g. IANA
// tzdata) whose files sit at the archive root. The result drives two decisions:
// whether to strip a leading path component on extraction (strip 1 iff a wrapper
// exists), and how to name the top-level debian/ to exclude (see issue-02/08:
// only the source-root debian/ must be excluded, never a nested */debian/).
//
// hostPath is the on-disk blob location (content-addressed, so it carries no
// extension); nameHint is the logical filename (e.g. foo_1.0.orig.tar.gz) used
// only to detect the compression format.
func origTarballTopDir(hostPath, nameHint string) (string, error) {
	if hostPath == "" {
		return "", fmt.Errorf("no host path for orig tarball")
	}
	f, err := os.Open(hostPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	dr, err := stream.AutoDecompress(f, nameHint)
	if err != nil {
		return "", err
	}
	defer dr.Close()
	entries, err := stream.TarList(dr)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", fmt.Errorf("empty tarball")
	}
	top := ""
	for _, e := range entries {
		e = strings.TrimPrefix(e, "./")
		if e == "" {
			continue
		}
		first := strings.SplitN(e, "/", 2)[0]
		if first == "" {
			continue
		}
		if top == "" {
			top = first
		} else if first != top {
			return "", nil
		}
	}
	return top, nil
}

// runBuildInContainer registers the unpacked build deps with dpkg, creates the
// build user, sets the synthetic version on debian/changelog, and runs
// dpkg-buildpackage as uid 1000 inside the container.
func (s *DebianPkgBuild) runBuildInContainer(ctx context.Context, cont *container.Container, packages []*index.Package) error {
	l := log.From(ctx, log.Chroot)
	rootEnv := []string{
		"HOME=/root",
		"LANG=C.UTF-8",
		"DEBIAN_FRONTEND=noninteractive",
	}

	var debPaths []string
	for _, pkg := range packages {
		if pkg.SHA256 == "" {
			continue
		}
		debName := fmt.Sprintf("%s_%s_%s.deb", pkg.Name, pkg.Version, pkg.Architecture)
		debPaths = append(debPaths, "/pkgs/"+debName)
	}
	sort.Strings(debPaths)

	l.Info("dpkg --unpack --force-depends (%d packages)", len(debPaths))
	unpackArgv := append([]string{"dpkg", "--unpack", "--force-depends"}, debPaths...)
	if err := execIn(ctx, cont, rootEnv, nil, "/", unpackArgv...); err != nil {
		return fmt.Errorf("dpkg --unpack: %w", err)
	}

	l.Info("dpkg --configure --pending")
	if err := execIn(ctx, cont, rootEnv, nil, "/", "dpkg", "--configure", "--pending"); err != nil {
		return fmt.Errorf("dpkg --configure --pending: %w", err)
	}

	execIn(ctx, cont, rootEnv, nil, "/", "rm", "-f", "/var/lib/dpkg/diversions")
	l.Debug("creating build user (uid=1000)")
	if err := execIn(ctx, cont, rootEnv, nil, "/", "sh", "-c",
		"echo 'dev:x:1000:' >> /etc/group && echo 'dev:x:1000:1000::/home/dev:/bin/bash' >> /etc/passwd && mkdir -p /home/dev && chown 1000:1000 /home/dev"); err != nil {
		return fmt.Errorf("create build user: %w", err)
	}

	execIn(ctx, cont, rootEnv, nil, "/", "chown", "-R", "1000:1000", "/src")

	srcPath := "/src/" + s.Name
	buildCfg, err := buildcfg.LoadBuildYML(s.PkgDir)
	if err != nil {
		return fmt.Errorf("load build.yml: %w", err)
	}

	buildEnv := []string{
		"HOME=/home/dev",
		"LANG=C.UTF-8",
		"DEBIAN_FRONTEND=noninteractive",
	}
	if len(buildCfg.BuildProfiles) > 0 {
		buildEnv = append(buildEnv, "DEB_BUILD_PROFILES="+strings.Join(buildCfg.BuildProfiles, " "))
	}
	if len(buildCfg.BuildOptions) > 0 {
		buildEnv = append(buildEnv, "DEB_BUILD_OPTIONS="+strings.Join(buildCfg.BuildOptions, " "))
	}
	buildEnv = append(buildEnv, buildCfg.ExtraBuildEnv...)
	buildEnv = append(buildEnv, signingEnv(s.signingMnts)...)

	buildCreds := &container.Credentials{UID: 1000, GID: 1000}

	// A package whose debian/control is a generated artifact (pkg_type:
	// debian-kernel) must regenerate it before dpkg-buildpackage runs: the
	// committed control carries a md5sum self-check keyed to the upstream
	// changelog version, and the synthetic local version stamped onto the
	// changelog makes that check fail, which debian/rules turns into a
	// deliberate build-abort. Running debian/rules debian/control-real first
	// regenerates control and the matching md5sum for the build-time version, so
	// the self-check passes when dpkg-buildpackage's clean step re-evaluates it.
	// The gen-control tooling is part of the package's own Build-Depends, so it
	// is already present in the chroot.
	if buildCfg.PkgType == "debian-kernel" {
		l.Info("regenerating debian/control (pkg_type: debian-kernel)")
		if err := execIn(ctx, cont, buildEnv, buildCreds, srcPath, "debian/rules", "debian/control-real"); err != nil {
			return fmt.Errorf("regenerate debian/control: %w", err)
		}
	}

	l.Info("dpkg-buildpackage --no-sign (cwd=%s, uid=1000)", srcPath)
	buildStdout, buildStderr, buildCloseFn := log.NewExecWriters(ctx, log.Chroot)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		buildCloseFn()
		return err
	}
	pid, err := cont.Exec(&container.ExecRequest{
		Argv: []string{"dpkg-buildpackage", "--no-sign"},
		// Disable ASLR for the build: some tooling (e.g. bpftool used by the
		// systemd pkg build) is non-reproducible under address randomization.
		DisableASLR: true,
		Env:         buildEnv,
		Cwd:         srcPath,
		Credentials: buildCreds,
		FDs:         []*os.File{devNull, buildStdout, buildStderr},
	})
	devNull.Close()
	buildStdout.Close()
	buildStderr.Close()
	if err != nil {
		buildCloseFn()
		return fmt.Errorf("exec dpkg-buildpackage: %w", err)
	}
	exitCode, err := cont.Wait(pid)
	buildCloseFn()
	if err != nil {
		return fmt.Errorf("wait dpkg-buildpackage: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("dpkg-buildpackage exited with code %d", exitCode)
	}

	s.reportSrcUsage(ctx, cont, srcPath)
	return nil
}

// reportSrcUsage logs the total on-disk size of the source tree the build ran
// on, and its inode count, summed recursively over srcPath. It shells out to
// `du` (two passes, since --inodes replaces byte counting). Failures are
// non-fatal.
func (s *DebianPkgBuild) reportSrcUsage(ctx context.Context, cont *container.Container, srcPath string) {
	l := log.From(ctx, log.Build)

	rawSize, err := execCapture(ctx, cont, nil, srcPath, "du", "-sb", ".")
	if err != nil {
		l.Warn("src usage: du -sb failed: %v", err)
		return
	}
	var usedBytes uint64
	if _, err := fmt.Sscan(strings.TrimSpace(rawSize), &usedBytes); err != nil {
		l.Warn("src usage: parse du size %q: %v", rawSize, err)
		return
	}

	rawInodes, err := execCapture(ctx, cont, nil, srcPath, "du", "-s", "--inodes", ".")
	if err != nil {
		l.Warn("src usage: du --inodes failed: %v", err)
		return
	}
	var inodes uint64
	if _, err := fmt.Sscan(strings.TrimSpace(rawInodes), &inodes); err != nil {
		l.Warn("src usage: parse du inodes %q: %v", rawInodes, err)
		return
	}

	l.Info("src usage: %.2f GiB used, %d inodes", float64(usedBytes)/(1<<30), inodes)
}

// collectOutputs lists the .deb files produced inside /src/, pipes each into
// the object store, and emits artifact.Output entries (one per .deb plus a
// "control:<name>" stanza blob).
func (s *DebianPkgBuild) collectOutputs(ctx context.Context, cont *container.Container, store *objstore.Store) ([]artifact.Output, error) {
	listing, err := execCapture(ctx, cont, nil, "/src", "find", ".", "-maxdepth", "1", "-name", "*.deb", "-printf", "%f\\n")
	if err != nil {
		return nil, fmt.Errorf("list .deb files: %w", err)
	}

	var debFiles []string
	for _, line := range strings.Split(strings.TrimSpace(listing), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && strings.HasSuffix(line, ".deb") {
			debFiles = append(debFiles, line)
		}
	}

	if len(debFiles) == 0 {
		return nil, fmt.Errorf("no .deb files found in /src/")
	}

	var outputs []artifact.Output
	for _, debFile := range debFiles {
		containerPath := "/src/" + debFile

		hash, err := pipeFromContainer(cont, store, containerPath)
		if err != nil {
			return nil, fmt.Errorf("store %s: %w", debFile, err)
		}

		pkgName := extractPkgNameFromDeb(debFile)

		outputs = append(outputs, artifact.Output{
			Name: pkgName + ".deb",
			Hash: hash,
		})

		controlText, err := execCapture(ctx, cont, []string{"DEBIAN_FRONTEND=noninteractive"}, "/", "dpkg-deb", "-f", containerPath)
		if err != nil {
			return nil, fmt.Errorf("dpkg-deb -f %s: %w", debFile, err)
		}

		controlHash, err := store.Blobs.Store(strings.NewReader(controlText))
		if err != nil {
			return nil, fmt.Errorf("store control for %s: %w", pkgName, err)
		}

		outputs = append(outputs, artifact.Output{
			Name: "control:" + pkgName,
			Hash: controlHash,
		})
	}

	return outputs, nil
}

func extractPkgNameFromDeb(debPath string) string {
	base := filepath.Base(debPath)
	parts := strings.SplitN(base, "_", 2)
	if len(parts) >= 1 {
		return parts[0]
	}
	return ""
}
