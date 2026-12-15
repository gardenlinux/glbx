package build

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/container"
	"github.com/gardenlinux/glbx/internal/legacy/features"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// legacyDiskSeed is the per-type identity seed of legacy-builder-disk.
// Regenerate (openssl rand -hex 16) when a change makes its derivation
// incompatible with prior cache entries.
const legacyDiskSeed = "64c6177ed9cf352af3223f9b0a4b6fea"

// LegacyDisk is legacy-builder-disk:<cname>:<arch>: the builder's image
// stage. In one assembly container (tooling/image lock + local tooling +
// local_pkgs) it runs the image plan's extension DAG over the rootfs tar —
// feature image/convert scripts and the built-in default .raw — and writes
// <base>.requirements.
type LegacyDisk struct {
	set      *LegacySet
	rootfs   *LegacyRootfs
	identity objstore.Hash
}

func (n *LegacyDisk) Key() string {
	return LegacyDiskKind + ":" + n.rootfs.res.CName + ":" + n.set.arch
}

func (n *LegacyDisk) ShortName() string { return "legacy-disk-" + n.rootfs.res.CName }

func (n *LegacyDisk) GroupKey() string { return n.ShortName() }

// Rootfs is the node's rootfs.
func (n *LegacyDisk) Rootfs() *LegacyRootfs { return n.rootfs }

// Depends are the rootfs, the image tooling builds and the local_pkgs binaries.
func (n *LegacyDisk) Depends() []artifact.Artifact {
	deps := []artifact.Artifact{n.rootfs}
	for _, l := range n.set.imageLocalTooling {
		deps = append(deps, l.build)
	}
	for _, bp := range n.set.imageLocalPkgs {
		deps = append(deps, bp)
	}
	return deps
}

func (n *LegacyDisk) Includes() []artifact.Artifact { return nil }

func (n *LegacyDisk) OutputRefs(store *objstore.Store) (objstore.Hash, []objstore.Hash, error) {
	return artifact.ResolveOutputRefs(n, store)
}

func (n *LegacyDisk) Inputs() []artifact.Input {
	inputs := []artifact.Input{{Source: n.rootfs, Name: n.rootfs.Base() + ".tar.gz"}}
	for _, l := range n.set.imageLocalTooling {
		inputs = append(inputs, artifact.Input{Source: l.build, Name: l.output})
	}
	for _, bp := range n.set.imageLocalPkgs {
		inputs = append(inputs, artifact.Input{Source: bp, Name: bp.name + ".deb"})
	}
	return inputs
}

func (n *LegacyDisk) imageLock() string {
	return filepath.Join(n.set.toolingDir("image"), "tooling-deps.yml")
}

// Identity folds, in this order: the seeds, cname, arch, the rootfs identity,
// the resolved feature list, the image staged tree, the helpers tree,
// requirements.defs, the cert tree, the image-tooling lock's file hashes and
// the identities of the local tooling builds and local_pkgs binaries, and the
// cert hash of every signing key.
func (n *LegacyDisk) Identity() (objstore.Hash, error) {
	if !n.identity.IsZero() {
		return n.identity, nil
	}
	ls := n.set
	trees, err := ls.staticTrees()
	if err != nil {
		return objstore.Hash{}, err
	}
	rid, err := n.rootfs.Identity()
	if err != nil {
		return objstore.Hash{}, err
	}
	parts := []string{artifact.IDSeed(), legacyDiskSeed, n.rootfs.res.CName, ls.arch, rid.String()}
	parts = append(parts, ls.featureParts(n.rootfs.res)...)
	parts = append(parts, "staged", n.rootfs.plan.Image.Hash())
	parts = append(parts, "helpers", trees.helpers.Hash())
	parts = append(parts, "defs", trees.defs.Hash())
	parts = append(parts, "cert", trees.cert.Hash())
	lock, err := lockParts(n.imageLock(), ls.arch)
	if err != nil {
		return objstore.Hash{}, fmt.Errorf("legacy-builder/tooling/image: %w", err)
	}
	parts = append(parts, "image-tooling")
	parts = append(parts, lock...)
	for _, l := range ls.imageLocalTooling {
		id, err := l.build.Identity()
		if err != nil {
			return objstore.Hash{}, err
		}
		parts = append(parts, id.String())
	}
	for _, bp := range ls.imageLocalPkgs {
		id, err := bp.Identity()
		if err != nil {
			return objstore.Hash{}, err
		}
		parts = append(parts, id.String())
	}
	parts = append(parts, "signing")
	for _, k := range ls.conf.Signing {
		h, err := hashFile(filepath.Join(ls.dir, k.CertFile))
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("signing key %q cert: %w", k.KeyName, err)
		}
		parts = append(parts, h)
	}
	n.identity = objstore.ConcatHash(parts...)
	return n.identity, nil
}

