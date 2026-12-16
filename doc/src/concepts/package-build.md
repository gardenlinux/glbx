# Package Build

This document describes how one source package is turned into the binary
`.deb`s that downstream artifacts consume. It builds on
[source-lineage.md](./source-lineage.md): the source — a `debian/` tree plus the
orig archive(s) pinned in `sources.yml`, or a native tree committed whole — is
assumed already present on the branch being built. What follows is everything
*between* having that source and having validated, downstream-usable binaries:
how the build-time tooling is pinned, how the build itself runs, and how its
outputs are shaped into graph artifacts.

## Where a build's inputs come from

The `.deb`s that go into a build come from two sources, and the whole design
turns on keeping them apart:

- **External tooling** — `.deb`s fetched from Debian: compilers, `debhelper`,
  and the like, together with their transitive dependencies. These are used only
  while compiling and end up in no shipped image, so it is acceptable to take
  them from a third party rather than build them ourselves.
- **Locally built binaries** — the outputs of our own source builds. One build's
  outputs routinely become another build's inputs, and everything that ships
  must, all the way down, trace back to these.

This split is about *provenance* — where a `.deb` comes from — not about *when*
it is used. External tooling is always a build-time input. But a locally built
binary can serve either role: it may be a build-time input to another source
build (for the cases where building against our own copy is required), and it is
the input a downstream artifact depends on at runtime. The per-binary validation
stage described below in particular draws nearly all of its inputs from our own
builds.

This is the system's load-bearing distinction, and it is worth stating as a rule
about what may ship. **Build-time tooling** need not be built from source: it is an
external input, pinned by content hash, fine to take from Debian, and it ends up in
no image. **Output binaries** — everything a shipped image consumes — must,
transitively, be buildable from sources under control. The two populations must not
be confused, and the per-binary validation stage below is the gate that keeps them
apart: a binary we actually ship must have a runtime closure that resolves entirely
to other locally built binaries, so what reaches an image is exactly what was built
from controlled sources.

What has to be pinned is the external slice. A locally built input is already
fully determined — its content hash rolls up from its own source and inputs, so
the artifact graph pins it by construction. An external `.deb` has no such
anchor on its own: Debian's archive moves, so the same request on a different
day can yield different bytes. Taking tooling from a third party is fine, but
only if it is done *reproducibly* — every external input pinned to exact bytes.
That pinning is `build-deps.yml`.

The source lineage already fixes the first stage of reproducibility: the exact
upstream source. This document fixes the second: the exact external tooling, and
the way the build consumes it alongside locally built inputs.

## Pinning external tooling: `build-deps.yml`

A source package's external build-time inputs are pinned in a
**`build-deps.yml`** that lives next to the package on the integration branch —
not on the pristine lineage, since the pin is a resolution against a moving
archive at a moment in time, not part of upstream source (see
[source-lineage.md](./source-lineage.md) and
[the architecture chapter](./architecture.md)). The pin is **per package**: each
package locks its own tooling, so bumping a tool one package needs does not
force every other package to rebuild.

`build-deps.yml` records only the external `.deb`s — the ones that would
otherwise be resolved against a moving Debian archive. Locally built inputs are
not listed here; they come from the artifact graph, already pinned by their own
content-derived identity. The file is explicit YAML, listing each external
package by name and exact Debian version, and for each one an array of concrete
file objects — one per architecture variant — each carrying the file's content
hash and an ordered list of URLs to fetch it from on a cache miss:

```yaml
build_deps:
  - name: gcc-14
    version: "14.2.0-3"
    files:
      - arch: amd64
        sha256: <exact-deb-sha256>
        urls:
          - <debian-archive-url>
          - <debian-snapshot-url>
      - arch: arm64
        sha256: <different-exact-deb-sha256>
        urls:
          - <debian-archive-url>
          - <debian-snapshot-url>
  - name: debhelper
    version: "13.20"
    files:
      - arch: all
        sha256: <exact-deb-sha256>
        urls:
          - <debian-archive-url>
          - <debian-snapshot-url>
```

