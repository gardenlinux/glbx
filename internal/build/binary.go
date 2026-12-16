package build

import (
	"fmt"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/debian/deb822"
	"github.com/gardenlinux/glbx/internal/debian/depends"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

// binarySeed is the per-type identity seed for binary packages, folded in after
// the global seed so regenerating it invalidates exactly the binary packages.
// Regenerate when a change makes binary-package derivation incompatible with
// prior cache entries:
//
//	openssl rand -hex 16
const binarySeed = "fc5e09e778b6e25c7b2e2644f29589cc"

// debianBinaryPkg is the per-binary artifact. It performs no compilation: it
// selects one named binary from its parent source build's outputs and re-emits
// it as the thing downstream artifacts depend on. The validation that every
// runtime dependency is locally built, and the install check, are layered on in
// a later stage. Created via DebianPkgBuild.Binary(name).
type debianBinaryPkg struct {
	name         string
	sourceBuild  *DebianPkgBuild
	extraDeps    []*debianBinaryPkg
	includes     []*debianBinaryPkg
	store        *objstore.Store
	identity     objstore.Hash
	pkgSet       binaryResolver
	depsResolved bool
	// hashing marks an Identity computation in progress, so a dependency
	// cycle surfaces as an error instead of unbounded recursion.
	hashing bool
}

func (b *debianBinaryPkg) Key() string {
	return fmt.Sprintf("debian-binary-pkg:%s:%s:%s", b.sourceBuild.Name, b.name, b.sourceBuild.Arch)
}

func (b *debianBinaryPkg) ShortName() string {
	return b.name
}

// GroupKey is the source package name, so that all binaries produced by the
// same source build collate into one group (e.g. a single CI job).
func (b *debianBinaryPkg) GroupKey() string {
	return b.sourceBuild.Name
}

func (b *debianBinaryPkg) Depends() []artifact.Artifact {
	b.resolveExtraDeps()
	deps := []artifact.Artifact{b.sourceBuild}
	for _, extra := range b.extraDeps {
		deps = append(deps, extra)
	}
	// Order this binary after the cross-source build closure that is reachable
	// only through its sibling Includes. The install check resolves this
	// binary's full runtime closure (buildLocalIndex walks extraDeps AND
	// includes), so every artifact that closure loads must be built first. A
	// sibling Include carries no build-order edge for the includer (it is
	// co-produced by the shared source build, already a Depends, so ordering
	// against it would be a cycle) — but the sibling's *own* cross-source
	// dependencies are a different source build and are otherwise unordered
	// against us. Example: libpam-runtime Includes libpam-modules (both from the
	// pam source build); libpam-modules Depends glibc:libc6. Without this edge
	// nothing orders libc6 before libpam-runtime's install check, which fails
	// with "libc6 not in index". Like every Depends edge they fold into
	// Identity: the install check's verdict depends on them.
	for _, extra := range b.includeExtraDeps() {
		deps = append(deps, extra)
	}
	return deps
}

// includeExtraDeps returns the cross-source binary packages reachable from this
// binary's sibling Includes (transitively through further sibling Includes),
// i.e. the extraDeps of the same-source closure. Same-source siblings are
// excluded — they impose no build order and are covered by the shared source
// build. The result is the set of different-source binaries the install check
// will load via its includes that are not already direct extraDeps of this
// binary. Each returned node brings its own Depends chain, so transitive
// ordering of their subtrees needs no extra edges here.
func (b *debianBinaryPkg) includeExtraDeps() []*debianBinaryPkg {
	b.resolveExtraDeps()
	seen := map[string]bool{}
	var out []*debianBinaryPkg
	// Walk the same-source sibling closure, collecting cross-source extraDeps.
	var walkSiblings func(sib *debianBinaryPkg)
	visited := map[string]bool{}
	walkSiblings = func(sib *debianBinaryPkg) {
		key := sib.sourceBuild.Name + ":" + sib.name
		if visited[key] {
			return
		}
		visited[key] = true
		sib.resolveExtraDeps()
		for _, dep := range sib.extraDeps {
			k := dep.sourceBuild.Name + ":" + dep.name
			if !seen[k] {
				seen[k] = true
				out = append(out, dep)
			}
		}
		for _, inc := range sib.includes {
			walkSiblings(inc)
		}
	}
	for _, inc := range b.includes {
		walkSiblings(inc)
	}
	return out
}

// Includes returns sibling binaries from the same source build referenced via
// runtime_depends. They contribute to the closure but impose no build order:
// siblings are co-produced by the shared source build (a Depends), so an
// explicit edge would only create an artificial cycle.
func (b *debianBinaryPkg) Includes() []artifact.Artifact {
	b.resolveExtraDeps()
	out := make([]artifact.Artifact, 0, len(b.includes))
	for _, inc := range b.includes {
		out = append(out, inc)
	}
	return out
}

func (b *debianBinaryPkg) resolveExtraDeps() {
	if b.depsResolved || b.pkgSet == nil {
		return
	}
	b.depsResolved = true

	buildYML, err := buildcfg.LoadBuildYMLForArch(b.sourceBuild.PkgDir, b.sourceBuild.Arch)
	if err != nil {
		return
	}

	addDep := func(srcName, binName string) {
		bp, err := b.pkgSet.Binary(srcName, binName)
		if err != nil {
			return
		}
		if bp.sourceBuild == b.sourceBuild {
			b.includes = append(b.includes, bp)
		} else {
			b.extraDeps = append(b.extraDeps, bp)
		}
	}

	// runtime_depends is keyed by produced binary name; its values were already
	// resolved for this binary's architecture by LoadBuildYMLForArch.
	for _, depSpec := range buildYML.RuntimeDepends[b.name] {
		if src, bin, ok := strings.Cut(depSpec, ":"); ok {
			addDep(src, bin)
		}
	}
	// build_depends are locally built too, so they count toward locality.
	for _, depSpec := range buildYML.BuildDepends {
		if src, bin, ok := strings.Cut(depSpec, ":"); ok {
			addDep(src, bin)
		}
	}
}

// closureDeps returns every debianBinaryPkg reachable from this binary via
// extraDeps and includes (including b itself), deduplicated by name. It is the
// same walk buildLocalSet performs, exposed so the locality check can pull each
// dep's built control blob.
func (b *debianBinaryPkg) closureDeps() []*debianBinaryPkg {
	seen := make(map[string]bool)
	var out []*debianBinaryPkg
	var walk func(bp *debianBinaryPkg)
	walk = func(bp *debianBinaryPkg) {
		if seen[bp.name] {
			return
		}
		seen[bp.name] = true
		out = append(out, bp)
		bp.resolveExtraDeps()
		for _, dep := range bp.extraDeps {
			walk(dep)
		}
		for _, inc := range bp.includes {
			walk(inc)
		}
	}
	walk(b)
	return out
}

// Inputs references the .deb and control for this binary plus those of any
// sibling Includes, all sourced from the parent source build's manifest. It
// also pulls the built control blob of every dependency in the locality
// closure, so validateLocality can read each dep's build-time-expanded
// Provides (e.g. perl-base's ${perlapi:Provides} -> perlapi-<ver>) rather than
// the unexpanded source control.
func (b *debianBinaryPkg) Inputs() []artifact.Input {
	b.resolveExtraDeps()
	inputs := []artifact.Input{
		{Source: b.sourceBuild, Name: b.name + ".deb"},
		{Source: b.sourceBuild, Name: "control:" + b.name},
	}
	for _, sib := range b.includes {
		inputs = append(inputs,
			artifact.Input{Source: b.sourceBuild, Name: sib.name + ".deb"},
			artifact.Input{Source: b.sourceBuild, Name: "control:" + sib.name},
		)
	}
	// Built control of every closure dep, keyed "control:<name>" (same scheme as
	// self/siblings; names are distinct so there is no collision). Deduplicated.
	seen := map[string]bool{b.name: true}
	for _, sib := range b.includes {
		seen[sib.name] = true
	}
	for _, dep := range b.closureDeps() {
		if seen[dep.name] {
			continue
		}
		seen[dep.name] = true
		inputs = append(inputs, artifact.Input{
			Source: dep.sourceBuild,
			Name:   "control:" + dep.name,
		})
	}
	return inputs
}

func (b *debianBinaryPkg) OutputRefs(store *objstore.Store) (objstore.Hash, []objstore.Hash, error) {
	return artifact.ResolveOutputRefs(b, store)
}

func (b *debianBinaryPkg) Identity() (objstore.Hash, error) {
	if !b.identity.IsZero() {
		return b.identity, nil
	}
	if b.hashing {
		return objstore.Hash{}, fmt.Errorf("identity cycle through %s", b.Key())
	}
	b.hashing = true
	defer func() { b.hashing = false }()
	b.resolveExtraDeps()

	parts := []string{artifact.IDSeed(), binarySeed, b.name}

	srcID, err := b.sourceBuild.Identity()
	if err != nil {
		return objstore.Hash{}, err
	}
	parts = append(parts, srcID.String())

	for _, dep := range b.extraDeps {
		depID, err := dep.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("get dep identity for %s: %w", dep.name, err)
		}
		parts = append(parts, depID.String())
	}

	// Sibling includes fold their Key() rather than Identity() to avoid mutual
	// recursion; same-source content is already captured through srcID.
	for _, sib := range b.includes {
		parts = append(parts, "include:"+sib.Key())
	}

	// The cross-source dependencies reachable only through sibling Includes
	// (Depends edges, see Depends) fold last, so a binary without any hashes
	// as before. Direct extraDeps are already folded above.
	direct := make(map[string]bool, len(b.extraDeps))
	for _, dep := range b.extraDeps {
		direct[dep.Key()] = true
	}
	for _, dep := range b.includeExtraDeps() {
		if direct[dep.Key()] {
			continue
		}
		depID, err := dep.Identity()
		if err != nil {
			return objstore.Hash{}, fmt.Errorf("get include dep identity for %s: %w", dep.name, err)
		}
		parts = append(parts, "include-dep:"+depID.String())
	}

	hash := objstore.ConcatHash(parts...)
	b.identity = hash
	return hash, nil
}

