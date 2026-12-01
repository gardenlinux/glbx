# SBOM generation

The [SBOMs](../concepts/sbom.md) concept chapter fixes *what* glbx emits: one
CycloneDX 1.6 JSON document per artifact result, the component and containment
shapes, the bom-ref / serialNumber scheme, and the cross-document import contract.
This chapter is the code tour — how the generator is structured, where the writers
live, and the one invariant everything leans on.

The generator lives in `internal/build/sbom_*.go`, plus the storage and seed
plumbing in `internal/artifact/sbom.go`. The engine calls it after a node's manifest
is stored; the result is written to the object store as an ordinary blob under a map
key, exactly as described in the concept chapter's storage section.

## The one invariant: identity is a pure function of (namespace, M, path)

Every document's `serialNumber` is a version-8 UUID encoding of the first 16 bytes
of its SBOM map key `K(A,M) = ConcatHash(sbomSeed, A, M)` — the same hash the object
store uses to address the document — and every component's `bom-ref` is the plain
element path (`outputs/fixture.deb`, `artifact-build`, …). `serialNumberFor(namespace,
manifest)` (`sbom_cyclonedx.go`) computes the serialNumber from that map key;
`cdxDoc.bomLink(producer, ref)` builds the BOM-Link URN a consumer uses to name a
component in a *different* producer's document (`urn:cdx:<uuid>/1#<ref>`).

That determinism is the whole basis of cross-document references. A consumer that
needs to point at a producer's output does not invent an identifier or copy one it
was handed — it recomputes the exact BOM-Link the producer's document answers to,
from the producer's manifest hash and the known element path. Consumer and producer
never coordinate; they agree because they run the same pure functions. `segEscape`
percent-encodes the arbitrary-byte path segments (output names, file paths) so a name
like `control:fixture` survives as one identifiable bom-ref segment
(`control%3Afixture`), identically on both sides.

A foreign endpoint is materialized as a **local proxy component** whose `bom`
externalReference carries the BOM-Link; a nested child, a workflow input, or a
pedigree ancestor that lives in another document is this proxy. See `importProxy`
below.

## The opinionated helper library

