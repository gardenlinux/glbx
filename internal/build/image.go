package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/debian/index"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// imageSeed is the per-type identity seed for disk images, folded in after the
// global seed so regenerating it invalidates exactly the image identities.
// Regenerate when a change makes image derivation incompatible with prior cache
// entries:
//
//	openssl rand -hex 16
const imageSeed = "e7c4a9d2f0b8153647ae9c2d1f6b3e85"

// imageOutputName is the fixed output name of an image's disk-image blob. The
// image type and format are already encoded in the node key; the script owns
// the on-disk format, and glbx stores whatever bytes it writes under this name.
const imageOutputName = "image"

// localToolingRef is one resolved local_tooling entry: the tooling build that
// produces it and the output name of the named binary's .deb.
type localToolingRef struct {
	build  *ToolingPkgBuild
	output string
}

// imageInput is one resolved images.yml input, staged into the assembly
// container at inputs/<label>. Exactly one of value or imageDep is non-nil: a
// value is written there as a regular file; an image's output blob is
// bind-mounted there read-only, and that image is a build dependency.
type imageInput struct {
	label    string
	value    *string
	imageDep *Image
}

// Image is the disk-image artifact and the new top of the graph. It runs an
// image type's assembly script inside a container populated from the type's
// tooling lock (plus any local-tooling overlays), handing the script the rootfs
// tarball as input and harvesting the disk image it writes as output.
type Image struct {
	Name     string // artifact label from images.yml
	Arch     string
	TypeDir  string // images.d/<type>/
	rootfs   *Rootfs
	conf     buildcfg.ImageTypeConf
	local    []localToolingRef
	inputs   []imageInput
	baseDir  string
	store    *objstore.Store
	stubPath string
	identity objstore.Hash
}

// ImageConfig holds the parameters for constructing an Image artifact.
type ImageConfig struct {
	Name     string
	Arch     string
	TypeDir  string
	Rootfs   *Rootfs
	Conf     buildcfg.ImageTypeConf
	Local    []localToolingRef
	BaseDir  string // config-repo root (where tooling-deps.yml etc. are resolved)
	Store    *objstore.Store
	StubPath string
}

func newImage(cfg ImageConfig) *Image {
	return &Image{
		Name:     cfg.Name,
		Arch:     cfg.Arch,
		TypeDir:  cfg.TypeDir,
		rootfs:   cfg.Rootfs,
		conf:     cfg.Conf,
		local:    cfg.Local,
		baseDir:  cfg.BaseDir,
		store:    cfg.Store,
		stubPath: cfg.StubPath,
	}
}

func (im *Image) Key() string {
	return fmt.Sprintf("image:%s:%s", im.Name, im.Arch)
}

// setInputs attaches the resolved images.yml inputs. It is called after every
// Image is constructed, so an image input can reference an image defined later
// in images.yml.
func (im *Image) setInputs(inputs []imageInput) { im.inputs = inputs }

func (im *Image) ShortName() string { return im.Name }

func (im *Image) GroupKey() string { return im.ShortName() }

// Depends are the one rootfs node, each local_tooling build, and each image
// named by an image input. These are the only cross-universe edges: image →
// rootfs, image → tooling build, and image → image.
func (im *Image) Depends() []artifact.Artifact {
	deps := []artifact.Artifact{im.rootfs}
	for _, l := range im.local {
		deps = append(deps, l.build)
	}
	for _, in := range im.inputs {
		if in.imageDep != nil {
			deps = append(deps, in.imageDep)
		}
	}
	return deps
}

func (im *Image) Includes() []artifact.Artifact { return nil }

func (im *Image) OutputRefs(store *objstore.Store) (objstore.Hash, []objstore.Hash, error) {
	return artifact.ResolveOutputRefs(im, store)
}

// Inputs references the rootfs tarball, each local_tooling build's named .deb,
// and the single output of each distinct image named by an image input, all
// resolved from their manifests before Build runs. Image inputs are resolved by
// source in Build (not through the Name-keyed input map) because every image
// shares the same output name, so distinct images would collide on it here.
func (im *Image) Inputs() []artifact.Input {
	inputs := []artifact.Input{{Source: im.rootfs, Name: "rootfs.tar.gz"}}
	for _, l := range im.local {
		inputs = append(inputs, artifact.Input{Source: l.build, Name: l.output})
	}
	seen := make(map[string]bool)
	for _, in := range im.inputs {
		if in.imageDep == nil {
			continue
		}
		key := in.imageDep.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		inputs = append(inputs, artifact.Input{Source: in.imageDep, Name: imageOutputName})
	}
	return inputs
}