// Build validates the selected binary: it checks that every runtime dependency
// is satisfiable from the locally built set (plus any per-binary lockfile_deps
// allowance), runs an install check in a bootstrapped sandbox, and re-emits the
// validated .deb and control as this artifact's outputs.
func (b *debianBinaryPkg) Build(ctx artifact.BuildContext) ([]artifact.Output, error) {
	l := log.From(ctx.Ctx, log.Binary)
	l.Info("validating %s", b.name)

	debHash, ok := ctx.Inputs[b.name+".deb"]
	if !ok {
		return nil, fmt.Errorf("binary package %s: no .deb in resolved inputs", b.name)
	}
	controlKey := "control:" + b.name
	controlHash, ok := ctx.Inputs[controlKey]
	if !ok {
		return nil, fmt.Errorf("binary package %s: control metadata not found", b.name)
	}

	if err := b.validateLocality(ctx.Store, controlHash, ctx.Inputs); err != nil {
		return nil, err
	}
	l.Info("%s: locality check passed", b.name)

	if err := b.installCheck(ctx.Ctx, ctx.Store, debHash, controlHash); err != nil {
		return nil, err
	}

	return []artifact.Output{
		{Name: b.name + ".deb", Hash: debHash},
		{Name: controlKey, Hash: controlHash},
	}, nil
}

