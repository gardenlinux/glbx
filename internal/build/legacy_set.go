package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/debian/depends"
	"github.com/gardenlinux/glbx/internal/legacy/features"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// Key prefixes of the two legacy-builder kinds.
const (
	LegacyRootfsKind = "legacy-builder-rootfs"
	LegacyDiskKind   = "legacy-builder-disk"
)

// LegacyFrankensteinEnv is the opt-in for cnames whose platform count is not
// one, the counterpart of the builder's --allow-frankenstein.
const LegacyFrankensteinEnv = "GLBX_LEGACY_ALLOW_FRANKENSTEIN"

// IsLegacyKey reports whether key names one of the legacy-builder kinds.
func IsLegacyKey(key string) bool {
	return strings.HasPrefix(key, LegacyRootfsKind+":") || strings.HasPrefix(key, LegacyDiskKind+":")
}

// LegacySet is the legacy-builder compat mode of one graph (one arch): the
// loaded Garden Linux feature tree, the glbx-side configuration, the Garden
// Linux package name → local binary resolver, and the memoized nodes. Nodes
// exist only for the keys asked for (flavors.yml and CLI keys); any cname the
// builder would accept can be asked for.
type LegacySet struct {
	confDir    string
	dir        string // <confDir>/legacy-builder
	arch       string
	store      *objstore.Store
	stubPath   string
	scratchDir string
	ps         *PackageSet
	ts         *ToolingSet

	tree   *features.Tree
	conf   buildcfg.LegacyConfig
	skips  map[string]buildcfg.LegacySkip
	confT  buildcfg.LegacyToolingConf // tooling/configure, resolved for arch
	imageT buildcfg.LegacyToolingConf // tooling/image, resolved for arch

	// binSrc maps a binary name built for arch to its source(s), sorted.
	binSrc map[string][]string
	// providers maps a virtual name to the local binaries providing it.
	providers map[string][]string

	// Image-phase tools, resolved once.
	imageLocalTooling []localToolingRef
	imageLocalPkgs    []*debianBinaryPkg

	trees *legacyTrees

	rootfs map[string]*LegacyRootfs // by canonical cname
	disks  map[string]*LegacyDisk
}

// NewLegacySet loads legacy-builder/ under the conf dir. It returns nil (and
// no error) when the conf dir has no legacy-builder/ directory.
func NewLegacySet(cfg GraphConfig, ps *PackageSet, ts *ToolingSet) (*LegacySet, error) {
	dir := filepath.Join(cfg.ConfDir, buildcfg.LegacyDir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, nil
	}
	ls := &LegacySet{
		confDir:    cfg.ConfDir,
		dir:        dir,
		arch:       cfg.Arch,
		store:      cfg.Store,
		stubPath:   cfg.StubPath,
		scratchDir: cfg.ScratchDir,
		ps:         ps,
		ts:         ts,
		rootfs:     make(map[string]*LegacyRootfs),
		disks:      make(map[string]*LegacyDisk),
	}
	var err error
	if ls.tree, err = features.Load(filepath.Join(dir, "features")); err != nil {
		return nil, fmt.Errorf("legacy-builder: %w", err)
	}
	if ls.conf, err = buildcfg.LoadLegacyConfig(cfg.ConfDir); err != nil {
		return nil, fmt.Errorf("legacy-builder: %w", err)
	}
	if ls.skips, err = ls.conf.SkipsForArch(cfg.Arch); err != nil {
		return nil, fmt.Errorf("legacy-builder: config.yml: %w", err)
	}
	for _, p := range []struct {
		phase string
		dst   *buildcfg.LegacyToolingConf
	}{{"configure", &ls.confT}, {"image", &ls.imageT}} {
		c, err := buildcfg.LoadLegacyToolingConf(ls.toolingDir(p.phase))
		if err == nil {
			c, err = c.ForArch(cfg.Arch)
		}
		if err != nil {
			return nil, fmt.Errorf("legacy-builder: tooling/%s: %w", p.phase, err)
		}
		*p.dst = c
	}
	if len(ls.confT.LocalTooling) > 0 || len(ls.confT.LocalPkgs) > 0 {
		return nil, fmt.Errorf("legacy-builder: tooling/configure/conf.yml: only debian_tooling is supported (the configure tooling is the rootfs Layer 1)")
	}
	ls.indexBinaries()

	for _, ref := range ls.imageT.LocalTooling {
		src, bin, _ := strings.Cut(ref, ":")
		build, output, err := ts.ToolingBinary(src, bin)
		if err != nil {
			return nil, fmt.Errorf("legacy-builder: tooling/image local_tooling %q: %w", ref, err)
		}
		ls.imageLocalTooling = append(ls.imageLocalTooling, localToolingRef{build: build, output: output})
	}
	for _, ref := range ls.imageT.LocalPkgs {
		src, bin, _ := strings.Cut(ref, ":")
		bp, err := ps.Binary(src, bin)
		if err != nil {
			return nil, fmt.Errorf("legacy-builder: tooling/image local_pkgs %q: %w", ref, err)
		}
		ls.imageLocalPkgs = append(ls.imageLocalPkgs, bp)
	}
	return ls, nil
}