// multiarch is the Debian multiarch tuple of an arch.
func multiarch(arch string) string {
	switch arch {
	case "amd64":
		return "x86_64-linux-gnu"
	case "arm64":
		return "aarch64-linux-gnu"
	}
	return arch + "-linux-gnu"
}

// requirementsScript is the builder's image.requirements.
const requirementsScript = `set -euo pipefail
features_dir="${FEATURES_DIR:-/builder/features}"
declare -A requirements
requirements["arch"]="$BUILDER_ARCH"
req_def=/builder/requirements.defs
[ -e "$req_def" ] && source "$req_def"
IFS=',' read -r -a features <<< "$BUILDER_FEATURES"
for feature in "${features[@]}"; do
	[ -z "$feature" ] && continue
	req_mod="$features_dir/$feature/requirements.mod"
	[ -e "$req_mod" ] && source "$req_mod"
done
for key in "${!requirements[@]}"; do
	printf '%s=%s\n' "$key" "${requirements[$key]}"
done | sort > "$2"
`

// diskJob is the per-build state of a disk build.
type diskJob struct {
	n       *LegacyDisk
	c       *container.Container
	env     []string
	base    string
	ts      int64
	id      string
	scratch string
}

// Build runs the image plan (see LegacyDisk).
func (n *LegacyDisk) Build(ctx artifact.BuildContext) ([]artifact.Output, error) {
	ls := n.set
	store := ctx.Store
	l := log.From(ctx.Ctx, log.Rootfs)
	base := n.rootfs.Base()
	plan := n.rootfs.plan

	ts, err := n.rootfs.timestamp()
	if err != nil {
		return nil, err
	}
	trees, err := ls.staticTrees()
	if err != nil {
		return nil, err
	}
	id, err := n.Identity()
	if err != nil {
		return nil, err
	}
	rootfsHash, ok := ctx.Inputs[base+".tar.gz"]
	if !ok {
		return nil, fmt.Errorf("rootfs tarball not in resolved inputs")
	}

	tools, err := buildcfg.LoadBuildDeps(n.imageLock())
	if err != nil {
		return nil, fmt.Errorf("load image tooling lock: %w", err)
	}
	idx, err := pinnedToolingIndex(store, tools, ls.arch)
	if err != nil {
		return nil, err
	}
	var overlays []assemblyDeb
	for _, lt := range ls.imageLocalTooling {
		h, ok := ctx.Inputs[lt.output]
		if !ok {
			return nil, fmt.Errorf("local tooling %q not in resolved inputs", lt.output)
		}
		overlays = append(overlays, assemblyDeb{name: lt.output, hash: h})
	}
	for _, bp := range ls.imageLocalPkgs {
		h, ok := ctx.Inputs[bp.name+".deb"]
		if !ok {
			return nil, fmt.Errorf("local package %q not in resolved inputs", bp.name)
		}
		overlays = append(overlays, assemblyDeb{name: bp.name + ".deb", hash: h})
	}

	scratch, err := ls.legacyScratch()
	if err != nil {
		return nil, fmt.Errorf("create .build scratch: %w", err)
	}

	// The builder's .tar contract: decompress the stored rootfs into .build.
	tarName := base + ".tar"
	if err := gunzipBlob(store, rootfsHash, filepath.Join(scratch, tarName)); err != nil {
		os.RemoveAll(scratch)
		return nil, fmt.Errorf("decompress rootfs: %w", err)
	}

	stubPath := ls.stubPath
	if stubPath == "" {
		stubPath = container.StubPath()
	}
	stack, err := container.NewStack(container.StackConfig{Ctx: ctx.Ctx, StubPath: stubPath})
	if err != nil {
		os.RemoveAll(scratch)
		return nil, err
	}
	defer stack.Close()
	mountNS := stack.MountNS
	defer removeScratch(mountNS, scratch)

	work, err := mountNS.MkTempDir("/tmp", "glbx-legacy-disk-")
	if err != nil {
		return nil, fmt.Errorf("mktempdir: %w", err)
	}
	if err := mountNS.Mount("tmpfs", work, "tmpfs", 0, "size=8g"); err != nil {
		return nil, fmt.Errorf("mount tmpfs: %w", err)
	}
	root := work + "/root"
	containerPkgs, err := populateAssemblyRoot(ctx.Ctx, mountNS, store, root, idx.All(), overlays)
	if err != nil {
		return nil, err
	}
	if _, err := stageBuilder(ctx.Ctx, mountNS, root, []builderPart{
		{tree: plan.Image, into: "features"},
		{tree: trees.cert, into: "cert"},
		{tree: trees.helpers, into: "image.d"},
		{tree: trees.defs},
	}, scratch, ts); err != nil {
		return nil, err
	}

	signing, err := startSigning(ctx.Ctx, ls.conf.Signing, ls.dir, ls.scratchDir)
	if err != nil {
		return nil, err
	}
	defer signing.Close()
	if err := signing.Bind(mountNS.RemoteExecEnv, root); err != nil {
		return nil, err
	}

	c, err := startAssemblyContainer(ctx.Ctx, mountNS, stubPath, root, len(containerPkgs))
	if err != nil {
		return nil, err
	}
	defer c.Close()

	env := legacyEnv(n.rootfs.res, ls.arch, ls.conf.TempfsSize, ts)
	if len(ls.conf.Signing) > 0 {
		env = append(env, signing.Env()...)
		env = append(env, "GLBX_PKCS11_MODULE=/usr/lib/"+multiarch(ls.arch)+"/glbx/pkcs11-forward.so")
	}
	job := &diskJob{n: n, c: c, env: env, base: base, ts: ts, id: id.String(), scratch: scratch}

	l.Info("requirements")
	if err := execIn(ctx.Ctx, c, env, nil, "/builder", "bash", "-c", requirementsScript, "image.requirements",
		".build/"+tarName, ".build/"+base+".requirements"); err != nil {
		return nil, fmt.Errorf("requirements: %w", err)
	}

	for _, step := range plan.ImagePlan.Steps {
		in := ".build/" + base + step.In
		out := ".build/" + base + step.Ext
		if err := execIn(ctx.Ctx, c, env, nil, "/builder", "find", ".build", "-maxdepth", "1", "-type", "f",
			"-exec", "touch", "-d", fmt.Sprintf("@%d", ts), "{}", "+"); err != nil {
			return nil, fmt.Errorf("touch .build: %w", err)
		}
		if step.Builtin() {
			l.Info("building %s (built-in image)", base+step.Ext)
			if err := job.defaultRaw(ctx.Ctx, in, out); err != nil {
				return nil, fmt.Errorf("image %s: %w", step.Ext, err)
			}
			continue
		}
		script := "./features/" + step.Feature + "/" + step.Script
		l.Info("building %s with %s", base+step.Ext, script)
		if err := execIn(ctx.Ctx, c, env, nil, "/builder", script, in, out); err != nil {
			return nil, fmt.Errorf("%s: %w", script, err)
		}
	}
	c.Close()

	outs, err := harvestScratch(ctx.Ctx, store, scratch, map[string]bool{tarName: true})
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool)
	for _, o := range outs {
		have[o.Name] = true
	}
	for _, ext := range plan.ImagePlan.Requested {
		if !have[base+ext] {
			return nil, fmt.Errorf("image plan produced no %s", base+ext)
		}
	}
	return outs, nil
}