// assemblyToolingPath is the type's generated assembly-tooling lock.
func (im *Image) assemblyToolingPath() string {
	return filepath.Join(im.TypeDir, "tooling-deps.yml")
}

// scriptPath is the type's assembly script.
func (im *Image) scriptPath() string {
	return filepath.Join(im.TypeDir, "build")
}

// confPath is the type's definition.
func (im *Image) confPath() string {
	return filepath.Join(im.TypeDir, "conf.yml")
}

// Identity folds the image seed, the name and arch, the rootfs identity, the
// assembly script bytes, the conf.yml bytes, every pinned assembly-tool file
// hash, and each local_tooling build's identity. Any change to the rootfs, the
// script, the tool set, or a local tool rebuilds the image.
func (im *Image) Identity() (objstore.Hash, error) {
	if !im.identity.IsZero() {
		return im.identity, nil
	}

	parts := []string{artifact.IDSeed(), imageSeed, im.Name, im.Arch}

	rootfsID, err := im.rootfs.Identity()
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("rootfs identity: %w", err)
	}
	parts = append(parts, rootfsID.String())

	scriptHash, err := hashFile(im.scriptPath())
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("hash assembly script: %w", err)
	}
	parts = append(parts, scriptHash)

	confHash, err := hashFile(im.confPath())
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("hash conf.yml: %w", err)
	}
	parts = append(parts, confHash)

	if tools, err := buildcfg.LoadBuildDeps(im.assemblyToolingPath()); err == nil {
		for _, t := range tools {
			for _, f := range t.Files {
				parts = append(parts, f.Hash.String())
			}
		}
	}

	for _, l := range im.local {
		id, err := l.build.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("local tooling identity: %w", err)
		}
		parts = append(parts, id.String())
	}

	// Each input folds its label and, for a value, the literal bytes; for an
	// image, the referenced image's identity. The image is already a Depends, but
	// a Depends edge does not by itself fold the dependency's identity into this
	// node — folding it here is what makes a changed referenced image rebuild
	// this one.
	for _, in := range im.inputs {
		parts = append(parts, "input", in.label)
		switch {
		case in.value != nil:
			parts = append(parts, "value", *in.value)
		case in.imageDep != nil:
			id, err := in.imageDep.Identity()
			if err != nil {
				return objstore.Hash{}, fmt.Errorf("input %q image identity: %w", in.label, err)
			}
			parts = append(parts, "image", id.String())
		}
	}

	hash := objstore.ConcatHash(parts...)
	im.identity = hash
	return hash, nil
}