// validateLocality parses the binary's control stanza and verifies every
// runtime Depends/Pre-Depends alternative is satisfiable either from the local
// build closure or from this binary's declared lockfile_deps allowance.
func (b *debianBinaryPkg) validateLocality(store *objstore.Store, controlHash objstore.Hash, inputs map[string]objstore.Hash) error {
	reader, err := store.Blobs.Open(controlHash)
	if err != nil {
		return fmt.Errorf("binary package %s: open control blob: %w", b.name, err)
	}
	defer reader.Close()

	control, err := deb822.NewReader(reader).Next()
	if err != nil {
		return fmt.Errorf("binary package %s: parse control: %w", b.name, err)
	}

	var allDeps string
	if d, ok := control["depends"]; ok {
		allDeps = d
	}
	if pd, ok := control["pre-depends"]; ok {
		if allDeps != "" {
			allDeps += ", "
		}
		allDeps += pd
	}
	if allDeps == "" {
		return nil
	}

	depList, err := depends.Parse(allDeps)
	if err != nil {
		return fmt.Errorf("binary package %s: parse depends %q: %w", b.name, allDeps, err)
	}

	localSet := b.buildLocalSet()

	// Augment the local virtual set with Provides read from each closure dep's
	// BUILT control (available via inputs as "control:<name>"). The static
	// ProvidesMap in buildLocalSet only sees source control, so build-time
	// substvar Provides such as perl-base's ${perlapi:Provides} -> perlapi-<ver>
	// are invisible there; the built control has them expanded.
	for _, dep := range b.closureDeps() {
		h, ok := inputs["control:"+dep.name]
		if !ok {
			continue
		}
		virts, err := providesFromControlBlob(store, h)
		if err != nil {
			return fmt.Errorf("binary package %s: read built Provides for %s: %w", b.name, dep.name, err)
		}
		for _, v := range virts {
			localSet[v] = true
		}
	}

	lockfileAllowed := make(map[string]bool)
	for _, name := range b.lockfileDepNames() {
		lockfileAllowed[name] = true
	}

	var unsatisfied []string
	for _, alt := range depList {
		if altSatisfied(alt, localSet) || altSatisfied(alt, lockfileAllowed) {
			continue
		}
		var names []string
		for _, d := range alt {
			names = append(names, d.Name)
		}
		unsatisfied = append(unsatisfied, strings.Join(names, " | "))
	}
	if len(unsatisfied) > 0 {
		return fmt.Errorf("binary package %s: locality check failed — runtime deps not locally built: [%s]",
			b.name, strings.Join(unsatisfied, ", "))
	}
	return nil
}

