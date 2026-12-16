package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// PackageSet is the shared registry of all source builds and binary packages.
// Artifacts use it to resolve src:pkg references to concrete artifact instances.
type PackageSet struct {
	pkgsDir      string
	arch         string
	store        *objstore.Store
	stubPath     string
	scratchDir   string
	sourceBuilds map[string]*DebianPkgBuild
	localSet     map[string]bool
	providesMap  map[string][]string // binary pkg name → virtual packages it provides
}

// NewPackageSet scans the packages directory and creates the registry.
func NewPackageSet(pkgsDir, arch string, store *objstore.Store, stubPath, scratchDir string) (*PackageSet, error) {
	ps := &PackageSet{
		pkgsDir:      pkgsDir,
		arch:         arch,
		store:        store,
		stubPath:     stubPath,
		scratchDir:   scratchDir,
		sourceBuilds: make(map[string]*DebianPkgBuild),
		localSet:     make(map[string]bool),
		providesMap:  make(map[string][]string),
	}

	entries, err := os.ReadDir(pkgsDir)
	if err != nil {
		return nil, fmt.Errorf("read pkgs directory %s: %w", pkgsDir, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		dir := filepath.Join(pkgsDir, name)

		if _, err := os.Stat(filepath.Join(dir, "src", "debian", "control")); err != nil {
			continue
		}

		sb := NewDebianPkgBuild(DebianPkgBuildConfig{
			Name:       name,
			PkgDir:     dir,
			Arch:       arch,
			Store:      store,
			StubPath:   stubPath,
			ScratchDir: scratchDir,
		})
		sb.pkgSet = ps
		ps.sourceBuilds[name] = sb

		binNames := ParseBinaryPackageNames(dir)
		for _, binName := range binNames {
			ps.localSet[binName] = true
		}
		virtuals := ParseBinaryPackageProvides(dir)
		for _, virt := range virtuals {
			ps.localSet[virt] = true
		}
		// Map each binary package to its own virtual provides
		perBinProvides := ParseBinaryPackageProvidesMap(dir)
		for binName, virts := range perBinProvides {
			ps.providesMap[binName] = append(ps.providesMap[binName], virts...)
		}
	}

	return ps, nil
}

// Binary returns the debianBinaryPkg for the given src:pkg reference.
func (ps *PackageSet) Binary(src, pkg string) (*debianBinaryPkg, error) {
	sb, ok := ps.sourceBuilds[src]
	if !ok {
		return nil, fmt.Errorf("source package %q not found", src)
	}
	bp := sb.Binary(pkg)
	bp.pkgSet = ps
	return bp, nil
}

// LocalSet returns the set of all binary package names across all sources.
func (ps *PackageSet) LocalSet() map[string]bool {
	return ps.localSet
}

// ProvidesMap returns the mapping of binary package names to their virtual
// packages (from Provides: fields in debian/control).
func (ps *PackageSet) ProvidesMap() map[string][]string {
	return ps.providesMap
}

// BinaryByName looks up a binary package by its name across all source builds.
func (ps *PackageSet) BinaryByName(name string) (*debianBinaryPkg, error) {
	for srcName, sb := range ps.sourceBuilds {
		for _, binName := range ParseBinaryPackageNames(sb.PkgDir) {
			if binName == name {
				return ps.Binary(srcName, name)
			}
		}
	}
	return nil, fmt.Errorf("binary package %q not found in any source", name)
}

// GraphConfig holds parameters for constructing a complete artifact graph.
type GraphConfig struct {
	ConfDir  string
	Arch     string
	Store    *objstore.Store
	StubPath string
	// ScratchDir is the on-disk directory under which source builds allocate
	// their scratch space. Empty means objstore.DefaultRoot()/tmp.
	ScratchDir string
	// ExtraKeys are node keys named on the command line. Legacy-builder keys
	// among them (any cname the builder accepts) get nodes in addition to the
	// flavors.yml set; other keys are ignored here.
	ExtraKeys []string
}

// GraphResult holds the constructed artifact graph and its top-level nodes.
type GraphResult struct {
	Graph  *artifact.Graph
	Rootfs []*Rootfs
	Images []*Image
	// Legacy holds the legacy-builder nodes created for flavors.yml and
	// ExtraKeys (nil without legacy-builder/).
	Legacy *LegacySet
	// Canonical maps each ExtraKeys legacy key to its canonical key, when
	// the two differ.
	Canonical map[string]string
}

// BuildGraph constructs the full artifact graph. It creates a PackageSet and a
// ToolingSet, then one Rootfs artifact per rootfs-<label>.yml variant and one
// Image per images.yml entry, and lets Discover() walk the dependency chains to
// build the graph. Variants that share dependencies share the single node for
// each. When images.yml is present the roots are every image and every rootfs
// variant; absent, the roots are the rootfs variants exactly as before.
func BuildGraph(cfg GraphConfig) (*GraphResult, error) {
	pkgsDir := filepath.Join(cfg.ConfDir, "pkgs")
	ps, err := NewPackageSet(pkgsDir, cfg.Arch, cfg.Store, cfg.StubPath, cfg.ScratchDir)
	if err != nil {
		return nil, err
	}

	if len(ps.sourceBuilds) == 0 {
		return nil, fmt.Errorf("no packages found in %s", pkgsDir)
	}

	toolingDir := filepath.Join(cfg.ConfDir, "images.d", "tooling")
	ts, err := NewToolingSet(toolingDir, cfg.Arch, cfg.Store, cfg.StubPath, cfg.ScratchDir)
	if err != nil {
		return nil, err
	}

	labels := buildcfg.DiscoverRootfsLabels(cfg.ConfDir)
	if len(labels) == 0 {
		return nil, fmt.Errorf("no rootfs-<label>.yml variants found in %s", cfg.ConfDir)
	}

	var rootfsList []*Rootfs
	rootfsByLabel := make(map[string]*Rootfs, len(labels))
	roots := make([]artifact.Artifact, 0, len(labels))
	for _, label := range labels {
		rootfs, err := NewRootfs(RootfsConfig{
			Label:    label,
			Arch:     cfg.Arch,
			Store:    cfg.Store,
			PkgSet:   ps,
			BaseDir:  cfg.ConfDir,
			StubPath: cfg.StubPath,
		})
		if errors.Is(err, buildcfg.ErrRootfsNotForArch) {
			// Every entry is qualified for other architectures: the variant does
			// not exist on this one. An image naming it fails below with the
			// usual "no rootfs variant" error.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("create rootfs artifact: %w", err)
		}
		rootfsList = append(rootfsList, rootfs)
		rootfsByLabel[label] = rootfs
		roots = append(roots, rootfs)
	}

	images, err := buildImages(cfg, ts, rootfsByLabel)
	if err != nil {
		return nil, err
	}
	for _, im := range images {
		roots = append(roots, im)
	}

	ls, err := NewLegacySet(cfg, ps, ts)
	if err != nil {
		return nil, err
	}
	canonical := make(map[string]string)
	if ls != nil {
		keys, err := ls.FlavorKeys()
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			node, _, err := ls.Node(key)
			if err != nil {
				return nil, fmt.Errorf("legacy-builder/flavors.yml: %w", err)
			}
			roots = append(roots, node)
		}
	}
	for _, key := range cfg.ExtraKeys {
		if !IsLegacyKey(key) {
			continue
		}
		if ls == nil {
			return nil, fmt.Errorf("%s: no %s/ directory in %s", key, buildcfg.LegacyDir, cfg.ConfDir)
		}
		node, canon, err := ls.Node(key)
		if err != nil {
			return nil, err
		}
		if node == nil {
			continue // another architecture
		}
		if canon != key {
			canonical[key] = canon
		}
		roots = append(roots, node)
	}

	graph, err := artifact.Discover(roots)
	if err != nil {
		return nil, fmt.Errorf("discover graph: %w", err)
	}

	return &GraphResult{
		Graph:     graph,
		Rootfs:    rootfsList,
		Images:    images,
		Legacy:    ls,
		Canonical: canonical,
	}, nil
}

