package build

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// InputBlobs returns the deduplicated, sorted set of object-store blobs a
// single-node, no-recurse build of the node with the given Key reads from the
// store. It is the machine-readable answer to "which blobs must a worker have
// (locally or by fetching them) to build this node", used by distributed CI to
// estimate cache locality. It never builds anything and never reads leaf blob
// contents: only map entries and manifest blobs are resolved, so with a
// pull-through store the call materializes at most the dependency manifests.
//
// The set is composed of:
//
//   - the output manifest of every node in the target's transitive dependency
//     closure: a no-recurse build resolves each of them from the cache;
//   - every dependency output the target names in Inputs(), resolved to its
//     blob through the producing node's manifest;
//   - for a source build or binary package, the source-build manifest, control
//     blob and .deb of every binary in its local runtime closure (the walk the
//     build chroot's local index and the install check perform);
//   - the pinned external inputs the node's kind reads: sources.yml archives
//     and arch-matching build-deps.yml files for source/tooling builds, the
//     rootfs-deps.yml lock for a rootfs, the type's tooling-deps.yml lock
//     for an image, and the legacy-builder tooling/configure resp.
//     tooling/image lock for a legacy-builder rootfs resp. disk.
//
// Stored build logs of cached dependencies are not build inputs and are not
// part of the set. Every dependency must already be built: an unresolvable
// dependency manifest is an error, never a silently partial set.
func (gr *GraphResult) InputBlobs(store *objstore.Store, key string) ([]objstore.Hash, error) {
	target := gr.Graph.Find(key)
	if target == nil {
		return nil, fmt.Errorf("no artifact with Key %q in graph", key)
	}

	set := make(map[objstore.Hash]struct{})
	add := func(h objstore.Hash) {
		if !h.IsZero() {
			set[h] = struct{}{}
		}
	}

	// resolved caches each dependency's manifest hash and outputs by Key.
	type resolvedNode struct {
		manifest objstore.Hash
		outputs  []artifact.Output
	}
	resolved := make(map[string]resolvedNode)
	resolve := func(a artifact.Artifact) (resolvedNode, error) {
		if r, ok := resolved[a.Key()]; ok {
			return r, nil
		}
		manifest, _, err := artifact.ResolveOutputRefs(a, store)
		if err != nil {
			return resolvedNode{}, err
		}
		outputs, err := artifact.ResolveOutputs(a, store)
		if err != nil {
			return resolvedNode{}, err
		}
		r := resolvedNode{manifest: manifest, outputs: outputs}
		resolved[a.Key()] = r
		return r, nil
	}
	outputNamed := func(a artifact.Artifact, name string) (objstore.Hash, bool, error) {
		r, err := resolve(a)
		if err != nil {
			return objstore.Hash{}, false, err
		}
		for _, o := range r.outputs {
			if o.Name == name {
				return o.Hash, true, nil
			}
		}
		return objstore.Hash{}, false, nil
	}

	// 1. Manifests of the whole dependency closure.
	visited := map[string]bool{key: true}
	var walk func(a artifact.Artifact) error
	walk = func(a artifact.Artifact) error {
		for _, dep := range a.Depends() {
			if visited[dep.Key()] {
				continue
			}
			visited[dep.Key()] = true
			r, err := resolve(dep)
			if err != nil {
				return fmt.Errorf("dependency %s: %w", dep.Key(), err)
			}
			add(r.manifest)
			if err := walk(dep); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(target); err != nil {
		return nil, err
	}

	// 2. Named dependency outputs.
	for _, in := range target.Inputs() {
		h, ok, err := outputNamed(in.Source, in.Name)
		if err != nil {
			return nil, fmt.Errorf("input %s of %s: %w", in.Name, in.Source.Key(), err)
		}
		if !ok {
			return nil, fmt.Errorf("input %q not found in outputs of %s", in.Name, in.Source.Key())
		}
		add(h)
	}

	// 3. Local runtime closure of binary packages.
	var roots []*debianBinaryPkg
	switch t := target.(type) {
	case *DebianPkgBuild:
		t.resolveDeps()
		for _, dep := range t.DepArtifacts {
			if bp, ok := dep.(*debianBinaryPkg); ok {
				roots = append(roots, bp)
			}
		}
	case *debianBinaryPkg:
		roots = []*debianBinaryPkg{t}
	}
	for _, bp := range walkBinaries(roots) {
		r, err := resolve(bp.sourceBuild)
		if err != nil {
			// The binary's own source build is the target itself (a binary
			// package's closure includes itself and its siblings); its
			// outputs are what the build produces, not an input.
			if bp.sourceBuild.Key() == key {
				continue
			}
			return nil, fmt.Errorf("local closure %s: %w", bp.Key(), err)
		}
		add(r.manifest)
		for _, name := range []string{"control:" + bp.name, bp.name + ".deb"} {
			if h, ok, _ := outputNamed(bp.sourceBuild, name); ok {
				add(h)
			}
		}
	}

	// 4. Pinned external inputs.
	var pinErr error
	addPkgPins := func(pkgDir, arch string) {
		sources, err := buildcfg.LoadSourcesYML(pkgDir)
		if err != nil && !os.IsNotExist(err) {
			pinErr = fmt.Errorf("%s/sources.yml: %w", pkgDir, err)
			return
		}
		for _, s := range sources {
			add(s.Hash)
		}
		addLockPins(filepath.Join(pkgDir, "build-deps.yml"), arch, add, &pinErr)
	}
	switch t := target.(type) {
	case *DebianPkgBuild:
		addPkgPins(t.PkgDir, t.Arch)
	case *ToolingPkgBuild:
		addPkgPins(t.PkgDir, t.Arch)
	case *Rootfs:
		addLockPins(filepath.Join(t.baseDir, "rootfs-deps.yml"), t.Arch, add, &pinErr)
	case *Image:
		addLockPins(t.assemblyToolingPath(), t.Arch, add, &pinErr)
	case *LegacyRootfs:
		addLockPins(t.configureLock(), t.set.arch, add, &pinErr)
	case *LegacyDisk:
		addLockPins(t.imageLock(), t.set.arch, add, &pinErr)
	}
	if pinErr != nil {
		return nil, pinErr
	}

	out := make([]objstore.Hash, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// addLockPins adds every arch-matching file of a pinned-tooling lock. A missing
// lock contributes nothing; an unreadable one records an error.
func addLockPins(path, arch string, add func(objstore.Hash), errOut *error) {
	deps, err := buildcfg.LoadBuildDeps(path)
	if err != nil {
		if !os.IsNotExist(err) && *errOut == nil {
			*errOut = fmt.Errorf("%s: %w", path, err)
		}
		return
	}
	for _, f := range buildcfg.FilesForArch(deps, arch) {
		add(f.Hash)
	}
}