func (ls *LegacySet) toolingDir(phase string) string {
	return filepath.Join(ls.dir, "tooling", phase)
}

// Tree is the loaded feature tree.
func (ls *LegacySet) Tree() *features.Tree { return ls.tree }

// indexBinaries records every binary the local sources build for the arch
// (by debian/control Architecture), and who provides each virtual name.
func (ls *LegacySet) indexBinaries() {
	ls.binSrc = make(map[string][]string)
	ls.providers = make(map[string][]string)
	var srcs []string
	for name := range ls.ps.sourceBuilds {
		srcs = append(srcs, name)
	}
	sort.Strings(srcs)
	for _, src := range srcs {
		for _, st := range readControl(ls.ps.sourceBuilds[src].PkgDir) {
			name := strings.TrimSpace(st["package"])
			if name == "" || strings.TrimSpace(st["package-type"]) == "udeb" {
				continue
			}
			if !controlArchMatches(st["architecture"], ls.arch) {
				continue
			}
			ls.binSrc[name] = append(ls.binSrc[name], src)
			if v := st["provides"]; v != "" {
				for _, virt := range splitProvides(v) {
					ls.providers[virt] = append(ls.providers[virt], name)
				}
			}
		}
	}
}

// controlArchMatches reports whether a binary stanza's Architecture field
// builds on arch ("all" always does).
func controlArchMatches(field, arch string) bool {
	for _, a := range strings.Fields(field) {
		if a == "all" || depends.ArchMatches(a, arch) {
			return true
		}
	}
	return false
}

// SkippedPkg is a Garden Linux package deliberately not installed.
type SkippedPkg struct {
	Name, Reason string
}

// MappedPkg is one Garden Linux package name resolved to a local binary.
type MappedPkg struct {
	Name string // Garden Linux name
	Bin  *debianBinaryPkg
	How  string // "exact", "alias", "provides"
}

