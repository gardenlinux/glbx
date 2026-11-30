# SBOMs

glbx emits a CycloneDX software bill of materials for every artifact result it
builds. There is **one CycloneDX document per artifact result in a selected SBOM
namespace**, and that result is identified by the hash of its
[output manifest](./artifact-model.md#the-output-manifest). A source build that
emits ten Debian binary packages produces one CycloneDX document with ten named
package outputs; binary validation, rootfs assembly, image assembly and image
tooling builds each describe their own artifact result the same way.

Each document describes one glbx build and its outputs. The build is an **action** —
a CycloneDX `formulation` workflow that consumes inputs and produces outputs. Its
sources and the artifact `Depends` inputs it was built from, the build-environment
container and the packages in it, each emitted binary's outputs, and the static
links declared by those binaries are all `components`, wired by the workflow's
`inputs`/`outputs` and by the BOM's `dependencies` graph. A package can play more
than one role, and for any role its *origin* decides its CycloneDX shape: a
lockfile-provided package is described locally, while a glbx-provided one is
referenced through a local proxy component that carries a BOM-Link to the producing
document.

The documents are retrieved two ways. A glbx consumer pulls an individual
CycloneDX document through the [object store](./object-store.md), exactly as it
pulls any other blob. A consumer with only ORAS pulls the OCI tag
`sbom-<output-manifest-hash>` and gets the root CycloneDX document together with
every document it imports, directly or transitively — the **CycloneDX closure** —
in one call. Both paths reference the same underlying bytes.

This chapter fixes the addressing, the CycloneDX graph glbx emits, how one document
pins the producer documents it imports, how each artifact kind maps onto CycloneDX,
and the object-store and OCI retrieval contracts. The format is CycloneDX 1.6 JSON
throughout (`bomFormat: "CycloneDX"`, `specVersion: "1.6"`), serialized as a single
BOM object.

> glbx records what goes into and comes out of a build: the build is a `formulation`
> workflow with `inputs` and `outputs`; the things it touches are `components`, nested
> by containment (`components[]`); a cross-document reference is a local proxy
> component carrying a BOM-Link to the producing document. glbx does not record Debian
> runtime dependencies.

## Addresses and terminology

Several distinct hashes travel together in this chapter, and keeping them apart is
the whole of understanding the addressing. A document checksum is not an
output-manifest hash, and neither is the OCI manifest digest that an OCI tag
resolves to.

| Name | What it identifies |
| --- | --- |
| **Output-manifest hash** `M` | The SHA-256 of an artifact's [output manifest](./artifact-model.md#the-output-manifest), which lists the named outputs and their object-store blob hashes. `N` denotes the same kind of hash for a *producer* artifact. |
| **CycloneDX document checksum** `D` | The SHA-256 of one serialized CycloneDX document. Locally it is the object-store blob hash of that document; after publication, `sha256:<D>` is the OCI blob digest of the same bytes. |
| **Payload checksum** | The checksum of a named artifact output — e.g. the whole `fixture.deb` archive. The corresponding CycloneDX output component records this checksum. |
| **BOM serialNumber** `S(A,M)` | The RFC-4122 UUID carried in a document's `serialNumber`: a version-8 UUID encoding of the first 16 bytes of the SBOM map key `K(A,M)` below. It is the UUID a BOM-Link uses to name this document; a consumer recomputes a producer's serialNumber from `(A,N)` alone (the same map-key fold). |
| **SBOM map key** `K(A,M)` | The object-store map key folded from a dedicated SBOM seed, the selected SBOM namespace `A`, and the output-manifest hash `M`. The map entry under it points at `D`. |
| **OCI manifest digest** | The digest of an OCI manifest's own bytes. An OCI tag such as `sbom-<M>` resolves to an OCI manifest digest; the `M` in that tag names the artifact result. |

The SBOM namespace `A` is set with `GLBX_SBOM_NAMESPACE` and defaults to
`localhost`; Garden Linux CI uses `gardenlinux.io`. The same output manifest can
carry a local CycloneDX document and a CI CycloneDX document at once, each under its
own SBOM map entry.

A component's local identifier is its CycloneDX `bom-ref`, which glbx sets to a
plain **element path** — `outputs/fixture.deb`,
`inputs/deb/<name>/<version>/<arch>/<sha256>`, `environment/<role>`, `payload`,
`static-link/<n>/<v>`, and so on; the build action uses `artifact-build`. The output
name is preserved as one identifiable segment: `outputs/control%3Afixture` for
`control:fixture`. These bom-refs are only unique *within* a document; a reference
from another document names them through a BOM-Link (next section). The exported
file is named `<M>.cdx.json`.

## The CycloneDX graph for one artifact

A document has three parts a reader walks together:

- **`formulation`** holds the **build action** — a workflow with
  `taskTypes: ["build"]` (`bom-ref` `artifact-build`). Its `inputs` are the things
  the build consumed (source, build-environment container, recipe, and any producer
  outputs it took); its `outputs` are the things it produced (the `.deb`s, control
  stanzas, manifest, rootfs archive, image). The build is an *action*; nothing in
  `components` pretends to *be* the build, and there is no `metadata.component`.
- **`components`** holds the **things**: the outputs, the input materials, the
  build-environment container, and source-by-coordinates entries. A packaged
  artifact is a `file`; see the table.
- **`dependencies`** holds the standing **thing → thing** relations that outlive the
  build action: an emitted `.deb` contains its control stanza and its statically
  linked sources, a rootfs `payload` depends on the packages it ships, an environment
  depends on the packages in it, an image depends on the rootfs payload it carries.

The bytes are CycloneDX 1.6 JSON with a single BOM object. For the same evidence,
creation metadata and producer-document pins, glbx emits byte-reproducible
CycloneDX: BOM-Links and OCI layer descriptors refer to the exact bytes first
stored. `metadata.timestamp` is the normalized epoch `1970-01-01T00:00:00Z` and
`metadata.tools.components[0]` is the glbx tool, so generation is reproducible.

### The build action and the things

The `bom-ref` values below are the element paths glbx mints.

| bom-ref | CycloneDX shape and meaning |
| --- | --- |
| `artifact-build` | The build **action** — a `formulation` workflow with `taskTypes: ["build"]`, `uid`/`name` the build target key (e.g. `debian-pkg-build:openssl:arm64`). Its `inputs`/`outputs` reference the consumed and produced things. It carries three properties: `glbx:build:type` (`<kind>`), `glbx:build:arch`, and `glbx:build:typeUri` (`urn:glbx:gardenlinux.io/glbx/build-types/<kind>`, shared across namespaces). It is not a component. |
| `manifest` | A `file` component for the [output manifest](./artifact-model.md#the-output-manifest), checksum `M`, property `glbx:purpose=manifest`. It is a build output. |
| `outputs/<name>` | One component per named payload or control output, type `file`. A Debian binary carries its name, version, architecture-bearing PURL and archive checksum; a control stanza, rootfs archive or disk image carries its own checksum. |
| `source` and `payload` | `source` is the Debian source package for a package or tooling build — a source-by-coordinates entry (type `file`, `arch=source` PURL, property `glbx:purpose=source`, no bytes). For a rootfs, `payload` is the logical filesystem the delivered rootfs archive represents, a `file` component with property `glbx:purpose=filesystemImage`. |
| `inputs/…` and `environment/<role>` | Components for locally described materials and for the packages present in a build environment. Each environment is a `container`: `build-container-rootfs` for a source build, `bootstrap` for binary validation, `layer1` for the discarded rootfs configuration tooling, `assembly` for an image build. Foreign glbx inputs instead use import proxies (below). |
| `imports/<N>/<path>` | A local **proxy** component (type `file`) for a foreign producer element. It carries a `bom`-typed `externalReference` whose `url` is the BOM-Link to the real element and whose `hashes` pin the producer document, plus `glbx:import:manifest=<N>` and `glbx:import:element=<path>` properties. A nested child or a build input that lives in another document is this proxy. |
| `static-link/<n>/<v>` | A source-by-coordinates entry (type `file`) for a package named in a binary's `Built-Using`/`Static-Built-Using`, flagged `glbx:relationship=static-link` and nested in the emitting `.deb`. |

### Materials described in the consuming document

When a material's origin is local rather than another glbx build, the document
describes it directly:

| Material | What the component identifies |
| --- | --- |
| Upstream orig tarball | A `file` component identified by the archive name and the checksum of the actual `.orig.tar.*` bytes; each supplied component orig is recorded separately. Among the Debian source materials, only a real orig archive is a checksummed tarball — and it is the one class of source input pinned by its own bytes (through `sources.yml`) rather than carried inside the package directory. |
| Debian packaging directory | A source-purpose `file` component with a `vcs` external reference whose Git source locator identifies the repository, commit and repo-relative subdirectory (e.g. `pkgs/openssl/src/debian`). No directory hashes, Git tree IDs or synthetic `.dsc` / `debian.tar.*` artifacts. A native source package kept in Git references its source subdirectory the same way. |
| Build recipe (`build.yml`), configuration, script, certificate or staged file | A `file` component for the actual file glbx consumed. `build.yml` governs the source build, so it is one of the build action's inputs. The packaging directory and its patches are already covered by the Git reference. |
| Lockfile-provided package | Described locally. A binary tool is a `file` component carrying its binary coordinates (PURL) and archive checksum; a static-link declaration naming a source package is a source-by-coordinates entry with the declared source name and version. |
| Package supplied by an artifact `Depends` | Referenced through an import proxy — a chroot tool references the actual glbx binary output; a static-link declaration naming a Debian source references the producer's source-package element when identified — under the import rule below. |

These source inputs are recorded as *evidence*, and are not all addressed the same
way glbx's identity model addresses them. A package directory's bytes —
`build.yml`, the `src/debian` packaging tree, every script and certificate under it
— are folded as a whole into the source build's content identity through the
directory hash, so the document's job is to make the relevant ones individually
visible (the packaging tree by Git reference, `build.yml` and other consumed files
by their own checksum), not to re-pin bytes the identity already covers. The orig
tarball is the exception: it lives outside the package directory and is pinned by
its own hash in `sources.yml`, so its `file` component checksum is the primary
record of those bytes.

The Git repository is selected from `GLBX_SBOM_SOURCE_REPO` when set, else the
current repository's `origin` URL, else the absolute filesystem path of the
repository root; the commit and subdirectory are always recorded alongside it.
Byte checksums use CycloneDX `hashes` with `alg: "SHA-256"`. A Debian PURL carries
package coordinates (e.g. `pkg:deb/debian/autoconf@2.73-2?arch=all`) using the
effective Debian version, the package architecture (including `all`), `arch=source`
for a source package, and the `gardenlinux` vendor for Garden Linux builds.

### How the build action and the containment are recorded

Three mechanisms carry all the structure, each matching what is actually true:

**1. The build action** — its consume/produce facts are the `formulation` workflow's
`inputs` and `outputs`, each a resource reference to a thing's `bom-ref` (or a
BOM-Link to a producer's):

| Fact | Where recorded |
| --- | --- |
| The build consumed the source materials and any producer output supplied by an artifact `Depends` edge. | workflow `input` → source / import proxy |
| The build used the one environment container. | workflow `input` → environment |
| The build recipe (`build.yml` / image recipe) governed the build. | workflow `input` → recipe file |
| The build emitted each named payload, control output and the manifest. | workflow `output` → each output |

**2. Containment / assembly** — modeled by CycloneDX component **nesting**
(`components[]`): the child is *included in* the parent. These are not dependencies.

| Parent **contains** child | What it establishes |
| --- | --- |
| environment → package | Each package present in that build environment (the whole closure, transitive). |
| product → component | The component ships in the product; an installed Debian package represents shipped software at package granularity. |
| Debian package → control file | The package's control stanza is part of it. |
| emitted binary → static-link package | One nested component per distinct package/version named by `Built-Using`/`Static-Built-Using`; also flagged `glbx:relationship=static-link`. |
| rootfs archive → logical filesystem (payload) | The archive expands to / contains that filesystem. |
| source → orig archive / packaging | The logical Debian source contains the orig tarball(s) and the Git packaging reference. |

**3. Byte-copy re-emission** — when binary validation re-emits a source build's
output byte-for-byte, the re-emitted output records the producer element as a
CycloneDX **`pedigree.ancestors`** entry. That is neither a dependency nor
containment: it states "this component derives from / is the same bytes as that one".

glbx emits **no `dependencies`** (`dependsOn`): it does not model Debian runtime
dependencies, only containment and build I/O. A package present in an environment is
*contained in* that environment component; a glbx-built package installed through an
artifact `Depends` edge is referenced through its import proxy; a package supplied by
`build-deps.yml` is a local component. No invocation tracking is involved, and no
Debian `Depends`/`Build-Depends` clause produces anything.

## The source-build graph at a glance

The diagram mirrors the actual `debian-pkg-build` document. Each box is a real
CycloneDX `component` (shown with its bom-ref and `type`); the hexagon is the
`formulation` workflow (the build action). Two edge kinds appear, both naming the
JSON field they come from:

- **solid `components[]`** — CycloneDX component nesting: the child object literally
  sits in the parent's `components[]` array (contains / included-in). Not a dependency.
- **dotted `workflow.inputs/outputs`** — the build action's `inputs`/`outputs`, each
  a `resource.ref` naming a component's bom-ref.

There is no `dependencies` array in the document — glbx models containment and build
I/O, not runtime depends. `{…}` marks a per-instance segment. `tooling-pkg-build` has
the identical shape (only the build type differs).

```mermaid
flowchart TD
    build{{"formulation workflow<br/>bom-ref: artifact-build"}}

    env["component: environment/build-container-rootfs<br/>type: container"]
    tool["component: inputs/deb/{tool}<br/>type: file"]
    buildyml["component: inputs/file/build.yml<br/>type: file"]
    man["component: manifest<br/>type: file"]
    deb["component: outputs/{pkg}.deb<br/>type: file"]
    ctl["component: outputs/control:{pkg}<br/>type: file"]
    sl["component: static-link/{n}/{v}<br/>type: file (purpose=source)"]
    source["component: source<br/>type: file (purpose=source)"]
    orig["component: inputs/file/{orig}<br/>type: file"]
    pkg["component: inputs/git/packaging<br/>type: file (vcs ref)"]
    dep["component: imports/{N}/outputs/{dep}.deb<br/>type: file (BOM-Link proxy)"]

    env -->|"components[]"| tool
    env -->|"components[]"| dep
    deb -->|"components[]"| ctl
    deb -->|"components[]"| sl
    source -->|"components[]"| orig
    source -->|"components[]"| pkg

    build -.->|"workflow.inputs[].resource.ref"| source
    build -.->|"workflow.inputs[].resource.ref"| env
    build -.->|"workflow.inputs[].resource.ref"| buildyml
    build -.->|"workflow.outputs[].resource.ref"| deb
    build -.->|"workflow.outputs[].resource.ref"| ctl
    build -.->|"workflow.outputs[].resource.ref"| man
```

Solid arrows are the literal CycloneDX `components[]` nesting (parent → nested
child); dotted arrows are the `formulation` workflow's `inputs`/`outputs`, each a
`resource.ref` naming a component's bom-ref. `env`, `source`, `outputs/{pkg}.deb`,
`manifest` and `inputs/file/build.yml` are the five top-level `components[]` entries;
everything else is nested one level under them exactly as drawn.

## Cross-document inputs

When one build consumes another's outputs, the consuming document does not
re-describe them. The glbx source build emits `fixture.deb` and `control:fixture`;
binary validation consumes both and re-emits them. For each distinct foreign element
the consumer emits a **local proxy component**, and references it wherever that
element appears — nested as a child, named in the workflow `inputs`, or recorded as a
pedigree ancestor. The proxy records **which producer element it stands for** (a
BOM-Link) and **which document bytes define that element** (the producer document's
hash), in one component.

### The proxy component and its BOM-Link

For each foreign element the consumer references, it adds one `file` component whose
`bom-ref` is `imports/<N>/<path>`. The component's single `bom`-typed
`externalReference` has:

- `url`: the BOM-Link `urn:cdx:<serialNumber-UUID>/1#<bom-ref>`, where the UUID is
  the producer document's `serialNumber` (bare, `urn:uuid:` stripped) and `<bom-ref>`
  is the element path the producer minted. Because the serialNumber is a pure
  function of `(A, N)` and the element path is fixed, the consumer computes this URN
  without reading the producer document.
- `hashes`: the SHA-256 of the producer's *entire* serialized document — the pin
  that makes the reference verifiable offline.

The component also carries `glbx:import:manifest=<N>` (the producer output-manifest
hash, verbatim) and `glbx:import:element=<path>` properties, so the closure walker
recovers the producer hash without inverting the serialNumber fold.

```json
{
  "type": "file",
  "bom-ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/fixture.deb",
  "name": "outputs/fixture.deb",
  "properties": [
    { "name": "glbx:import:manifest", "value": "9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b" },
    { "name": "glbx:import:element", "value": "outputs/fixture.deb" }
  ],
  "externalReferences": [
    {
      "type": "bom",
      "url": "urn:cdx:8a701432-9cce-8d74-9f57-1fef24b96acf/1#outputs/fixture.deb",
      "hashes": [
        { "alg": "SHA-256", "content": "3ae2be983ff5d90b6ff6c8ec4e322056d24526b04623f37ad4eba6387183e49a" }
      ]
    }
  ]
}
```

### Consuming the proxy

The validation build consumes the proxy as a workflow `input`, and the re-emitted
output records the proxy as a `pedigree.ancestors[]` entry (the byte copy):

```json
"formulation": [ { "workflows": [ { "bom-ref": "artifact-build", "taskTypes": ["build"],
  "inputs": [ { "resource": { "ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/fixture.deb" } } ] } ] } ]
```
```json
{
  "type": "file",
  "bom-ref": "outputs/fixture.deb",
  "name": "fixture",
  "pedigree": {
    "ancestors": [
      { "type": "file", "bom-ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/fixture.deb" }
    ]
  }
}
```

(The ancestor shown is abbreviated; the real entry is the full proxy component above,
with its BOM-Link externalReference and `glbx:import:*` properties.)

To follow such a reference offline, a reader reads the BOM-Link's serialNumber,
opens the sibling file whose own `serialNumber` matches (named `<N>.cdx.json`),
checks its bytes against the proxy's pinned `hashes`, and finds the `bom-ref` named
after the `#` in the producer's `components`. Here `8a701432-…` is the source-build
serialNumber and `9e17273f…` its output-manifest hash — which is why the exported
producer file is `9e17273f….cdx.json`, its bytes hash to `3ae2be98…`, and the package
component inside carries the separate `fixture.deb` archive checksum `b03beb…`.

**Unavailable producer.** When the producer's document is not resolvable in this
namespace (pulled from cache without its SBOM map entry, or living only under another
namespace), the proxy and its BOM-Link are still emitted — the URN is a pure function
of `(A, N, path)` — but the `hashes` are omitted and a `glbx:import:unavailable=true`
property is added. The proxy's placement (nested child, workflow input, pedigree
ancestor) is unchanged; only the byte pin is dropped.

The same rule applies to every foreign reference. Every producer document in a
closure uses the root's SBOM namespace, and the closure is discovered by following
the import proxies' `glbx:import:manifest` properties. A Git URL or PURL is a
different kind of reference and not an import. The `dependencies` graph may form
cycles, but the document import graph is **acyclic**, because each consumer pins its
producers' document bytes.

## Mapping artifacts to CycloneDX

The graph and edges above apply to every artifact kind; what differs is which
inputs, tools and outputs each kind contributes. The kinds correspond to the build
actions in [package building](./package-build.md) and
[image assembly](./image-assembly.md).

### Debian source build · `debian-pkg-build`

The build **action** consumes the logical Debian source, the one
`build-container-rootfs` environment, and the `build.yml` recipe as workflow inputs,
and produces each emitted `<bin>.deb`, each `control:<bin>` and the manifest as
workflow outputs. The source contains the orig archive(s) and the Git packaging
reference; each emitted package contains its control stanza.

Every package in the build container comes from the source package's
`build-deps.yml` lockfile (minus any a locally-built dependency overrides), and each
one is recorded the same way: a `file` component under
`inputs/deb/<name>/<version>/<arch>/<sha256>`, carrying the tool's Debian PURL and
the `.deb`'s archive checksum, reached by an
nested under the `environment/build-container-rootfs` component. This covers the whole
closure, transitively — not only the tools a command happened to invoke — so a
compiler toolchain shows up as its constituent packages. For example, `gcc` from
`build-deps.yml` becomes

```json
{
  "type": "file",
  "bom-ref": "inputs/deb/gcc/4%3A16.1.0-3/arm64/67597a51b7b04601ec7c1aa30a50d4aeca9feb80886e3e108c268b539a1adde0",
  "name": "gcc",
  "version": "4:16.1.0-3",
  "purl": "pkg:deb/debian/gcc@4:16.1.0-3?arch=arm64",
  "hashes": [{ "alg": "SHA-256", "content": "67597a51b7b04601ec7c1aa30a50d4aeca9feb80886e3e108c268b539a1adde0" }]
}
```

nested under the `environment/build-container-rootfs` component, as
bom-ref. (The version's Debian epoch `4:` is URL-encoded to `4%3A` in the bom-ref
path segment but kept verbatim in the PURL and `version`.) A tool that is itself
locally built (an entry satisfied by an artifact `Depends` rather than the lockfile)
is not minted here — the container instead nests the producing build’s own
`.deb` output through an import proxy, as the materials table above describes.

For a quilt package the logical Debian source contains the orig archive(s) and the
packaging Git reference. In glbf-staging, OpenSSL's orig archive supplies the upstream
bytes and `pkgs/openssl/src/debian` holds the packaging and patches, with the Git
commit and subdirectory identifying that packaging input.

#### From a control stanza to static-link components

These components are the SBOM's record of a critical fact that nothing else in the
graph captures: a binary that statically embeds code from another source package
inherits that source's vulnerabilities, with no runtime dependency to betray the
link. Go binaries are the standing case — a CVE in a package named only by
`Static-Built-Using` can affect the shipped binary even though that package appears
nowhere in its runtime closure. glbx records the static link as a component nested in
the emitting `.deb`, flagged `glbx:relationship=static-link`.

For each emitted `.deb`, glbx reads **its own final control stanza** and takes the
union of the entries in `Built-Using` and `Static-Built-Using`. Every distinct
declared package and version yields one static-link component nested in that `.deb`;
either field alone suffices, and when both are absent or empty the `.deb` nests no
such component. This is glbx's interpretation of the two Debian fields — it needs no
linker trace, ELF inspection or per-executable evidence. For example, a stanza

```text
Package: example-cli
Built-Using: go-helper (= 1.2)
Static-Built-Using: go-helper (= 1.2), bundled-lib (= 3.0)
```

gives `example-cli.deb` two nested static-link components, `go-helper@1.2` and
`bundled-lib@3.0`; a sibling binary from the same build nests only what its own
stanza warrants. A lockfile-supplied source is a local component; a source supplied
by another glbx build is referenced through a proxy; when only the declaration is
known, its source name and version are recorded locally without guessing a producer.

Debian `Build-Depends` (and its variants), `Depends` and `Pre-Depends` produce
**nothing**. Build inputs come from the artifact `Depends` relation and tools from
actual chroot membership; a Debian dependency clause contributes neither an inferred
runtime dependency nor an extra build prerequisite.

### Binary package validation · `debian-binary-pkg`

The validation build **consumes** proxies for the original source-build package and
its control stanza, plus the artifact inputs used for installability validation,
describing the actual packages selected for the check (permitted lockfile inputs
included). Every package in the validation chroot is nested in the one `bootstrap`
environment, including the essential bootstrap packages drawn from the source build's
lockfile.

New output components are minted under the validation output-manifest hash for the
re-emitted `.deb` and control stanza; both are build outputs. Two byte-copy
dependencies run from the source-build output proxies to the byte-identical
validation outputs; the re-emitted binary's control-derived static-link edges are
attached directly. The installability check adds nothing else. The
output actually supplied is the one referenced — a co-produced sibling can be taken
directly from a completed source build, as with `libssl3t64` and
`openssl-provider-legacy` in staging — and referencing the source-build outputs keeps
the validation documents independent of one another.

```mermaid
flowchart TD
    build{{"formulation workflow<br/>bom-ref: artifact-build"}}
    env["component: environment/bootstrap<br/>type: container"]
    tool["component: inputs/deb/{tool}<br/>type: file"]
    deb["component: outputs/{pkg}.deb<br/>type: file (re-emitted)"]
    ctl["component: outputs/control:{pkg}<br/>type: file (re-emitted)"]
    man["component: manifest<br/>type: file"]
    srcdeb["component: imports/{N}/outputs/{pkg}.deb<br/>type: file (BOM-Link proxy)"]
    srcctl["component: imports/{N}/outputs/control:{pkg}<br/>type: file (BOM-Link proxy)"]

    env -->|"components[]"| tool
    deb -->|"components[]"| ctl
    deb -->|"pedigree.ancestors[]"| srcdeb
    ctl -->|"pedigree.ancestors[]"| srcctl

    build -.->|"workflow.inputs[].resource.ref"| srcdeb
    build -.->|"workflow.inputs[].resource.ref"| srcctl
    build -.->|"workflow.inputs[].resource.ref"| env
    build -.->|"workflow.outputs[].resource.ref"| deb
    build -.->|"workflow.outputs[].resource.ref"| ctl
    build -.->|"workflow.outputs[].resource.ref"| man
```

The re-emitted `outputs/{pkg}.deb` and `outputs/control:{pkg}` each carry the source
build's element as a `pedigree.ancestors[]` entry (the BOM-Link proxy); that is the
byte-copy record. The workflow consumes those same proxies as inputs.

### Image tooling packages · `tooling-pkg-build`

The source-build rules apply to `images.d/tooling/<src>`, using that tooling build's
own inputs and build lock. The tooling build emits its own binary packages and
controls, and an image-assembly document can reference a tool directly from the
tooling build's `outputs/<bin>.deb` element through an import proxy.

### Root filesystem · `rootfs`

A rootfs is assembled through a three-layer overlay, and its two package populations
are described separately because only one of them ships. **Layer 0** (the
locally-built packages) and **Layer 2** (the mutations `dpkg` writes while
configuring) together are the shipped filesystem; **Layer 1** is the lockfile Debian
infrastructure — raw-extracted only so `dpkg` can configure against it, and then left
out of the final image. The build consumes the selected package set from
`rootfs-<label>.yml`, the effective configuration scripts and relevant control
stanzas, and the output is `rootfs.tar.gz`.

The `layer1` environment describes the packages present only to configure the rootfs
— the discarded Layer 1, including selections from `rootfs-deps.yml`. The build
consumes that one environment, which contains each Layer-1 package. The shipped
packages are not an environment: the document records `rootfs.tar.gz → payload`, and
the logical filesystem `payload` contains the validated package elements
actually present in the final filesystem (Layer 0 plus Layer 2) — each referenced
through a proxy to its producing binary-package SBOM — accounting for additions and
removals by the scripts. So a local `dpkg` that the Garden Linux base rootfs ships
appears under `payload` (as a producer-output proxy), while a mirror `dpkg` extracted
only into Layer 1 to drive configuration appears in the `layer1` environment and
never in the shipped set.

```mermaid
flowchart TD
    build{{"formulation workflow<br/>bom-ref: artifact-build"}}
    tar["component: outputs/rootfs.tar.gz<br/>type: file"]
    payload["component: payload<br/>type: file (purpose=filesystemImage)"]
    ship["component: imports/{N}/outputs/{pkg}.deb<br/>type: file (BOM-Link proxy; shipped Layer 0+2)"]
    env["component: environment/layer1<br/>type: container (discarded Layer 1)"]
    tool["component: inputs/deb/{tool}<br/>type: file"]
    man["component: manifest<br/>type: file"]

    tar -->|"components[]"| payload
    payload -->|"components[]"| ship
    env -->|"components[]"| tool

    build -.->|"workflow.outputs[].resource.ref"| tar
    build -.->|"workflow.outputs[].resource.ref"| man
    build -.->|"workflow.inputs[].resource.ref"| ship
    build -.->|"workflow.inputs[].resource.ref"| env
```

### Assembled image · `image`

The build **consumes** the rootfs payload proxy and each image output supplied to the
recipe; the image recipe (`build` script and `conf.yml`) is a build input, and
literal inputs are recorded as `file` components. Its `assembly` environment
contains the effective mirror tools and locally built helpers populated into the
assembly container. Its output is named `image`. Product "contains" relations
(`dependencies`) are used only for content the recipe carries into the delivered
image.

- **Disk image.** When the disk carries the base filesystem across its partitions,
  its image file contains the rootfs producer’s logical `payload` proxy, and also
  the exact initrd image output copied onto the ESP. The assembly container
  contains the locally built `mkfat32`, patched `e2fsprogs` and `mv-data` packages
  (through proxies to their producing tooling builds), whose own imports reveal how
  they were built.
- **Pruned initrd.** The cpio recipe consumes a rootfs, removes files and the dpkg
  database, and prunes modules; the rootfs is a build input and a "contains" relation
  is asserted only for components evidenced in the final initrd. The same principle
  holds for any recipe that discards or transforms its inputs.

```mermaid
flowchart TD
    build{{"formulation workflow<br/>bom-ref: artifact-build"}}
    img["component: outputs/image<br/>type: file"]
    rootfs["component: imports/{R}/payload<br/>type: file (BOM-Link proxy; rootfs payload R)"]
    inc["component: imports/{I}/outputs/image<br/>type: file (BOM-Link proxy; included image I)"]
    recipe["component: inputs/file/recipe<br/>type: file (build script / conf.yml)"]
    val["component: inputs/value/{label}<br/>type: file (literal input)"]
    env["component: environment/assembly<br/>type: container"]
    tool["component: inputs/deb/{tool}<br/>type: file (pinned tool)"]
    ltool["component: imports/{T}/outputs/{tool}.deb<br/>type: file (BOM-Link proxy; tooling build T)"]
    man["component: manifest<br/>type: file"]

    img -->|"components[]"| rootfs
    img -->|"components[]"| inc
    env -->|"components[]"| tool
    env -->|"components[]"| ltool

    build -.->|"workflow.outputs[].resource.ref"| img
    build -.->|"workflow.outputs[].resource.ref"| man
    build -.->|"workflow.inputs[].resource.ref"| rootfs
    build -.->|"workflow.inputs[].resource.ref"| inc
    build -.->|"workflow.inputs[].resource.ref"| recipe
    build -.->|"workflow.inputs[].resource.ref"| val
    build -.->|"workflow.inputs[].resource.ref"| env
```

## Object store storage and lookup

A serialized CycloneDX document is an ordinary [object-store](./object-store.md)
blob, and a **map entry** from the SBOM map key `K(A,M)` to the document checksum `D`
records where it lives. That key is folded, by the usual glbx hash-fold convention,
from the dedicated SBOM seed, the SBOM namespace and the output-manifest hash. The
name `<M>.cdx.json` belongs to the exported file; local glbx consumers use the
object-store interface, which treats the CycloneDX bytes as an opaque blob like any
other.

Because the key folds in the namespace, one output manifest reproduced both locally
and in CI carries the same `M` but two independent SBOM map entries: the entry for
`(localhost,M)` can already exist when a developer asks for `(gardenlinux.io,M)`, the
configured pull-through store resolves the CI entry independently, and both documents
coexist locally.

The first valid SBOM map entry for a given namespace and output manifest establishes
the canonical CycloneDX bytes. A reproducible rebuild — including a candidate
differing only in its creation timestamp — reuses those bytes, and concurrent writers
converge on the established document, which consumers pin by checksum. Inconsistent
material evidence or damaged content is reported, and the established entry preserved;
retaining an SBOM also retains its imported documents, across local cleanup and later
pull-through reads.

The dedicated seed scopes only the SBOM map key. Rotating it gives the same namespace
and output manifest a fresh key, so documents stored under a prior seed and those
under the current one never collide, and a request under a key that finds nothing is
exactly the ordinary missing-SBOM case. The BOM serialNumbers and the OCI tag
`sbom-<M>` do not include the seed.

## OCI layout and publication

glbx publishes the same CycloneDX bytes in two forms for two readers. A glbx consumer
uses the **ordinary object-store representation in OCI** to fetch one document; an
ORAS consumer uses an **OCI closure manifest** to fetch the whole CycloneDX closure
in one pull. Both forms reference the same OCI blobs. The underlying OCI conventions
are those of the [remote cache](./remote-cache.md).

### Objects in the target OCI repository

For a requested output-manifest hash `M`, let `N` range over `M` and every producer
hash reached by imports, and let `D_N` be the document checksum for `N` in the
selected SBOM namespace `A`.

| OCI object or tag | What the registry stores or resolves |
| --- | --- |
| **Blob** at `sha256:<D_N>` | The raw, uncompressed CycloneDX document bytes for `N`. The local counterpart is the object-store blob with content hash `D_N`. |
| **Tag** `blob-<D_N>` | The ordinary glbx **single-layer wrapper manifest** whose layer descriptor references the CycloneDX content blob — the same wrapper format as for any object-store blob. |
| **Tag** `map-<K(A,N)>` | The **same** single-layer wrapper manifest as `blob-<D_N>` (the two tags resolve to one manifest digest). This is the OCI form of the named SBOM map entry. |
| **Tag** `sbom-<M>` | A separate **closure manifest** for the requested result, whose layer descriptors reference the CycloneDX content blobs for the entire closure directly. One such tag per requested `M`, including a result with no imports. |

The closure manifest is an OCI image manifest (`schemaVersion: 2`, media type
`application/vnd.oci.image.manifest.v1+json`) with glbx artifact type
`application/vnd.gardenlinux.glbx.sbom-closure` and the standard empty config
(`application/vnd.oci.empty.v1+json`, content `{}`). The root document is first,
followed by one layer per distinct imported document in output-manifest-hash order;
each layer descriptor has media type `application/vnd.cyclonedx+json`, the digest and
size of the exact bytes, and `org.opencontainers.image.title: "<N>.cdx.json"`. The
flat filenames let a reader resolve each BOM-Link to the sibling file whose
`serialNumber` matches.

The closure manifest adds only its own manifest bytes per result; its layer
descriptors reuse the blobs the single-layer wrappers already reference. An optional
release alias is another tag onto the same closure manifest, and release aliases
never enter serialNumbers or content.

### What an ORAS user sees

Given the output-manifest hash `M`, the following pulls the root and every imported
file; `oras resolve` on the same tag would return the closure manifest digest.

```sh
repo=ghcr.io/gardenlinux/glbf-staging/objstore
oras pull -o sboms "${repo}:sbom-${M}"
jq '{serialNumber, build: .formulation[0].workflows[0].uid, deps: (.dependencies | length)}' \
  "sboms/${M}.cdx.json"
```

For the [worked example](#worked-example--debian-source-build-and-binary-validation),
the first layer descriptor names the validation file and the second the source-build
file; the filename stems are output-manifest hashes and the layer digests are the
document checksums.

```json
{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.manifest.v1+json",
  "config": {
    "mediaType": "application/vnd.oci.empty.v1+json",
    "digest": "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
    "size": 2
  },
  "artifactType": "application/vnd.gardenlinux.glbx.sbom-closure",
  "layers": [
    {
      "mediaType": "application/vnd.cyclonedx+json",
      "digest": "sha256:9143b1c3fef0d3e6dc0ccdaadee8bd911359790df6ff1bf58fd942e8bdf3050a",
      "size": 6625,
      "annotations": {
        "org.opencontainers.image.title": "f1bdd8c5ddff3198ba7169164515d21614300576ca7088184cdb56efb1dcf69c.cdx.json"
      }
    },
    {
      "mediaType": "application/vnd.cyclonedx+json",
      "digest": "sha256:3ae2be983ff5d90b6ff6c8ec4e322056d24526b04623f37ad4eba6387183e49a",
      "size": 5930,
      "annotations": {
        "org.opencontainers.image.title": "9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b.cdx.json"
      }
    }
  ]
}
```

(The layer `size` values are the exact byte lengths of the two serialized
documents as glbx stores them — the pretty-printed JSON whose SHA-256 is the blob
hash — so they are reproducible for this fixture but will differ for any other
content.)

### Publish modes

Publishing artifact results includes SBOM publication by default; ordinary artifact
publication still handles payloads, output manifests and graph aliases as
[described for distributed builds](./distributed-builds.md). SBOM publication is also
detachable: it takes a set of output-manifest hashes and an SBOM namespace, and can
run on another machine that reaches the configured pull-through store.

| Entry point | Which closures are published |
| --- | --- |
| Publish a graph | One closure per selected output-manifest hash. Ordinary input blobs, payloads and logs do not each become SBOM roots. |
| Publish a target | The closure rooted at the selected target's output-manifest hash. |
| Publish `--manifest M` | The closure for precisely that output-manifest hash, including a retained divergent rebuild; the existing graph-identity-alias behaviour is preserved. |
| Deferred `--aliases-to` / `--aliases-from` | Before the build runner disappears, the CycloneDX documents are made discoverable through their SBOM map entries in OCI. The later publisher recovers the intended output-manifest hashes and namespace without a checkout, publishes the closures, and respects the existing reproducibility gate on graph aliases. Log aliases never select an SBOM root; ambiguous roots or conflicting namespace selections are reported. |

For each requested result, glbx follows every import through the pull-through store —
including producer documents held only in the remote OCI repository — verifying each
producer's pinned checksum and referenced element, and ensures the blobs and ordinary
wrapper tags exist for every member before exposing the closure tag. A missing
document, a conflicting producer checksum or an unresolved reference makes a closure
incomplete; repeating a successful publication preserves the existing closure.

The public tag `sbom-<M>` has no namespace component: Garden Linux CI owns it in its
publication repository and uses the `gardenlinux.io` namespace, while normal local
builds and object-store reads use their object-store keys. Only explicit publication
creates the closure tag. If another namespace claims an existing closure tag, or a
parent pins different bytes than those established at the destination, the conflict is
reported and the existing tag and object-store bindings preserved.

## Why byte-identical outputs still get distinct SBOMs

Keying one CycloneDX document per *output-manifest hash* only works because an output
manifest already distinguishes builds that happen to emit the same bytes. A source
build can emit exactly `fixture.deb` and `control:fixture`, and binary validation can
re-emit those two files byte for byte; if a manifest named only its payload and
control outputs, the two builds would share one output-manifest hash — hence one
serialNumber and one SBOM address — even though one compiled the package and the
other merely checked it. Changing a build input while producing identical payloads
would create the same collision.

glbx avoids this at the manifest layer: every output manifest also names a reserved
`.glbx-provenance` output whose deterministic bytes fold in the build's full target
key and graph identity, so distinct build histories produce distinct output-manifest
hashes even when every payload is identical. The mechanism, and its bounds, are part
of the output manifest itself —
[the artifact model](./artifact-model.md#the-output-manifest) introduces it and
[the engine implementation](../impl/engine.md#the-provenance-output-and-manifest-uniqueness)
gives the exact bytes. From the SBOM's side the consequences are simply that:

- two builds that differ in target, graph identity or output bytes get different
  output-manifest hashes, hence different serialNumbers, OCI tags and SBOM addresses;
- a reproducible rebuild with the same target, identity and outputs reuses the
  established document, since the SBOM namespace and build-run timestamp are
  independent of the output manifest;
- the `.glbx-provenance` entry is carried by the generic object-store operations but
  excluded from the payloads of Debian packages, root filesystems and images, so a
  downloaded CycloneDX closure contains only CycloneDX documents.

Where the graph identity cannot distinguish two builds that still emit identical files
— the bound stated for the manifest — glbx reports the provenance discrepancy rather
than overwriting an established document. A future incompatible SBOM change that needs
a different public identity for an already-established result gives that result a new
output-manifest hash.

## Worked example · Debian source build and binary validation

A Debian source package named `fixture` produces one architecture-independent
`fixture.deb` and its `control:fixture` stanza on an `amd64` target. Its upstream
input is `fixture_1.orig.tar.xz` and its Debian packaging input is a Git reference to
`pkgs/fixture/src/debian`. A second target checks installability and re-emits both
outputs. Both documents use namespace `gardenlinux.io` and one example build-container
tool, `dpkg`. `fixture.deb` declares `Static-Built-Using: go-helper (= 1.2)`, so it
carries one static-link component. The two documents below were generated by the real
writers under namespace `localhost` (so their serialNumbers and the output-manifest
hashes are the actual values glbx produces for this fixture); the package data,
versions and the orig/control/dpkg hashes are synthetic.

### Follow the package

Below, the source build's output-manifest hash begins `9e17273f…` (serialNumber
`8a701432-…`) and the validation build's begins `f1bdd8c5…` (serialNumber
`9f1120bd-…`).

| In this SBOM | Follow these entries | What the reader learns |
| --- | --- | --- |
| Source build | The workflow consumes `source` (`inputs`); `source` nests the orig archive and the packaging reference in its `components[]`. | The orig `file` component pins the orig archive bytes; the packaging `file` component identifies the Git repository, commit and subdirectory by a `vcs` externalReference. |
| Source build | The workflow consumes `environment/build-container-rootfs`; that container nests `inputs/deb/dpkg/…` in its `components[]`. | Every `build-deps.yml` package is a component nested in the container. |
| Source build | The workflow produces `outputs/fixture.deb` (`outputs`); that `.deb` nests `outputs/control%3Afixture` and `static-link/go-helper/1.2` (flagged `glbx:relationship=static-link`). | The delivered archive, its control stanza and the statically-linked source are identifiable, each with its own checksum/coordinates. |
| Binary validation | The workflow consumes `imports/9e17273f…/outputs/fixture.deb` and `imports/9e17273f…/outputs/control%3Afixture`. | Both are proxy components whose `bom` externalReference carries the BOM-Link to the source build and pins its document bytes. |
| Binary validation | The workflow consumes `environment/bootstrap`, which nests `inputs/deb/…`. | The validation build records its own bootstrap container the same way. |
| Binary validation | `outputs/fixture.deb` carries the source proxy in `pedigree.ancestors` (likewise the control stanza). | Matching checksums establish which bytes glbx re-emitted; the pedigree ancestor is the producer's original element. |

### Identify the bytes behind each checksum

| SHA-256 in the example | Bytes identified | Where it appears |
| --- | --- | --- |
| `9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b` | Output manifest for the source build | Source-build `manifest` component, exported source-build filename, and the `glbx:import:manifest` property of the validation proxies. |
| `f1bdd8c5ddff3198ba7169164515d21614300576ca7088184cdb56efb1dcf69c` | Output manifest for binary validation | Validation `manifest` component, exported validation filename, and public OCI tag suffix. |
| `3ae2be983ff5d90b6ff6c8ec4e322056d24526b04623f37ad4eba6387183e49a` | Entire serialized source-build document | Each validation proxy's `bom` external-reference `hashes`, object-store blob hash, and source CycloneDX content OCI blob digest. |
| `9143b1c3fef0d3e6dc0ccdaadee8bd911359790df6ff1bf58fd942e8bdf3050a` | Entire serialized validation document | Object-store blob hash and root CycloneDX content OCI blob digest in the closure manifest. |
| `b03beb0bd17807c4cc3a8816f2a257f02667f60cc5bb7660897ebc96b5fd00f5` | Complete `fixture.deb` archive | Both output manifests and both CycloneDX package components. |
| `4a766d343f5ca89e44c6779b472fd7876dd1d2f6ee0bba4f4cc06bcb2f4472c4` | Complete Debian control stanza | Both output manifests and both CycloneDX control-file components. |

The two serialNumbers are `urn:uuid:8a701432-9cce-8d74-9f57-1fef24b96acf` (source)
and `urn:uuid:9f1120bd-85dd-8b33-8346-cb2a4fb56ce8` (validation); each is a
deterministic fold of `(localhost, M)`.

### Source-build CycloneDX document

The exported file is
`9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b.cdx.json`. The
build action is the `formulation` workflow; its `inputs`/`outputs` list the consumed
and produced things, and the `dependencies` carry the thing→thing relations.

```json
{
  "bomFormat": "CycloneDX",
  "components": [
    {
      "bom-ref": "environment/build-container-rootfs",
      "components": [
        {
          "bom-ref": "inputs/deb/dpkg/1.22.11/amd64/0594c5e1faec4f247128e88e48cefaebc813c0db315a1d084ac20ccf4bf8f046",
          "hashes": [
            {
              "alg": "SHA-256",
              "content": "0594c5e1faec4f247128e88e48cefaebc813c0db315a1d084ac20ccf4bf8f046"
            }
          ],
          "name": "dpkg",
          "purl": "pkg:deb/debian/dpkg@1.22.11?arch=amd64",
          "type": "file",
          "version": "1.22.11"
        }
      ],
      "name": "build container rootfs",
      "properties": [
        {
          "name": "glbx:purpose",
          "value": "container"
        }
      ],
      "type": "container"
    },
    {
      "bom-ref": "inputs/file/pkgs%2Ffixture%2Fbuild.yml/df43b111dc89c0ec734b94c761b901f0134f8361d510cf90991d22c0badac6fa",
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "df43b111dc89c0ec734b94c761b901f0134f8361d510cf90991d22c0badac6fa"
        }
      ],
      "name": "pkgs/fixture/build.yml",
      "type": "file"
    },
    {
      "bom-ref": "manifest",
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b"
        }
      ],
      "name": "glbx output manifest",
      "properties": [
        {
          "name": "glbx:purpose",
          "value": "manifest"
        }
      ],
      "type": "file"
    },
    {
      "bom-ref": "outputs/fixture.deb",
      "components": [
        {
          "bom-ref": "outputs/control%3Afixture",
          "hashes": [
            {
              "alg": "SHA-256",
              "content": "4a766d343f5ca89e44c6779b472fd7876dd1d2f6ee0bba4f4cc06bcb2f4472c4"
            }
          ],
          "name": "control:fixture",
          "type": "file"
        },
        {
          "bom-ref": "static-link/go-helper/1.2",
          "name": "go-helper",
          "properties": [
            {
              "name": "glbx:purpose",
              "value": "source"
            },
            {
              "name": "glbx:relationship",
              "value": "static-link"
            }
          ],
          "purl": "pkg:deb/debian/go-helper@1.2?arch=source",
          "type": "file",
          "version": "1.2"
        }
      ],
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "b03beb0bd17807c4cc3a8816f2a257f02667f60cc5bb7660897ebc96b5fd00f5"
        }
      ],
      "name": "fixture",
      "purl": "pkg:deb/gardenlinux/fixture@1?arch=all",
      "type": "file",
      "version": "1"
    },
    {
      "bom-ref": "source",
      "components": [
        {
          "bom-ref": "inputs/file/fixture_1.orig.tar.xz/bca208062fe3df8d9852f3747a7463c7c28f3369155dc8453d3aa7672b9d4ada",
          "hashes": [
            {
              "alg": "SHA-256",
              "content": "bca208062fe3df8d9852f3747a7463c7c28f3369155dc8453d3aa7672b9d4ada"
            }
          ],
          "name": "fixture_1.orig.tar.xz",
          "type": "file"
        },
        {
          "bom-ref": "inputs/git/packaging",
          "externalReferences": [
            {
              "type": "vcs",
              "url": "git+https://git.example.org/gardenlinux/recipes.git@dc71e66c1e15c041e594844d0e3f546c5b08ac53#pkgs/fixture/src/debian"
            }
          ],
          "name": "pkgs/fixture/src/debian",
          "properties": [
            {
              "name": "glbx:purpose",
              "value": "source"
            }
          ],
          "type": "file"
        }
      ],
      "name": "fixture",
      "properties": [
        {
          "name": "glbx:purpose",
          "value": "source"
        }
      ],
      "purl": "pkg:deb/gardenlinux/fixture@0.0-0+gl~00000000?arch=source",
      "type": "file",
      "version": "0.0-0+gl~00000000"
    }
  ],
  "formulation": [
    {
      "bom-ref": "formula/artifact-build",
      "workflows": [
        {
          "bom-ref": "artifact-build",
          "inputs": [
            {
              "resource": {
                "ref": "environment/build-container-rootfs"
              }
            },
            {
              "resource": {
                "ref": "inputs/file/pkgs%2Ffixture%2Fbuild.yml/df43b111dc89c0ec734b94c761b901f0134f8361d510cf90991d22c0badac6fa"
              }
            },
            {
              "resource": {
                "ref": "source"
              }
            }
          ],
          "name": "debian-pkg-build:fixture:amd64",
          "outputs": [
            {
              "resource": {
                "ref": "manifest"
              }
            },
            {
              "resource": {
                "ref": "outputs/control%3Afixture"
              }
            },
            {
              "resource": {
                "ref": "outputs/fixture.deb"
              }
            }
          ],
          "properties": [
            {
              "name": "glbx:build:type",
              "value": "debian-pkg-build"
            },
            {
              "name": "glbx:build:arch",
              "value": "amd64"
            },
            {
              "name": "glbx:build:typeUri",
              "value": "urn:glbx:gardenlinux.io/glbx/build-types/debian-pkg-build"
            }
          ],
          "taskTypes": [
            "build"
          ],
          "uid": "debian-pkg-build:fixture:amd64"
        }
      ]
    }
  ],
  "metadata": {
    "properties": [
      {
        "name": "glbx:sbom:type",
        "value": "build"
      }
    ],
    "timestamp": "1970-01-01T00:00:00Z",
    "tools": {
      "components": [
        {
          "name": "glbx",
          "type": "application"
        }
      ]
    }
  },
  "serialNumber": "urn:uuid:8a701432-9cce-8d74-9f57-1fef24b96acf",
  "specVersion": "1.6"
}
```

### Binary-validation CycloneDX document

The exported file is
`f1bdd8c5ddff3198ba7169164515d21614300576ca7088184cdb56efb1dcf69c.cdx.json`. Its two
import proxies carry BOM-Links to the source build (serialNumber
`8a701432-…`) and pin its document bytes (`3ae2be98…`); the re-emitted outputs carry
those proxies as `pedigree.ancestors`.

```json
{
  "bomFormat": "CycloneDX",
  "components": [
    {
      "bom-ref": "environment/bootstrap",
      "components": [
        {
          "bom-ref": "inputs/deb/dpkg/1.22.11/amd64/0594c5e1faec4f247128e88e48cefaebc813c0db315a1d084ac20ccf4bf8f046",
          "hashes": [
            {
              "alg": "SHA-256",
              "content": "0594c5e1faec4f247128e88e48cefaebc813c0db315a1d084ac20ccf4bf8f046"
            }
          ],
          "name": "dpkg",
          "purl": "pkg:deb/debian/dpkg@1.22.11?arch=amd64",
          "type": "file",
          "version": "1.22.11"
        }
      ],
      "name": "bootstrap environment",
      "properties": [
        {
          "name": "glbx:purpose",
          "value": "container"
        }
      ],
      "type": "container"
    },
    {
      "bom-ref": "manifest",
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "f1bdd8c5ddff3198ba7169164515d21614300576ca7088184cdb56efb1dcf69c"
        }
      ],
      "name": "glbx output manifest",
      "properties": [
        {
          "name": "glbx:purpose",
          "value": "manifest"
        }
      ],
      "type": "file"
    },
    {
      "bom-ref": "outputs/fixture.deb",
      "components": [
        {
          "bom-ref": "outputs/control%3Afixture",
          "hashes": [
            {
              "alg": "SHA-256",
              "content": "4a766d343f5ca89e44c6779b472fd7876dd1d2f6ee0bba4f4cc06bcb2f4472c4"
            }
          ],
          "name": "control:fixture",
          "pedigree": {
            "ancestors": [
              {
                "bom-ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/control%3Afixture",
                "externalReferences": [
                  {
                    "hashes": [
                      {
                        "alg": "SHA-256",
                        "content": "3ae2be983ff5d90b6ff6c8ec4e322056d24526b04623f37ad4eba6387183e49a"
                      }
                    ],
                    "type": "bom",
                    "url": "urn:cdx:8a701432-9cce-8d74-9f57-1fef24b96acf/1#outputs/control%3Afixture"
                  }
                ],
                "name": "outputs/control%3Afixture",
                "properties": [
                  {
                    "name": "glbx:import:manifest",
                    "value": "9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b"
                  },
                  {
                    "name": "glbx:import:element",
                    "value": "outputs/control%3Afixture"
                  }
                ],
                "type": "file"
              }
            ]
          },
          "type": "file"
        },
        {
          "bom-ref": "static-link/go-helper/1.2",
          "name": "go-helper",
          "properties": [
            {
              "name": "glbx:purpose",
              "value": "source"
            },
            {
              "name": "glbx:relationship",
              "value": "static-link"
            }
          ],
          "purl": "pkg:deb/debian/go-helper@1.2?arch=source",
          "type": "file",
          "version": "1.2"
        }
      ],
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "b03beb0bd17807c4cc3a8816f2a257f02667f60cc5bb7660897ebc96b5fd00f5"
        }
      ],
      "name": "fixture",
      "pedigree": {
        "ancestors": [
          {
            "bom-ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/fixture.deb",
            "externalReferences": [
              {
                "hashes": [
                  {
                    "alg": "SHA-256",
                    "content": "3ae2be983ff5d90b6ff6c8ec4e322056d24526b04623f37ad4eba6387183e49a"
                  }
                ],
                "type": "bom",
                "url": "urn:cdx:8a701432-9cce-8d74-9f57-1fef24b96acf/1#outputs/fixture.deb"
              }
            ],
            "name": "outputs/fixture.deb",
            "properties": [
              {
                "name": "glbx:import:manifest",
                "value": "9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b"
              },
              {
                "name": "glbx:import:element",
                "value": "outputs/fixture.deb"
              }
            ],
            "type": "file"
          }
        ]
      },
      "purl": "pkg:deb/gardenlinux/fixture@1?arch=all",
      "type": "file",
      "version": "1"
    }
  ],
  "formulation": [
    {
      "bom-ref": "formula/artifact-build",
      "workflows": [
        {
          "bom-ref": "artifact-build",
          "inputs": [
            {
              "resource": {
                "ref": "environment/bootstrap"
              }
            },
            {
              "resource": {
                "ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/control%3Afixture"
              }
            },
            {
              "resource": {
                "ref": "imports/9e17273f037649fa21939710d801471f31bddb72a271ec69045231e6672bf08b/outputs/fixture.deb"
              }
            }
          ],
          "name": "debian-binary-pkg:fixture:fixture:amd64",
          "outputs": [
            {
              "resource": {
                "ref": "manifest"
              }
            },
            {
              "resource": {
                "ref": "outputs/control%3Afixture"
              }
            },
            {
              "resource": {
                "ref": "outputs/fixture.deb"
              }
            }
          ],
          "properties": [
            {
              "name": "glbx:build:type",
              "value": "debian-binary-pkg"
            },
            {
              "name": "glbx:build:arch",
              "value": "amd64"
            },
            {
              "name": "glbx:build:typeUri",
              "value": "urn:glbx:gardenlinux.io/glbx/build-types/debian-binary-pkg"
            }
          ],
          "taskTypes": [
            "build"
          ],
          "uid": "debian-binary-pkg:fixture:fixture:amd64"
        }
      ]
    }
  ],
  "metadata": {
    "properties": [
      {
        "name": "glbx:sbom:type",
        "value": "build"
      }
    ],
    "timestamp": "1970-01-01T00:00:00Z",
    "tools": {
      "components": [
        {
          "name": "glbx",
          "type": "application"
        }
      ]
    }
  },
  "serialNumber": "urn:uuid:9f1120bd-85dd-8b33-8346-cb2a4fb56ce8",
  "specVersion": "1.6"
}
```

## See also

- How the generator is built — the helper library, the per-kind writers, and the
  identity invariant behind cross-document references:
  [SBOM generation](../impl/sbom.md).
- The output manifest these documents are keyed on, and the reserved
  `.glbx-provenance` output that keeps distinct builds distinctly addressed:
  [the artifact model](./artifact-model.md#the-output-manifest) and
  [the engine implementation](../impl/engine.md#the-provenance-output-and-manifest-uniqueness).
- The object store that holds each serialized document as a blob and each SBOM map
  entry: [object-store.md](./object-store.md).
- The OCI tag and wrapper-manifest conventions the SBOM OCI layout builds on:
  [remote-cache.md](./remote-cache.md).
- The publish step SBOM publication rides on, and the graph export it reuses:
  [distributed-builds.md](./distributed-builds.md).
- The artifact kinds whose builds each document describes:
  [package-build.md](./package-build.md) and
  [image-assembly.md](./image-assembly.md).

## References

- CycloneDX 1.6:
  [JSON schema](https://cyclonedx.org/docs/1.6/json/),
  [specification](https://github.com/CycloneDX/specification/tree/1.6),
  [BOM-Link](https://cyclonedx.org/capabilities/bomlink/),
  [use cases](https://cyclonedx.org/use-cases/).
- Debian package metadata:
  [deb-control(5)](https://manpages.debian.org/unstable/dpkg-dev/deb-control.5.en.html),
  [Debian PURL type](https://github.com/package-url/purl-spec/blob/main/types/deb-definition.json).
- Distribution:
  [OCI 1.1 image manifest](https://github.com/opencontainers/image-spec/blob/v1.1.1/manifest.md),
  [OCI annotations](https://github.com/opencontainers/image-spec/blob/v1.1.1/annotations.md),
  [ORAS pull](https://oras.land/docs/commands/oras_pull/),
  [CycloneDX JSON media type](https://www.iana.org/assignments/media-types/application/vnd.cyclonedx+json).