`sbom_cyclonedx.go` is a deliberately narrow, CycloneDX-opinionated builder — not a
general CycloneDX library. It encodes exactly the shapes, bom-ref scheme and JSON
serialization the concept chapter fixes, and nothing else. A writer works in
Go-native terms ("this build consumes these inputs and tools and produces these
outputs; the outputs contain these things") and never touches raw CycloneDX JSON.

`cdxDoc` models the build as an **action** (a `formulation` workflow) and the
materials/outputs as **things** (`components`), related by containment (component
nesting) and, for a byte copy, pedigree. Its surface:

- **Component constructors** each register one thing by bom-ref: `debPackage`
  (a `.deb`), `sourcePackage` (source-by-coordinates), `fileElement` / `outputFile`,
  `gitPackagingElement`, `environment` (type `container`), `payload`. Every component
  is type `file` except the environment; glbx asserts no software nature. `addAgent`
  records the creator tool name for `metadata.tools`. `addArtifactBuild` opens the
  build workflow and emits the manifest `file` component as a build output; it creates
  no component for the build itself.
- **`relate(from, relType, to, scope)`** routes each writer verb to the mechanism
  that is true: `hasInput` / `usesTool` / `configures` become the workflow's
  **inputs**; `hasOutput` becomes a workflow **output**; `contains` / `hasMetadata` /
  `hasStaticLink` / `expandsTo` **nest** `to` inside `from` (`components[]`);
  `copiedTo` records `from` as a `pedigree.ancestors` entry of `to`. `hasStaticLink`
  also stamps `glbx:relationship=static-link` on the nested child. No `dependencies`
  are produced. `scope` is unused.
- **`importProxy(producer, path, docChecksum, found)`** is the cross-document
  primitive. It emits a local proxy component (type `file`) with bom-ref
  `imports/<N>/<path>`, whose `bom` externalReference `url` is the BOM-Link to the
  real element and whose `hashes` pin the producer's whole serialized document; the
  returned bom-ref is used as a nested child, workflow input or pedigree ancestor. The
  producer manifest hash `N` is recorded as a `glbx:import:manifest` property for the
  closure walker. When `found` is false the proxy and BOM-Link are still emitted but
  the hashes are dropped and `glbx:import:unavailable` is set.
- **`marshal`** finalizes: `metadata` (epoch `timestamp`, the glbx tool, no subject
  component), the component assembly tree built from the nesting map (and pedigree
  ancestors folded onto their outputs), and the build action as
  `formulation[].workflows[]` (`buildFormula`) with its sorted `inputs`/`outputs`.
  There is no `dependencies` array.

`addArtifactBuild` opens the build action, not a component: CycloneDX models a build
as a `formulation` workflow (`taskTypes: ["build"]`), so there is no `metadata.component`
and nothing in `components` claims to *be* the build. `producerManifest` resolves a
dependency artifact to its output-manifest hash `N` and CycloneDX document checksum
`D` (via the artifact's `OutputRefs` and the SBOM map key), the two values
`importProxy` needs.

## Per-kind writers

Each artifact kind's `SBOM` method lives in its own file and only expresses its own
inputs, environment and outputs; everything else is the shared library.

- **`sbom_source.go`** — `writeSourceBuildSBOM` drives both `debian-pkg-build`
  (`DebianPkgBuild.SBOM`) and, through the embedded inner build, `tooling-pkg-build`
  (`ToolingPkgBuild.SBOM`); the two differ only in the build type and in where the
  build-container packages come from. It also hosts `emitPackageOutputs` (each
  `<bin>.deb` with its nested `control:<bin>` and static-link components), reused by
  the binary writer, and `staticBuiltUsing`, which parses a control stanza's
  `Built-Using` / `Static-Built-Using` fields into the static-link declarations.
- **`sbom_binary.go`** — `debianBinaryPkg.SBOM` references the source build's selected
  `.deb` and control through proxies, re-emits them under the validation manifest, and
  records the proxies as `pedigree.ancestors` of the re-emitted outputs; it describes
  the install-check bootstrap container.
- **`sbom_rootfs.go`** — `Rootfs.SBOM` nests the `payload` in `rootfs.tar.gz` and
  nests each shipped package (via its producing binary-package proxy) in the
  `payload`, and describes the discarded Layer-1 configuration tooling under the
  `layer1` environment.
- **`sbom_image.go`** — `Image.SBOM` nests the rootfs payload and any included images
  in the image output (for example a disk embedding an initrd), describes the
  assembly container, and records the recipe and literal inputs.

Each writer recomputes the package sets it describes the same way `Build` assembled
them (`recomputeChrootPkgs`, `recomputeInstallCheckChroot`, the rootfs install/Layer-1
split), so the SBOM reflects the actual build, and tolerates a missing lockfile for
degenerate inputs rather than failing.

The writers call the helper through a small, stable surface (`d.bomRef`, `d.relate`,
`d.importProxy`, `d.marshal`, the component constructors), so each per-kind writer
expresses only its own inputs, environment and outputs and leaves the CycloneDX
envelope entirely to the helper.

## Git packaging references

`sbom_git.go` resolves the VCS coordinates of a package's `src/debian` directory for
the packaging component's `vcs` externalReference: the repository
(`GLBX_SBOM_SOURCE_REPO`, else the checkout's `origin`, else the repository root
path), the `HEAD` commit, and the repo-relative subdirectory. It is best-effort —
outside a git checkout the commit is empty and the locator degrades gracefully. The
emitted locator string is `git+<repo>@<commit>#<subdir>`, with the `@<commit>` and
`#<subdir>` parts omitted when empty.

## The `SBOM` interface and engine wiring

The `Artifact.SBOM` method (`internal/artifact/artifact.go`) takes an `SBOMContext`
carrying everything a writer needs that is not already on the artifact: the store, the
resolved build inputs, the emitted outputs, the identity, the output-manifest hash the
SBOM is keyed on, and the active SBOM namespace. An artifact kind that produces no
SBOM returns `nil`.

`internal/artifact/sbom.go` holds the storage side: the dedicated SBOM seed,
`SBOMNamespace` (`GLBX_SBOM_NAMESPACE`, default `localhost`), the `sbomMapKey` fold,
and `storeSBOM`, which the engine calls after `storeManifest`. The CycloneDX document
is written as an ordinary object-store blob and bound by a map entry under the folded
key; a `nil` SBOM is a no-op. This is local-store only — publication is the separate
step below.

The seed is folded into the SBOM map key, so documents stored under one seed value
never collide with those under another, and a lookup that misses is the ordinary
missing-SBOM path. To force the whole cache to regenerate SBOMs for already-built
artifacts, rotate the *identity* seed (or set `$GLBX_ID_SEED_OVERRIDE`), which changes
output-manifest hashes and so re-runs the builds and their SBOM writers.

## Closure resolution

`parseSBOMImports` (`internal/artifact/sbom.go`) reads one CycloneDX document and
returns the producer output-manifest hashes it references, by reading the
`glbx:import:manifest` property off each import proxy component (it walks nested
components too, though glbx emits proxies at the top level). This is robust and avoids
inverting the serialNumber fold.

`artifact.SBOMClosure(store, namespace, M)` resolves `M → K(A,M) → D`, parses the
document's import proxies for producer manifest hashes `N`, and recurses, returning the
root-first, producer-sorted `SBOMRef` list. A root whose SBOM is absent locally yields
`found=false` (no error) so a legacy/partial cache still publishes its payload; a
*referenced* producer that is missing is an error (an incomplete closure is never
published).

## Publishing SBOMs

`glbx publish` uploads SBOMs in two layers (the OCI section of the
[concept chapter](../concepts/sbom.md#oci-layout-and-publication) fixes the contract):

1. **Native layer** — each SBOM document blob `D` and its `K(A,M)→D` map entry go up
   as ordinary objstore blob + `map-<K>` alias, so a normal pull-through consumer
   resolves SBOMs with no special handling.
2. **Convenience layer** — a `sbom-<M>` OCI manifest aggregating the whole CycloneDX
   import closure of `M` as `application/vnd.cyclonedx+json` layers (titled
   `<N>.cdx.json`), so `oras pull` fetches the closure in one call.

**Command plumbing** (`cmd/glbx/publish.go`): each publish source
(`fromGraph` / `fromManifest`) records the selected output-manifest hashes;
`collectSBOMs` turns them into the native blob + alias worklist (deduplicated across
closures) and one closure spec per selected root. The native SBOM blobs and aliases
are uploaded **unconditionally** — crucially, they bypass the `--aliases-to`
reproducibility withholding, so a `build` runner that defers its graph aliases still
uploads SBOMs, and the later `--aliases-from` run carries none (the manifest set is
empty on that path). Closure tags are pushed after `Publish` so their layer blobs are
already up.

**Never overwrite.** `Publisher.EnsureSBOMClosure` (and `EnsureAlias` for the map
entry) check `tagExists` before writing: if `sbom-<M>` or `map-<K>` already exists, a
prior publisher won and this is a no-op. First writer wins; concurrent rebuilds of one
`M` converge. The `manifest`/`descriptor` structs in `remote.go` carry an
`artifactType` and per-layer `annotations` for the closure manifest; `closureManifest`
sets the `application/vnd.cyclonedx+json` layer media type and the `<N>.cdx.json`
titles.

**GC retention.** `cache gc`'s keep-set (`cmd/glbx/cache.go`) also pins every
reachable artifact's SBOM closure blobs, so a locally generated SBOM is never
reclaimed while its artifact is still reachable from the graph.