// mapName resolves one Garden Linux package name: a config.yml alias (an
// explicit override, so it may also redirect a name that exists locally, such
// as a kernel meta package), an exact local binary on this arch, a unique
// local Provides, or a skip entry. Anything else is an error.
func (ls *LegacySet) mapName(name string) (*MappedPkg, *SkippedPkg, error) {
	if target, ok := ls.conf.Packages.Alias[name]; ok {
		target = strings.TrimSpace(target)
		var src, bin string
		if s, b, ok := strings.Cut(target, ":"); ok {
			src, bin = s, b
		} else {
			srcs := ls.binSrc[target]
			if len(srcs) == 0 {
				return nil, nil, fmt.Errorf("config.yml alias %s: %s: no local binary of that name on %s", name, target, ls.arch)
			}
			src, bin = srcs[0], target
		}
		bp, err := ls.ps.Binary(src, bin)
		if err != nil {
			return nil, nil, fmt.Errorf("config.yml alias %s: %w", name, err)
		}
		return &MappedPkg{Name: name, Bin: bp, How: "alias"}, nil, nil
	}
	if srcs := ls.binSrc[name]; len(srcs) > 0 {
		bp, err := ls.ps.Binary(srcs[0], name)
		if err != nil {
			return nil, nil, err
		}
		return &MappedPkg{Name: name, Bin: bp, How: "exact"}, nil, nil
	}
	if provs := uniqueStrings(ls.providers[name]); len(provs) > 0 {
		if len(provs) > 1 {
			return nil, nil, fmt.Errorf("GL package %s is provided by several local binaries (%s); add a config.yml alias", name, strings.Join(provs, ", "))
		}
		bp, err := ls.ps.Binary(ls.binSrc[provs[0]][0], provs[0])
		if err != nil {
			return nil, nil, err
		}
		return &MappedPkg{Name: name, Bin: bp, How: "provides"}, nil, nil
	}
	if s, ok := ls.skips[name]; ok {
		return nil, &SkippedPkg{Name: name, Reason: s.Reason}, nil
	}
	return nil, nil, fmt.Errorf("GL package %s has no local build (map it with a config.yml alias or list it under skip)", name)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// mapNames maps a list of names, collecting every unmapped name into one
// error so a new cname reports all its gaps at once.
func (ls *LegacySet) mapNames(names []string) ([]*MappedPkg, []SkippedPkg, error) {
	var mapped []*MappedPkg
	var skipped []SkippedPkg
	var errs []string
	for _, n := range names {
		m, s, err := ls.mapName(n)
		switch {
		case err != nil:
			errs = append(errs, err.Error())
		case s != nil:
			skipped = append(skipped, *s)
		default:
			mapped = append(mapped, m)
		}
	}
	if len(errs) > 0 {
		return nil, nil, errors.New(strings.Join(errs, "\n"))
	}
	return mapped, skipped, nil
}

// resolve resolves a cname under the frankenstein opt-in.
func (ls *LegacySet) resolve(cname string) (*features.Resolution, error) {
	allow := false
	switch v := os.Getenv(LegacyFrankensteinEnv); v {
	case "":
	case "1":
		allow = true
	default:
		return nil, fmt.Errorf("%s=%q: only 1 (or unset) is accepted", LegacyFrankensteinEnv, v)
	}
	if err := features.ValidateCName(cname); err != nil {
		return nil, err
	}
	r, err := ls.tree.Resolve(cname, allow)
	var fe *features.FrankensteinError
	if errors.As(err, &fe) {
		return nil, fmt.Errorf("%w (set %s=1 to build it anyway)", err, LegacyFrankensteinEnv)
	}
	return r, err
}

// ParseLegacyKey splits a legacy key into kind, cname and arch.
func ParseLegacyKey(key string) (kind, cname, arch string, err error) {
	parts := strings.Split(key, ":")
	if len(parts) != 3 || (parts[0] != LegacyRootfsKind && parts[0] != LegacyDiskKind) || parts[1] == "" || parts[2] == "" {
		return "", "", "", fmt.Errorf("%q: want %s:<cname>:<arch> or %s:<cname>:<arch>", key, LegacyRootfsKind, LegacyDiskKind)
	}
	return parts[0], parts[1], parts[2], nil
}

// Node returns the node for a legacy key, creating it (and its rootfs, for a
// disk) on first use. The returned canonical key differs from key when the
// cname is not in canonical form (e.g. aws-_prod-gardener). A key for another
// architecture returns (nil, "", nil): it does not exist in this graph.
func (ls *LegacySet) Node(key string) (artifact.Artifact, string, error) {
	kind, cname, arch, err := ParseLegacyKey(key)
	if err != nil {
		return nil, "", err
	}
	if arch != ls.arch {
		return nil, "", nil
	}
	r, err := ls.resolve(cname)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", key, err)
	}
	rootfs, err := ls.rootfsFor(r)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", key, err)
	}
	if kind == LegacyRootfsKind {
		return rootfs, rootfs.Key(), nil
	}
	disk, err := ls.diskFor(rootfs)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", key, err)
	}
	return disk, disk.Key(), nil
}