// gunzipBlob decompresses a stored gzip blob to a host file (a pure byte
// stream transform).
func gunzipBlob(store *objstore.Store, h objstore.Hash, dst string) error {
	p, err := store.Blobs.Path(h)
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, zr); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// uuidHash is the helpers' uuid_hash: the SHA-256 of s as a UUID.
func uuidHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// capture runs argv in the job container and returns its stdout.
func (j *diskJob) capture(ctx context.Context, stdin string, argv ...string) (string, error) {
	return execFilter(ctx, j.c, j.env, "/builder", stdin, argv...)
}

func (j *diskJob) run(ctx context.Context, extraEnv []string, argv ...string) error {
	return execIn(ctx, j.c, append(append([]string(nil), j.env...), extraEnv...), nil, "/builder", argv...)
}

// defaultRaw is the builder's default image (image + makepart + makedisk):
// Go plans the partitions, the container formats them and the makedisk
// helper assembles the GPT disk. Every identifier derives from the disk
// identity.
func (j *diskJob) defaultRaw(ctx context.Context, in, out string) error {
	l := log.From(ctx, log.Rootfs)
	ls := j.n.set
	plan := j.n.rootfs.plan
	var fstab string
	have := false
	for _, f := range plan.Resolution.Features {
		e := plan.Image.Entry(f + "/fstab")
		if e == nil {
			continue
		}
		data, err := os.ReadFile(e.Src)
		if err != nil {
			return err
		}
		if have {
			l.Warn("multiple fstabs, overwriting (consider using fstab.mod instead)")
		}
		l.Info("using base fstab: /builder/features/%s/fstab", f)
		fstab = features.StripFstab(string(data))
		have = true
	}
	for _, f := range plan.Resolution.Features {
		if plan.Image.Entry(f+"/fstab.mod") == nil {
			continue
		}
		l.Info("modifying fstab with /builder/features/%s/fstab.mod", f)
		outp, err := j.capture(ctx, fstab, "/builder/features/"+f+"/fstab.mod")
		if err != nil {
			return fmt.Errorf("fstab.mod of %s: %w", f, err)
		}
		fstab = features.StripFstab(outp)
	}
	l.Info("fstab:\n%s", fstab)

	const w = "/tmp/glbx-raw"
	rootfs, work := w+"/rootfs", w+"/work"
	if err := j.run(ctx, nil, "mkdir", "-p", rootfs, work); err != nil {
		return err
	}
	if err := j.run(ctx, nil, "tar", "--extract", "--xattrs", "--xattrs-include=*", "--directory", rootfs, "-f", in); err != nil {
		return err
	}
	if err := j.run(ctx, nil, "cp", "-a", rootfs+"/.", work); err != nil {
		return err
	}
	hasSyslinux := j.run(ctx, nil, "test", "-f", rootfs+"/usr/bin/syslinux") == nil

	parts, err := features.PlanPartitions(fstab, ls.arch, hasSyslinux)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return fmt.Errorf("empty fstab")
	}
	if features.HasRoot(parts) {
		if err := j.writeFile(ctx, work+"/etc/fstab", features.RenderFstab(parts)); err != nil {
			return err
		}
	}

	fake := []string{"E2FSPROGS_FAKE_TIME=" + strconv.FormatInt(j.ts, 10)}
	var rows, finalRows []string
	for i, p := range parts {
		data := work + p.Target
		size := p.Size
		if size == "" {
			du, err := j.du(ctx, "-sb", data)
			if err != nil {
				return err
			}
			size = fmt.Sprintf("%dMiB", features.ComputedSizeMiB(du))
		}
		file := fmt.Sprintf("%s/part%d", w, i)
		if err := j.run(ctx, nil, "truncate", "-s", size, file); err != nil {
			return err
		}
		seed := j.id + ":partition:" + p.Target + ":" + p.FS
		switch p.FS {
		case "ext4":
			uuid := p.UUID
			if uuid == "" {
				uuid = uuidHash(seed + ":uuid")
			}
			var journal []string
			if p.Resize && p.GrowFS() {
				if err := j.run(ctx, nil, "truncate", "-s", "+1G", file); err != nil {
					return err
				}
				journal = []string{"-J", "size=512"}
			}
			argv := []string{"mke2fs", "-q", "-F", "-t", "ext4", "-b", "4096"}
			argv = append(argv, journal...)
			argv = append(argv, "-E", "hash_seed="+uuidHash(seed+":hash_seed")+",hash_sign=unsigned", "-U", uuid)
			if p.Label != "" {
				argv = append(argv, "-L", p.Label)
			}
			argv = append(argv, "-I", "256", "-d", data, file)
			if err := j.run(ctx, fake, argv...); err != nil {
				return err
			}
			if err := j.run(ctx, fake, "tune2fs", "-Q", "usrquota,grpquota,prjquota", file); err != nil {
				return err
			}
			if p.Resize {
				if err := j.run(ctx, fake, "resize2fs", "-M", file); err != nil {
					return err
				}
				du, err := j.du(ctx, "-b", file)
				if err != nil {
					return err
				}
				if err := j.run(ctx, nil, "truncate", "-s", fmt.Sprintf("%dMiB", features.PaddedMiB(du)+16), file); err != nil {
					return err
				}
				if err := j.run(ctx, fake, "resize2fs", file); err != nil {
					return err
				}
			}
		case "vfat":
			serial := strings.ReplaceAll(p.UUID, "-", "")
			if serial == "" {
				sum := sha256.Sum256([]byte(seed + ":uuid"))
				serial = hex.EncodeToString(sum[:])[:8]
			}
			argv := []string{"mkfat32", "-i", serial}
			if p.Label != "" {
				argv = append(argv, "-n", p.Label)
			}
			argv = append(argv, "-d", data, file)
			if err := j.run(ctx, []string{"MKFAT32_FAKE_TIME=" + strconv.FormatInt(j.ts, 10)}, argv...); err != nil {
				return err
			}
		case "swap":
			uuid := p.UUID
			if uuid == "" {
				uuid = uuidHash(seed + ":uuid")
			}
			argv := []string{"mkswap", "-U", uuid}
			if p.Label != "" {
				argv = append(argv, "-L", p.Label)
			}
			if err := j.run(ctx, nil, append(argv, file)...); err != nil {
				return err
			}
		default:
			return fmt.Errorf("filesystem type %s not yet supported", p.FS)
		}
		if p.MountPoint() {
			if err := j.run(ctx, nil, "find", data, "-depth", "-mindepth", "1", "-delete"); err != nil {
				return err
			}
		}
		syslinux := "0"
		if p.Syslinux {
			syslinux = "1"
			ma := multiarch(ls.arch)
			ld := map[string]string{"amd64": "ld-linux-x86-64.so.2", "arm64": "ld-linux-aarch64.so.1"}[ls.arch]
			if err := j.run(ctx, nil, "datefudge", "-s", fmt.Sprintf("@%d", j.ts),
				rootfs+"/usr/lib/"+ma+"/"+ld, "--library-path", rootfs+"/usr/lib/"+ma,
				rootfs+"/usr/bin/syslinux", "-d", "syslinux", "-i", file); err != nil {
				return err
			}
		}
		du, err := j.du(ctx, "-b", file)
		if err != nil {
			return err
		}
		row := strings.Join([]string{uuidHash(j.id + ":part_uuid:" + p.Source), p.Type,
			strconv.FormatInt(features.PaddedMiB(du), 10), syslinux, file, p.Label}, "\t")
		if p.Final {
			finalRows = append(finalRows, row)
		} else {
			rows = append(rows, row)
		}
	}
	disk := w + "/disk.raw"
	table := strings.Join(append(rows, finalRows...), "\n") + "\n"
	if _, err := execFilter(ctx, j.c, append(append([]string(nil), j.env...), "DISK_UUID="+uuidHash(j.id+":disk_uuid")),
		"/builder", table, "/builder/image.d/makedisk", rootfs, disk); err != nil {
		return fmt.Errorf("makedisk: %w", err)
	}
	if err := j.run(ctx, nil, "cp", "--sparse=always", disk, out); err != nil {
		return err
	}
	return j.run(ctx, nil, "rm", "-rf", w)
}