`arch` is either a concrete Debian architecture (`amd64`, `arm64`, …) or `all`
for an architecture-independent `.deb`. A tool entry carries one file per concrete
architecture the lockfile has been generated for, **or** a single `all` file when
the `.deb` is architecture-independent — never a mix. So a lockfile can pin more
than one target architecture at once: each tool simply lists an `amd64` file and
an `arm64` file side by side (as `gcc-14` does above), while an `all` tool like
`debhelper` carries the one file that serves every architecture. A single lock run
resolves every requested architecture together and writes all their files at once,
as described under [Generating the lock](#generating-the-lock).

As with `sources.yml`, the hash is the identity and the URLs are only how a
builder *obtains* the bytes when the object store does not already hold them;
bytes that do not match the hash are rejected, and in normal operation the URLs
are never touched because the object store already has every pinned file. The
URL ordering follows the same convention: the live Debian archive first, a
snapshot URL as the durable cold-start fallback.

### Generating the lock

A developer regenerates a package's `build-deps.yml` with `glbx lockfile
pkg:<name>`. The `pkg:` form dispatches on the package's declared **`pkg_type`**
(see [`build.yml`](#declaring-dependencies-buildyml)): for an ordinary package
(`pkg_type: debian`) the generator reads the package's `debian/control`,
resolves the build-dependency closure against the archive, fetches every `.deb`,
and writes the pins. The image configuration-tooling lock (`rootfs-deps.yml`) is
generated the same way with the zero-argument `glbx lockfile rootfs`. A developer
uses the same command regardless of a package's internal needs; the `pkg_type`
selects the right generator behind the scenes.

Some packages carry a `debian/control` that is itself a generated artifact —
produced from templates and a defines file by the packaging's own tooling, and
stale with respect to any edit a developer makes to those templates. Such a
package sets `pkg_type: debian-kernel`, and its generator regenerates
`debian/control` before locking: it stands up a throwaway container from the
Essential set plus the `gen_control_pkgs` the package declares, runs the
packaging's control-generation target inside it, copies the fresh control back
into the source tree, and then resolves and writes the lock from that. The
developer never runs the packaging's tooling by hand; `glbx lockfile pkg:<name>`
remains the whole interface.

#### One run locks every architecture, wholesale

A single `glbx lockfile` invocation resolves **every** requested target
architecture in one pass — `--architectures` (comma-separated, default
`amd64,arm64`) names the set; `--architectures amd64` is the single-arch fast path
for a quick local check. It resolves each architecture against the same
repo/dist/snapshot, unions the results, and writes the lockfile **wholesale**: the
file already on disk is ignored and fully overwritten, never merged.

Wholesale writing is what keeps re-locking clean. A package that no architecture
resolves any more simply does not appear, so a binary-package rename across a
version bump (e.g. `perl-modules-5.42` → `perl-modules-5.44`) cannot leave the old
name pinned alongside the new one. (An earlier merge-based writer kept such orphan
`all` entries indefinitely, and the stale `perl-modules` then broke the build
container's `dpkg --configure` step.)

Arch-independent `all` packages are resolved into more than one architecture's set
in the same pass and collapse to a single file entry. Because every architecture
is resolved from the same point in time, those contributions must agree
byte-for-byte: if two architectures pin the same `all` package at a different
version or hash, that is treated as an archive inconsistency and the lock run fails
rather than silently picking one. An `all` package needed by only one
architecture's closure still appears once and flows into every architecture's
install set, exactly as before.

The same wholesale multi-architecture write applies to every lock the command
produces — `build-deps.yml`, `rootfs-deps.yml`, `image-type` / `tooling-deps.yml`,
and the `tooling-pkg` build-tooling lock all flow through one writer. Only the
`debian-kernel` control-generation step actually executes tooling, and it runs once
on the host-native architecture (control generation is architecture-neutral — the
regenerated `debian/control` is committed as a single file), independent of which
architectures the lock covers.

### The lockfile records availability, not use

`build-deps.yml` is deliberately **not** authoritative about which tools a given
build actually installs. It records the set of tooling *available* to the
package; selecting which of those files to install for a particular architecture
happens later, when the build chroot is assembled.

This keeps lockfile generation simple. If a package needs a certain tool only
sometimes, the generator still records it rather than encoding conditionals about
what is strictly required; the build step takes what it needs from the available
set and ignores the rest. The resolved closure can legitimately differ between
architectures — a tool pulled in for one architecture may be absent for another —
so a multi-architecture lockfile is not expected to be symmetric across its
architectures. It carries, per architecture, exactly what that architecture's
resolution produced.

## Declaring dependencies: `build.yml`

`build-deps.yml` and `sources.yml` are machine-generated pins. The one
hand-authored file per package is **`build.yml`**, which declares how the
package relates to the *rest of the artifact graph* — the edges to other
packages' builds and binaries — along with the knobs that control the build
itself (active Debian build profiles, build options, extra environment).

The dependency declarations are the important part, because they are where the
artifact graph's edges come from. There are two distinct kinds, kept separate
because they answer different questions: what a package needs *to compile*, and
what its individual output binaries need *at runtime*. Conflating them — as a
single flat "dependencies" list would — causes either needless rebuilds or
unbuildable cycles.

### `pkg_type` — selecting the lock generator

`pkg_type` names how the package's `build-deps.yml` is generated: `debian` for
an ordinary package whose committed `debian/control` is authoritative, or
`debian-kernel` for a package whose `debian/control` is a generated artifact
that must be regenerated before locking (see [Generating the
lock](#generating-the-lock)). It is required for `glbx lockfile pkg:<name>` to
work — there is no default — and has no effect on the build itself. A
`debian-kernel` package also declares **`gen_control_pkgs`**: the tooling
packages placed into the control-generation container on top of the Essential
set (the hand-authored bootstrap tier the control-generation target needs, not
the full build-dependency set, which the lock computes afterwards from the
regenerated control).

### `build_depends` — compile-time edges

`build_depends` names the *outputs of other source builds that this package
needs present in its build chroot at compile time*. Each entry identifies a
binary produced by another package's build (`<source>:<binary>`); that binary's
`.deb` is layered into the chroot before `dpkg-buildpackage` runs, overriding
any same-named external tooling.

This is the heavyweight edge: it is a build-order dependency on another source
build, so whenever that build's identity changes, this package rebuilds. It is
declared **per source package**, because the compile sees one shared chroot
regardless of how many binaries the source ultimately emits. These are the edges
to keep few — see [Keep the graph shallow](#keep-the-graph-shallow).

### `runtime_depends` — per-binary runtime edges

`runtime_depends` names, *for one output binary*, the other locally built
binaries that belong in its runtime closure. It is a map keyed by output binary
name, because different binaries from the same source have different runtime
needs: a `-dev` binary depends on its matching runtime library, two co-emitted
libraries may depend on each other, and so on.

These edges do not force a rebuild of this package and may form cycles among
co-emitted siblings (a build emits them together in one run, so neither waits
for the other). They exist to describe what a binary *drags into an image's
runtime closure*, and they are what the binary-package validation stage checks
for local satisfiability.

### Architecture qualifiers in hand-authored lists

Some entries only make sense on some architectures: x86 boot firmware
(`syslinux`, `seabios`) has no place in an arm64 image, and a few Debian binary
package *names* embed the architecture — the kernel's
`linux-image-<version>-cloud-amd64` vs `…-cloud-arm64`, or binutils' native
`binutils-x86-64-linux-gnu` vs `binutils-aarch64-linux-gnu`. Any entry of a
hand-authored list may therefore carry a Debian-style architecture qualifier,
the same syntax `debian/control` uses on a dependency:

```yaml
- glibc:libc6                                       # every architecture
- syslinux:syslinux [amd64]                         # amd64 only
- linux:linux-image-<version>-cloud-amd64 [amd64]
- linux:linux-image-<version>-cloud-arm64 [arm64]
- qemu:qemu-guest-agent [!riscv64]                  # all but the listed ones
```

When glbx reads a list for a target architecture it drops the entries that do
not apply and strips the qualifier from the rest, so the qualified entry simply
does not exist on other architectures and never enters their build graph. The
lists that accept qualifiers are the `rootfs-<label>.yml` package lists,
`build_profiles`, `build_options`, `build_depends` and the *values* of `runtime_depends` / `lockfile_deps` in
`build.yml`, and `debian_tooling` / `local_tooling` in an image type's
`conf.yml`. The `runtime_depends` / `lockfile_deps` *keys* stay plain binary
names: a key naming a binary the target architecture does not produce is never
consulted, so an arch-specific binary just gets its own key.

A qualified build profile is how a source whose arch-independent packages
Debian builds once on amd64 (cross-compiling the other architectures'
firmware) is cut down to what each architecture can build natively, e.g.
edk2's `pkg.glbf.x86-only [amd64]` / `pkg.glbf.aarch64-only [arm64]`. Every
architecture still builds from its own inputs only; nothing is shared across
architectures.

A rootfs variant whose entries *all* qualify away for an architecture does not
exist on that architecture — no `rootfs:<label>:<arch>` node is created — which is
how an amd64-only flavor is expressed without a separate per-variant switch.

This is deliberately the only architecture branch in configuration: an
arch-specific name is written out literally once per architecture rather than
templated, so every name that can appear in a graph is visible verbatim in the
config.

## Building a source package

The expensive operation is compiling one source package into its binaries. It is
exactly a Debian source build — `dpkg-buildpackage` — run inside a hermetic
sandbox so that it sees only its declared inputs and leaves the host untouched.

### Assembling the build chroot

The sandbox is built from Linux namespaces directly (user, mount, PID — see
[the architecture chapter](./architecture.md)). Into a private root filesystem the
build assembles:

1. **The build-time tooling.** For the target architecture, the relevant files
   from `build-deps.yml` are taken from the object store (by hash) and installed
   into the chroot. Installation uses dpkg in two phases — unpack everything,
   then configure — so that the `Pre-Depends` cycles in Debian's base tooling
   resolve.
2. **The locally built dependencies.** Each binary named in the package's
   `build_depends` — an output of another source build — is layered in on top
   of the tooling. Where a locally built package and a tooling package share a
   name, the locally built one wins: the build links against what we built, with
   the external tooling filling in only what we do not build ourselves.
3. **The source tree.** The `debian/` tree and the orig archive(s) — fetched
   from the object store by the hashes in `sources.yml` — are combined into the
   full source tree ready for `dpkg-buildpackage`. (A native package is already
   a whole tree and needs no orig.) The source tree and the whole compile run on
   a disk-backed scratch directory under the cache root (`<cache>/tmp`, a sibling
   of the blob store), bind-mounted into the chroot, so a large build spills to
   disk rather than to RAM. The directory is removed when the build finishes.

Blobs are bind-mounted from the object store rather than copied, so assembling a
chroot does not duplicate hundreds of megabytes of `.deb`s per build. The build
then runs `dpkg-buildpackage` as an unprivileged user inside the sandbox — the
user namespace lets it believe it is root with respect to the chroot while being
unprivileged on the host — and the resulting `.deb`s are read back out into the
object store.

`dpkg-buildpackage` is run with address-space layout randomization disabled
(the `ADDR_NO_RANDOMIZE` personality, requested via the exec layer rather than an
external `setarch`). Some build tooling is non-reproducible under ASLR — notably
the `bpftool` BTF emission in systemd's BPF programs, where pointer-dependent
ordering leaks into the embedded BPF skeletons and, downstream, into the linked
binaries' build-ids. Disabling ASLR removes that source of variance.

### Deterministic local versioning

Each locally built `.deb` is given a synthetic version suffix derived from the
content hash of its source tree, sorting just above the corresponding plain
Debian version. The suffix changes if and only if the source changes, so it
carries no wall-clock time or git metadata, and it ensures a locally built
package overrides a same-named Debian one during installation. The suffix is
applied by prepending a synthetic `debian/changelog` entry as the source tree is
staged into the chroot, leaving the committed changelog untouched.

## Two artifact stages: source build and binary package

A single source build emits *many* `.deb`s in one run, but downstream consumers
depend on individual binaries, and only some of a source's binaries are ever
used. The build is therefore modelled as two distinct artifact kinds:

- A **source-build** artifact: the one expensive `dpkg-buildpackage` run. It
  emits every `.deb` the source produces into its output manifest. There is one
  of these per source package, built once and cached.
- A **binary-package** artifact: a cheap, per-binary node that does no
  compiling. It selects one named `.deb` from a source build's outputs and
  *validates* it — that it exists, that it installs cleanly, and that its
  runtime dependencies are satisfiable from other locally built binaries. It
  re-emits that `.deb` as the thing downstream artifacts actually depend on.

A binary-package artifact is instantiated only when something downstream depends
on that binary. Downstream dependencies always point at binary-package
artifacts, never directly at the source build.

```mermaid
flowchart TD
    src["openssl source build<br/>(dpkg-buildpackage,<br/>emits every .deb)"]
    src --> lib["binary: libssl3t64<br/>(validate + re-emit)"]
    src --> prov["binary: openssl-provider-legacy"]
    src --> unused["libssl-dev, …<br/>(emitted, never selected,<br/>no binary node)"]
    lib <-->|Includes| prov
    consumer["a downstream artifact"] -->|Depends| lib
    style unused stroke-dasharray: 4 4
```

*One source build emits every `.deb`; a validating binary node exists only for the
binaries something downstream actually selects, so an unused output is never
inspected and never blocks the package.*

### Why re-emit through a validating binary stage

The point of the split is that **validation applies only to the binaries we
actually use.** A Debian source routinely produces outputs we have no interest
in, whose dependency metadata reaches into corners of Debian we never build from
source. If a source build had to stand or fall as a single artifact covering
*every* binary it emits, one unused output's unsatisfiable runtime dependency
would block the whole package — and transitively drag in a stack of packages
nothing ships.

Splitting the per-binary validation out fixes this cleanly. The source build
runs and emits all its `.deb`s regardless. Only the binaries that something
downstream selects get a binary-package artifact, and only those get their
runtime closure checked. An emitted-but-unused binary simply sits in the
manifest, its dependency metadata never inspected, because no node in the graph
ever asked for it. The graph of binary-package artifacts *is* the specification
of which outputs have to be sound. This per-binary validation is also where the
from-source guarantee is enforced: a binary's runtime dependencies must resolve
to other locally built binaries, so by the time an image is assembled its
runtime closure is local by construction.

### The install check reasons only over our packages

The install check puts the binary and its local closure into a throwaway root
filesystem and lets dpkg unpack and configure them. That root filesystem needs a
functional base — a libc, dpkg itself, the essential tooling — or nothing would
run, and some maintainer scripts rely on state only the base's own configuration
produces (base-passwd's postinst, for instance, is what writes `/etc/passwd`, so
a later `chown root:root` has a `root` user to resolve). So the base is drawn
from the pinned build tooling and **properly installed and configured** first,
exactly as a real minimal system is.

The dpkg database is then **wiped**, while every installed file stays on disk.
dpkg now has no record of any base package. Installing the binary and its local
closure on top therefore configures only our packages: dpkg reasons over exactly
the set we build, and never re-runs a base package's maintainer scripts or
rechecks its dependencies. The base's configured state — `/etc/passwd`, the
dynamic linker cache, the `/etc` skeleton — remains to satisfy scripts that need
it.

This matters because the base tooling and our locally built libraries can come
from different points in the archive's history. Were the base left registered,
dpkg would try to reconcile a base package that is version-locked to one libc
against our freshly built one and fail. Wiping the database sidesteps that
entirely: the base is scaffolding that makes the system functional, and once it
has served that purpose dpkg's attention is confined to the packages whose
soundness the check actually exists to prove.

## Keep the graph shallow

How a package declares its dependencies shapes the whole artifact graph, and the
graph's *depth* governs how much has to rebuild when something changes and how
much can build in parallel. A dependency edge from one source build to another
means: whenever the dependency's identity changes, this package rebuilds too. A
deep chain of such edges turns a single low-level change into a long serialized
cascade of rebuilds.

The guiding preference is therefore to **keep `build_depends` as small as
possible**, pushing compatibility checks onto the lightweight binary-package
stage wherever a true compile-time edge is not needed.

The canonical case is the C library. A package does not generally need our
freshly built libc *present in its build chroot*; it needs to compile against
*a* compatible libc, and the build-time tooling pinned in `build-deps.yml`
already supplies one. So rather than putting our libc in the package's
`build_depends` — which would rebuild the entire distribution on every libc
change — the package builds against the tooling's libc, and the real, locally
built libc enters only through the output binaries' `runtime_depends`. The
binary stage's install and locality checks then confirm the produced binary is
compatible with the libc we ship, without having forced a rebuild when that libc
moved. The same reasoning applies to most shared libraries.

```mermaid
flowchart TD
    tooling["pinned tooling libc<br/>(build-deps.yml, external)"] -.->|compile against| build["a package's source build"]
    build --> bin["its output binary"]
    bin -->|"runtime_depends<br/>(light edge, no rebuild)"| libc["glibc:libc6<br/>(locally built)"]
    libc -. "a build_depends edge here would<br/>rebuild the whole distribution" .-> build
    linkStyle 3 stroke-dasharray:4 4,stroke:#c0392b
```

*The real libc enters a package through its binaries' `runtime_depends`, not a
compile-time edge, so a libc change does not cascade a rebuild — the dashed edge is
the one deliberately not taken.*

The exception is genuine tight coupling: where a package must be built against
the exact version of a dependency it will run against — ABI-sensitive pairings,
or anything where building against the tooling copy and running against ours is
not safe — a real `build_depends` edge is correct and should be declared. The
principle is not "never depend"; it is "take a compile-time edge only when the
coupling is real," so that the common case stays shallow and the graph exposes
the maximum degree of parallelism.

## See also

- Where the source comes from: [source-lineage.md](./source-lineage.md).
- The artifact, identity, object-store, and sandbox concepts this builds on:
  [the architecture chapter](./architecture.md).