// LegacyPlan is everything graph construction derives for one cname: the
// resolution, the mapped package sets, the image plan and the staged trees.
// `glbx legacy resolve` prints it.
type LegacyPlan struct {
	Resolution *features.Resolution
	Packages   *features.PackageList
	Bootstrap  []*MappedPkg
	Pkgs       []*MappedPkg
	Skipped    []SkippedPkg
	ImagePlan  *features.ImagePlan
	Configure  *features.StagedTree
	Image      *features.StagedTree
}

// Plan computes the LegacyPlan of a cname without creating nodes.
func (ls *LegacySet) Plan(cname string) (*LegacyPlan, error) {
	r, err := ls.resolve(cname)
	if err != nil {
		return nil, err
	}
	return ls.plan(r)
}

func (ls *LegacySet) plan(r *features.Resolution) (*LegacyPlan, error) {
	p := &LegacyPlan{Resolution: r}
	var err error
	if p.Packages, err = ls.tree.Packages(r, ls.arch); err != nil {
		return nil, err
	}
	boot, err := buildcfg.FilterArch(ls.conf.Bootstrap, ls.arch)
	if err != nil {
		return nil, fmt.Errorf("config.yml bootstrap: %w", err)
	}
	var skipB, skipP []SkippedPkg
	if p.Bootstrap, skipB, err = ls.mapNames(boot); err != nil {
		return nil, fmt.Errorf("config.yml bootstrap:\n%w", err)
	}
	if p.Pkgs, skipP, err = ls.mapNames(p.Packages.Packages); err != nil {
		return nil, err
	}
	p.Skipped = append(skipB, skipP...)
	if p.ImagePlan, err = ls.tree.Plan(r); err != nil {
		return nil, err
	}
	if p.Configure, err = features.StageSet(features.Configure, ls.tree, r); err != nil {
		return nil, err
	}
	if p.Image, err = features.StageSet(features.Image, ls.tree, r); err != nil {
		return nil, err
	}
	return p, nil
}

func (ls *LegacySet) rootfsFor(r *features.Resolution) (*LegacyRootfs, error) {
	if n, ok := ls.rootfs[r.CName]; ok {
		return n, nil
	}
	p, err := ls.plan(r)
	if err != nil {
		return nil, err
	}
	n := &LegacyRootfs{
		set:       ls,
		res:       r,
		plan:      p,
		bootstrap: dedupBins(p.Bootstrap, nil),
	}
	n.pkgs = dedupBins(p.Pkgs, n.bootstrap)
	ls.rootfs[r.CName] = n
	return n, nil
}

// dedupBins returns the binaries of mapped in order, each once, leaving out
// those already in skip.
func dedupBins(mapped []*MappedPkg, skip []*debianBinaryPkg) []*debianBinaryPkg {
	seen := make(map[string]bool)
	for _, bp := range skip {
		seen[bp.Key()] = true
	}
	var out []*debianBinaryPkg
	for _, m := range mapped {
		if !seen[m.Bin.Key()] {
			seen[m.Bin.Key()] = true
			out = append(out, m.Bin)
		}
	}
	return out
}

func (ls *LegacySet) diskFor(rootfs *LegacyRootfs) (*LegacyDisk, error) {
	if n, ok := ls.disks[rootfs.res.CName]; ok {
		return n, nil
	}
	n := &LegacyDisk{set: ls, rootfs: rootfs}
	ls.disks[rootfs.res.CName] = n
	return n, nil
}

// FlavorKeys returns the disk keys of flavors.yml entries for this arch.
func (ls *LegacySet) FlavorKeys() ([]string, error) {
	flavors, err := buildcfg.LoadLegacyFlavors(ls.confDir)
	if err != nil {
		return nil, fmt.Errorf("legacy-builder/flavors.yml: %w", err)
	}
	var keys []string
	for _, f := range flavors {
		cname, arch, version, err := features.ParseTarget(f)
		if err != nil || arch == "" || version != "" {
			return nil, fmt.Errorf("legacy-builder/flavors.yml: %q is not a <cname>-<arch> flavor", f)
		}
		if arch == ls.arch {
			keys = append(keys, LegacyDiskKind+":"+cname+":"+arch)
		}
	}
	return keys, nil
}