// Build assembles the disk image. It constructs the assembly container from the
// tooling lock (plus local-tooling overlays), stages the rootfs tarball and an
// output path, runs the type's script by its shebang with CAP_SYS_ADMIN and no
// loop device, and harvests the written image from the staging mount namespace.
func (im *Image) Build(ctx artifact.BuildContext) ([]artifact.Output, error) {
	store := ctx.Store
	l := log.From(ctx.Ctx, log.Rootfs)
	l.Info("assembling image %s", im.Name)

	rootfsHash, ok := ctx.Inputs["rootfs.tar.gz"]
	if !ok {
		return nil, fmt.Errorf("image %s: rootfs tarball not in resolved inputs", im.Name)
	}

	toolingPkgs, err := im.loadAssemblyTooling()
	if err != nil {
		return nil, err
	}
	l.Info("%d pinned assembly tool packages, %d local-tooling overlays", len(toolingPkgs), len(im.local))

	stubPath := im.stubPath
	if stubPath == "" {
		stubPath = container.StubPath()
	}
	stack, err := container.NewStack(container.StackConfig{Ctx: ctx.Ctx, StubPath: stubPath})
	if err != nil {
		return nil, err
	}
	defer stack.Close()
	mountNS := stack.MountNS

	work, err := mountNS.MkTempDir("/tmp", "glbx-image-")
	if err != nil {
		return nil, fmt.Errorf("mktempdir: %w", err)
	}
	if err := mountNS.Mount("tmpfs", work, "tmpfs", 0, "size=8g"); err != nil {
		return nil, fmt.Errorf("mount tmpfs: %w", err)
	}

	rootfsDir := work + "/rootfs"
	var overlays []assemblyDeb
	for _, l := range im.local {
		hash, ok := ctx.Inputs[l.output]
		if !ok {
			return nil, fmt.Errorf("image %s: local tooling %q not in resolved inputs", im.Name, l.output)
		}
		overlays = append(overlays, assemblyDeb{name: l.output, hash: hash})
	}
	containerPkgs, err := populateAssemblyRoot(ctx.Ctx, mountNS, store, rootfsDir, toolingPkgs, overlays)
	if err != nil {
		return nil, fmt.Errorf("image %s: %w", im.Name, err)
	}

	// Stage the rootfs tarball read-only at a known path, and a writable staging
	// area for the output file, both inside what will become the container root.
	rootfsBlob, err := store.Blobs.Path(rootfsHash)
	if err != nil {
		return nil, fmt.Errorf("rootfs blob: %w", err)
	}
	stageDir := rootfsDir + "/glbx-image"
	if err := mountNS.Mkdir(stageDir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir stage dir: %w", err)
	}
	rootfsIn := stageDir + "/rootfs.tar.gz"
	if err := mountNS.CreateFile(rootfsIn, 0644); err != nil {
		return nil, fmt.Errorf("create rootfs input mount point: %w", err)
	}
	if err := mountNS.Mount(rootfsBlob, rootfsIn, "", mountBindRO, ""); err != nil {
		return nil, fmt.Errorf("bind rootfs tarball: %w", err)
	}

	// Stage the assembly script into the container root and make it executable.
	scriptBytes, err := os.ReadFile(im.scriptPath())
	if err != nil {
		return nil, fmt.Errorf("read assembly script: %w", err)
	}
	scriptIn := stageDir + "/build"
	f, err := mountNS.Open(scriptIn, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return nil, fmt.Errorf("open script for write: %w", err)
	}
	if _, err := f.Write(scriptBytes); err != nil {
		f.Close()
		return nil, fmt.Errorf("write script: %w", err)
	}
	f.Close()

	// Stage each input under stageDir/inputs: a value as a regular file, an image
	// input as a read-only bind mount of the referenced image's output blob.
	if err := im.stageInputs(mountNS, store, stageDir); err != nil {
		return nil, err
	}

	cont, err := startAssemblyContainer(ctx.Ctx, mountNS, stubPath, rootfsDir, len(containerPkgs))
	if err != nil {
		return nil, err
	}

	// In-container paths: the staging dir is at /glbx-image after pivot_root.
	const inScript = "/glbx-image/build"
	const inRootfs = "/glbx-image/rootfs.tar.gz"
	const inOutput = "/glbx-image/image.out"
	const inInputs = "/glbx-image/inputs"

	// The image's identity is exposed to the script so it can derive every
	// otherwise-random on-disk identifier (filesystem/partition/disk UUIDs, hash
	// seeds) deterministically from it — the image already folds the rootfs, the
	// script, and the tooling, so keying identifiers off the identity makes them
	// a pure function of the same inputs.
	identity, err := im.Identity()
	if err != nil {
		cont.Close()
		return nil, fmt.Errorf("image identity: %w", err)
	}

	l.Info("running assembly script")
	if err := execIn(ctx.Ctx, cont, []string{
		"HOME=/root",
		"LANG=C.UTF-8",
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"GLBX_IMAGE_ID=" + identity.String(),
		"GLBX_INPUTS_DIR=" + inInputs,
		// The target architecture, so an assembly script can select
		// arch-dependent on-disk metadata (e.g. the Discoverable Partitions
		// Spec root partition type GUID, which differs per arch). Purely
		// additive: a script that doesn't need it ignores it.
		"GLBX_ARCH=" + im.Arch,
	}, nil, "/", inScript, inRootfs, inOutput); err != nil {
		cont.Close()
		return nil, fmt.Errorf("assembly script: %w", err)
	}
	cont.Close()

	// Harvest the written image from the staging mount namespace (never cat out
	// of the container): the file is visible in the parent MountNS at the staging
	// path under the tmpfs.
	outHostPath := stageDir + "/image.out"
	imgHash, err := harvestFileFromMountNS(mountNS, outHostPath, store)
	if err != nil {
		return nil, fmt.Errorf("harvest image output: %w", err)
	}

	return []artifact.Output{{Name: imageOutputName, Hash: imgHash}}, nil
}