// buildLocalSet is the set of package names (and their virtual provides)
// reachable from this binary via extraDeps and includes.
func (b *debianBinaryPkg) buildLocalSet() map[string]bool {
	local := make(map[string]bool)
	var walk func(bp *debianBinaryPkg)
	walk = func(bp *debianBinaryPkg) {
		if local[bp.name] {
			return
		}
		local[bp.name] = true
		bp.resolveExtraDeps()
		for _, dep := range bp.extraDeps {
			walk(dep)
		}
		for _, inc := range bp.includes {
			walk(inc)
		}
	}
	walk(b)

	if b.pkgSet != nil {
		provides := b.pkgSet.ProvidesMap()
		for name := range local {
			for _, virt := range provides[name] {
				local[virt] = true
			}
		}
	}
	return local
}

// providesFromControlBlob opens a built control blob and returns the virtual
// package names from its Provides: field, with version constraints stripped.
// Unlike the static source-control ProvidesMap, this reflects build-time
// substvar expansion (e.g. ${perlapi:Provides}).
func providesFromControlBlob(store *objstore.Store, h objstore.Hash) ([]string, error) {
	reader, err := store.Blobs.Open(h)
	if err != nil {
		return nil, fmt.Errorf("open control blob: %w", err)
	}
	defer reader.Close()
	control, err := deb822.NewReader(reader).Next()
	if err != nil {
		return nil, fmt.Errorf("parse control: %w", err)
	}
	if v := control["provides"]; v != "" {
		return splitProvides(v), nil
	}
	return nil, nil
}

// altSatisfied reports whether at least one alternative name is in set.
func altSatisfied(alt []depends.Dependency, set map[string]bool) bool {
	for _, dep := range alt {
		if set[dep.Name] {
			return true
		}
	}
	return false
}

// lockfileDepNames returns the lockfile_deps declared on this binary. They are
// strictly local to the declaring binary and never inherited by consumers.
func (b *debianBinaryPkg) lockfileDepNames() []string {
	buildYML, err := buildcfg.LoadBuildYMLForArch(b.sourceBuild.PkgDir, b.sourceBuild.Arch)
	if err != nil {
		return nil
	}
	return buildYML.LockfileDeps[b.name]
}