// legacyBase is the builder's artifact base name of a cname on arch.
func legacyBase(cname, arch string) string {
	return cname + "-" + arch + "-" + legacyVersion + "-" + legacyCommit
}

// The fixed builder version and commit of every compat build: there is no apt
// repository version and the config repo commit is not an input.
const (
	legacyVersion = "untagged"
	legacyCommit  = "local"
)

// legacyEnv is the builder env contract given to every feature script.
func legacyEnv(r *features.Resolution, arch, tempfsSize string, timestamp int64) []string {
	ts := fmt.Sprint(timestamp)
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"LANG=C.UTF-8",
		"BUILDER_CNAME=" + r.CName,
		"BUILDER_FLAVOR=" + r.CName + "-" + arch,
		"BUILDER_VERSIONED_FLAVOR=" + r.CName + "-" + arch + "-" + legacyVersion,
		"BUILDER_ARTIFACT_BASE=" + legacyBase(r.CName, arch),
		"BUILDER_ARCH=" + arch,
		"BUILDER_VERSION=" + legacyVersion,
		"BUILDER_COMMIT=" + legacyCommit,
		"BUILDER_TIMESTAMP=" + ts,
		"BUILDER_FEATURES=" + strings.Join(r.Features, ","),
		"BUILDER_FEATURES_PLATFORMS=" + strings.Join(r.Platforms, ","),
		"BUILDER_FEATURES_ELEMENTS=" + strings.Join(r.Elements, ","),
		"BUILDER_FEATURES_FLAGS=" + strings.Join(r.Flags, ","),
		"TEMPFS_SIZE=" + tempfsSize,
		"GARDENLINUX_BUILDER_COMPAT=glbx",
		"SOURCE_DATE_EPOCH=" + ts,
	}
}

// featureParts folds the resolved feature list with each feature's type.
func (ls *LegacySet) featureParts(r *features.Resolution) []string {
	parts := []string{"features"}
	for _, f := range r.Features {
		parts = append(parts, string(ls.tree.Feature(f).Type)+":"+f)
	}
	return parts
}

// lockParts folds the arch-matching file hashes of a tooling lock.
func lockParts(path, arch string) ([]string, error) {
	tools, err := buildcfg.LoadBuildDeps(path)
	if err != nil {
		return nil, err
	}
	var parts []string
	for _, f := range buildcfg.FilesForArch(tools, arch) {
		parts = append(parts, f.Hash.String())
	}
	return parts, nil
}

// SBOM: the legacy-builder kinds emit no SBOM document (the builder's syft
// .sbom is not reproduced; wiring them into glbx's SBOM machinery is open).
func (n *LegacyRootfs) SBOM(artifact.SBOMContext) ([]byte, error) { return nil, nil }

// SBOM: see LegacyRootfs.SBOM.
func (n *LegacyDisk) SBOM(artifact.SBOMContext) ([]byte, error) { return nil, nil }

// OpenLegacySet loads the legacy-builder set of a conf dir for one arch
// without building a graph (for inspection commands).
func OpenLegacySet(cfg GraphConfig) (*LegacySet, error) {
	ps, err := NewPackageSet(filepath.Join(cfg.ConfDir, "pkgs"), cfg.Arch, cfg.Store, cfg.StubPath, cfg.ScratchDir)
	if err != nil {
		return nil, err
	}
	ts, err := NewToolingSet(filepath.Join(cfg.ConfDir, "images.d", "tooling"), cfg.Arch, cfg.Store, cfg.StubPath, cfg.ScratchDir)
	if err != nil {
		return nil, err
	}
	ls, err := NewLegacySet(cfg, ps, ts)
	if err != nil {
		return nil, err
	}
	if ls == nil {
		return nil, fmt.Errorf("no %s/ directory in %s", buildcfg.LegacyDir, cfg.ConfDir)
	}
	return ls, nil
}

// Key of a mapped package's binary, for display.
func (m *MappedPkg) Key() string { return m.Bin.sourceBuild.Name + ":" + m.Bin.name }