// buildImages constructs one Image per images.yml entry, resolving its rootfs
// variant by label and its local_tooling references through the ToolingSet, then
// attaching each image's inputs. A two-pass construction lets an image input
// reference an image defined anywhere in images.yml. A missing images.yml yields
// no images (and no error) — the config repo has no image layer.
func buildImages(cfg GraphConfig, ts *ToolingSet, rootfsByLabel map[string]*Rootfs) ([]*Image, error) {
	specs, err := buildcfg.LoadImages(cfg.ConfDir)
	if err != nil {
		return nil, fmt.Errorf("load images.yml: %w", err)
	}
	var images []*Image
	byName := make(map[string]*Image, len(specs))
	for _, spec := range specs {
		rootfs, ok := rootfsByLabel[spec.Rootfs]
		if !ok {
			return nil, fmt.Errorf("images.yml: image %q names rootfs %q with no rootfs-%s.yml variant", spec.Name, spec.Rootfs, spec.Rootfs)
		}
		typeDir := filepath.Join(cfg.ConfDir, "images.d", spec.Type)
		conf, err := buildcfg.LoadImageTypeConf(typeDir)
		if err == nil {
			conf, err = conf.ForArch(cfg.Arch)
		}
		if err != nil {
			return nil, fmt.Errorf("images.yml: image %q type %q: %w", spec.Name, spec.Type, err)
		}
		var local []localToolingRef
		for _, ref := range conf.LocalTooling {
			src, bin, _ := strings.Cut(ref, ":")
			build, output, err := ts.ToolingBinary(src, bin)
			if err != nil {
				return nil, fmt.Errorf("images.yml: image %q type %q local_tooling %q: %w", spec.Name, spec.Type, ref, err)
			}
			local = append(local, localToolingRef{build: build, output: output})
		}
		im := newImage(ImageConfig{
			Name:     spec.Name,
			Arch:     cfg.Arch,
			TypeDir:  typeDir,
			Rootfs:   rootfs,
			Conf:     conf,
			Local:    local,
			BaseDir:  cfg.ConfDir,
			Store:    cfg.Store,
			StubPath: cfg.StubPath,
		})
		images = append(images, im)
		byName[spec.Name] = im
	}

	for i, spec := range specs {
		var inputs []imageInput
		for _, in := range spec.Inputs {
			switch {
			case in.Value != nil:
				inputs = append(inputs, imageInput{label: in.Label, value: in.Value})
			case in.Image != "":
				dep, ok := byName[in.Image]
				if !ok {
					return nil, fmt.Errorf("images.yml: image %q input %q references unknown image %q", spec.Name, in.Label, in.Image)
				}
				inputs = append(inputs, imageInput{label: in.Label, imageDep: dep})
			}
		}
		images[i].setInputs(inputs)
	}
	return images, nil
}