// loadAssemblyTooling reads the type's pinned assembly-tooling lock into a
// metadata-bearing index and returns its packages for the target arch.
func (im *Image) loadAssemblyTooling() ([]*index.Package, error) {
	tools, err := buildcfg.LoadBuildDeps(im.assemblyToolingPath())
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", im.assemblyToolingPath(), err)
	}
	idx, err := pinnedToolingIndex(im.store, tools, im.Arch)
	if err != nil {
		return nil, err
	}
	return idx.All(), nil
}

// assemblyDeb is one locally built .deb overlaid on an assembly container's
// pinned tooling: a local_tooling build output or a local_pkgs binary.
type assemblyDeb struct {
	name string // input name, for errors
	hash objstore.Hash
}

// assemblyDebPkgs builds index packages for overlay .debs, reading each
// control stanza from its blob and recording the blob hash as SHA256 so the
// dpkg staging step can bind and configure them. A name appearing twice is
// kept once.
func assemblyDebPkgs(store *objstore.Store, debs []assemblyDeb) ([]*index.Package, error) {
	var pkgs []*index.Package
	seen := make(map[string]bool)
	for _, d := range debs {
		blobPath, err := store.Blobs.Path(d.hash)
		if err != nil {
			return nil, fmt.Errorf("local tooling blob %s: %w", d.name, err)
		}
		control, err := debControl(blobPath)
		if err != nil {
			return nil, fmt.Errorf("local tooling %s: read control: %w", d.name, err)
		}
		control["sha256"] = d.hash.String()
		pkg, err := index.ParsePackageFromStanza(control)
		if err != nil {
			return nil, fmt.Errorf("local tooling %s: %w", d.name, err)
		}
		if !seen[pkg.Name] {
			seen[pkg.Name] = true
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs, nil
}

// populateAssemblyRoot lays out an assembly container root at rootfsDir: the
// pinned tooling closure first, then each overlay .deb on top so a local tool
// overrides the mirror. Raw extraction only places files; the packages are
// staged under /pkgs (with the dpkg database dirs) for startAssemblyContainer
// to register and configure, so maintainer scripts run and alternatives (awk,
// etc.) resolve — the container is a real working system, not a bag of files.
// It returns the packages staged for dpkg.
func populateAssemblyRoot(ctx context.Context, mountNS *container.MountNS, store *objstore.Store, rootfsDir string, toolingPkgs []*index.Package, overlays []assemblyDeb) ([]*index.Package, error) {
	if err := mountNS.Mkdir(rootfsDir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir container root: %w", err)
	}
	if err := extractDebsRaw(ctx, mountNS, store, toolingPkgs, rootfsDir, log.Rootfs); err != nil {
		return nil, fmt.Errorf("extract assembly tooling: %w", err)
	}
	// The overlay .debs override same-named pinned tooling: drop the pinned
	// copy so the local one is the only candidate dpkg configures.
	localPkgs, err := assemblyDebPkgs(store, overlays)
	if err != nil {
		return nil, err
	}
	localNames := make(map[string]bool, len(localPkgs))
	for _, p := range localPkgs {
		localNames[p.Name] = true
	}
	var containerPkgs []*index.Package
	for _, p := range toolingPkgs {
		if !localNames[p.Name] {
			containerPkgs = append(containerPkgs, p)
		}
	}
	for _, d := range overlays {
		blobPath, err := store.Blobs.Path(d.hash)
		if err != nil {
			return nil, fmt.Errorf("local tooling blob %s: %w", d.name, err)
		}
		if err := container.Run(mountNS, &container.ExecRequest{
			Argv: []string{"dpkg-deb", "-x", blobPath, rootfsDir},
			Env:  []string{"DEBIAN_FRONTEND=noninteractive"},
			Cwd:  "/",
		}); err != nil {
			return nil, fmt.Errorf("extract local tooling %s: %w", d.name, err)
		}
	}
	containerPkgs = append(containerPkgs, localPkgs...)

	// The dpkg database directories the configure step writes into, plus /pkgs
	// holding every .deb for `dpkg --unpack`.
	if err := setupDirsInMountNS(mountNS, rootfsDir); err != nil {
		return nil, fmt.Errorf("setup dpkg dirs: %w", err)
	}
	if err := setupLocalRepoInMountNS(mountNS, store, containerPkgs, rootfsDir); err != nil {
		return nil, fmt.Errorf("stage assembly .debs: %w", err)
	}

	for _, d := range []string{"proc", "sys", "dev", "tmp", "run"} {
		mountNS.Mkdir(rootfsDir+"/"+d, 0755)
	}
	return containerPkgs, nil
}

// startAssemblyContainer pivots a container into a populated assembly root and
// registers and configures every staged .deb. Unpack-all-then-configure breaks
// the essential set's pre-dependency cycles, the same bootstrap the rootfs and
// source builds use. Anything bind-mounted into the root must be staged
// before this call.
func startAssemblyContainer(ctx context.Context, mountNS *container.MountNS, stubPath, rootfsDir string, n int) (*container.Container, error) {
	l := log.From(ctx, log.Rootfs)
	cont, err := container.NewContainer(container.ContainerConfig{
		Ctx:      ctx,
		Parent:   mountNS,
		StubPath: stubPath,
		Rootfs:   rootfsDir,
	})
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}
	rootEnv := []string{"HOME=/root", "LANG=C.UTF-8", "DEBIAN_FRONTEND=noninteractive"}
	l.Info("dpkg --unpack --force-depends (%d assembly packages)", n)
	if err := execIn(ctx, cont, rootEnv, nil, "/", "sh", "-c",
		"dpkg --unpack --force-depends /pkgs/*.deb"); err != nil {
		cont.Close()
		return nil, fmt.Errorf("dpkg --unpack: %w", err)
	}
	l.Info("dpkg --configure --pending")
	if err := execIn(ctx, cont, rootEnv, nil, "/", "dpkg", "--configure", "--pending"); err != nil {
		cont.Close()
		return nil, fmt.Errorf("dpkg --configure --pending: %w", err)
	}
	return cont, nil
}

// stageInputs populates stageDir/inputs from im.inputs, under the staging mount
// namespace. A value input is written as a regular file; an image input is a
// read-only bind mount of the referenced image's single output blob, resolved
// by source (not through the Name-keyed input map, which cannot distinguish
// distinct images that share the one output name).
func (im *Image) stageInputs(mountNS *container.MountNS, store *objstore.Store, stageDir string) error {
	if len(im.inputs) == 0 {
		return nil
	}
	inputsDir := stageDir + "/inputs"
	if err := mountNS.Mkdir(inputsDir, 0755); err != nil {
		return fmt.Errorf("mkdir inputs dir: %w", err)
	}
	for _, in := range im.inputs {
		dst := inputsDir + "/" + in.label
		switch {
		case in.value != nil:
			f, err := mountNS.Open(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
			if err != nil {
				return fmt.Errorf("open input %q for write: %w", in.label, err)
			}
			if _, err := f.Write([]byte(*in.value)); err != nil {
				f.Close()
				return fmt.Errorf("write input %q: %w", in.label, err)
			}
			f.Close()
		case in.imageDep != nil:
			hash, err := imageOutputBlob(in.imageDep, store)
			if err != nil {
				return fmt.Errorf("input %q: %w", in.label, err)
			}
			blobPath, err := store.Blobs.Path(hash)
			if err != nil {
				return fmt.Errorf("input %q image blob: %w", in.label, err)
			}
			if err := mountNS.CreateFile(dst, 0644); err != nil {
				return fmt.Errorf("create input %q mount point: %w", in.label, err)
			}
			if err := mountNS.Mount(blobPath, dst, "", mountBindRO, ""); err != nil {
				return fmt.Errorf("bind input %q: %w", in.label, err)
			}
		}
	}
	return nil
}

// imageOutputBlob resolves another image's single output blob hash from its
// committed manifest, selecting the entry named imageOutputName.
func imageOutputBlob(im *Image, store *objstore.Store) (objstore.Hash, error) {
	outputs, err := artifact.ResolveOutputs(im, store)
	if err != nil {
		return objstore.Hash{}, err
	}
	for _, o := range outputs {
		if o.Name == imageOutputName {
			return o.Hash, nil
		}
	}
	return objstore.Hash{}, fmt.Errorf("%s has no %q output", im.Key(), imageOutputName)
}

// hashFile returns the hex SHA-256 of a file's content.
func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return sha256HexBytes(data), nil
}