func (j *diskJob) du(ctx context.Context, flag, path string) (int64, error) {
	o, err := j.capture(ctx, "", "du", flag, path)
	if err != nil {
		return 0, err
	}
	f := strings.Fields(o)
	if len(f) == 0 {
		return 0, fmt.Errorf("du %s: no output", path)
	}
	return strconv.ParseInt(f[0], 10, 64)
}

func (j *diskJob) writeFile(ctx context.Context, path, data string) error {
	_, err := j.capture(ctx, data, "sh", "-c", `cat > "$1"`, "write", path)
	return err
}

// execFilter runs argv in env with stdin fed from input and returns stdout.
func execFilter(ctx context.Context, env container.ExecEnv, envv []string, cwd, input string, argv ...string) (string, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return "", err
	}
	_, stderr, closeFn := log.NewExecWriters(ctx, log.Exec)
	defer closeFn()
	pid, err := env.Exec(&container.ExecRequest{Argv: argv, Env: envv, Cwd: cwd, FDs: []*os.File{inR, outW, stderr}})
	inR.Close()
	outW.Close()
	stderr.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return "", fmt.Errorf("exec %s: %w", argv[0], err)
	}
	go func() {
		io.WriteString(inW, input)
		inW.Close()
	}()
	output, _ := io.ReadAll(outR)
	outR.Close()
	code, err := env.Wait(pid)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("%s exited with code %d", argv[0], code)
	}
	return string(output), nil
}

// sortedOutputs orders outputs by name.
func sortedOutputs(outs []artifact.Output) []artifact.Output {
	sort.Slice(outs, func(i, j int) bool { return outs[i].Name < outs[j].Name })
	return outs
}