// BuiltOutputs walks the graph and, for each node that has already been built,
// collects the blobs its result occupies and the identity→manifest alias that
// records it. A node not yet built contributes nothing. This is the single
// enumeration both garbage collection (which keeps the blobs) and publishing
// (which mirrors the blobs and sets the aliases on a remote) consume.
func (gr *GraphResult) BuiltOutputs(store *objstore.Store) (blobs []objstore.Hash, aliases []objstore.MapAlias, manifests []objstore.Hash) {
	for _, key := range gr.Graph.Keys() {
		a := gr.Graph.Find(key)
		manifest, leaves, err := a.OutputRefs(store)
		if err != nil {
			continue // not built — contributes nothing
		}
		identity, err := a.Identity()
		if err != nil {
			continue
		}
		blobs = append(blobs, manifest)
		blobs = append(blobs, leaves...)
		aliases = append(aliases, objstore.MapAlias{Key: identity, Value: manifest})
		manifests = append(manifests, manifest)
		// A built node may also have a recorded log; mirror it so a cold
		// checkout can view logs. Gating on the node being built ensures a log
		// is never published without its outputs.
		if logAlias, ok := artifact.LogAlias(store, a); ok {
			blobs = append(blobs, logAlias.Value)
			aliases = append(aliases, logAlias)
		}
	}
	return blobs, aliases, manifests
}

// BuiltOutputsFor collects the blobs and identity→manifest alias of a single
// built node, selected by Key(). It is the per-node form of BuiltOutputs,
// publishing exactly one node's result without the whole-graph enumeration.
func (gr *GraphResult) BuiltOutputsFor(store *objstore.Store, key string) (blobs []objstore.Hash, aliases []objstore.MapAlias, manifest objstore.Hash, err error) {
	a := gr.Graph.Find(key)
	if a == nil {
		return nil, nil, objstore.Hash{}, fmt.Errorf("no artifact with Key %q in graph", key)
	}
	manifest, leaves, err := a.OutputRefs(store)
	if err != nil {
		return nil, nil, objstore.Hash{}, fmt.Errorf("%s not built: %w", key, err)
	}
	identity, err := a.Identity()
	if err != nil {
		return nil, nil, objstore.Hash{}, fmt.Errorf("compute identity for %s: %w", key, err)
	}
	blobs = append(blobs, manifest)
	blobs = append(blobs, leaves...)
	aliases = append(aliases, objstore.MapAlias{Key: identity, Value: manifest})
	if logAlias, ok := artifact.LogAlias(store, a); ok {
		blobs = append(blobs, logAlias.Value)
		aliases = append(aliases, logAlias)
	}
	return blobs, aliases, manifest, nil
}

func parseSrcPkg(spec string) (src, pkg string, err error) {
	parts := strings.SplitN(spec, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("%q must be in src:pkg format", spec)
	}
	return parts[0], parts[1], nil
}
