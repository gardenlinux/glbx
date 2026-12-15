# Legacy-builder compat mode

Field guide to the code behind [legacy-builder compat mode](../concepts/legacy-builder.md).
Three places:

| where | what |
|---|---|
| `internal/legacy/features` | pure logic, no container deps: feature tree, `parse_features` port, `pkg.include` evaluator, `builder.requires`, `StagedTree`, image plan, fstab/partition plan |
| `internal/buildcfg/legacy.go` | loaders: `config.yml` (`LegacyConfig`), `flavors.yml`, the tooling confs (`LegacyToolingConf`, the image-type schema plus `local_pkgs`) |
| `internal/build/legacy_*.go` | `LegacySet` (`legacy_set.go`), the two kinds (`legacy_rootfs.go`, `legacy_disk.go`), `/builder` staging and scratch handling (`legacy_stage.go`) |

Shared mechanics with the plain kinds are factored out rather than duplicated:
`overlayAssembly` (`overlay.go`: workspace, layers, build overlay, deb staging,
dpkg passes, teardown, final overlay, pack), the assembly container of
`image.go` (`populateAssemblyRoot`, `startAssemblyContainer`) and the
`signingSession` of `signing.go`. The refactor left every `rootfs:*`/`image:*`
identity and output unchanged.

## Config layout (`legacy-builder/`)

```
legacy-builder/
  UPSTREAM            gardenlinux commit features/ + requirements.defs mirror
  config.yml          bootstrap, packages.alias / packages.skip, signing, tempfs_size
  flavors.yml         default build set: [<cname>-<arch>, ...]
  features/           mirrored features (+ builder.requires, compat branches)
  requirements.defs   mirrored
  cert/               certificates, .auth/.der, GUID.txt; staged as /builder/cert
                      without its *.key files (read only by the signing service)
  helpers/            staged as /builder/image.d (uuid_hash, makedisk)
  tooling/configure/  conf.yml + tooling-deps.yml: Layer 1 during configure
  tooling/image/      conf.yml + tooling-deps.yml: the image-phase container
```

`config.yml`:

```yaml
bootstrap: [base-files, base-passwd, bash, ...]   # GL names, mapped like pkg.include
packages:
  alias: { dnsutils: bind9-dnsutils, linux-image-cloud-amd64: "linux:linux-image-…" }
  skip:  [ "apt # no apt in glbx images", "isolinux [arm64] # reason" ]
signing:                                          # build.yml schema, paths relative to legacy-builder/
  - { key_name: secureboot-db, private_key_file: cert/secureboot.db.key, cert_file: cert/secureboot.db.crt }
tempfs_size: 4G                                   # default 4G
```

An alias target is `bin` or `src:bin`. A skip entry is
`"<name> [arch qualifiers] # reason"`; the qualifiers use Debian syntax.

The tooling confs use the image-type schema: `debian_tooling` (locked by
`glbx lockfile legacy-builder:configure|image`, provider `internal/provider/legacy.go`,
which reuses the image-type lock writer with a different output path) and
`local_tooling` (`images.d/tooling` builds, image phase only). The image conf also
takes `local_pkgs`: shipped-universe binaries (`src:bin`) used as tools, extracted
with **no closure**, whose dependencies the Debian lock must satisfy (dpkg
configure verifies it). The configure conf must only use `debian_tooling`.

## `internal/legacy/features`

- **`tree.go`** loads `features/*/info.yaml` (`type`, `features.include/exclude`),
  rejecting unknown references and cycles.
- **`resolve.go`** is the `parse_features` port. `reverse_cname` (`_` → `-_`, split
  on `-`), include closure, exclude loop (first exclude in lexicographic-topological
  order, repeated; excluding a requested feature is an error), platform count (one
  unless frankenstein is allowed), and both orderings with sort key
  `"{0|1|2}-name"`: `Features` = `sort_nodes(reverse(graph))`, `CName` = in-degree-0
  set by `sort_nodes(graph)`, joined with `-` except before `_`. A golden test
  (`testdata/`, generated from `builder/parse_features`) covers every GL flavor
  plus odd and frankenstein combinations.
- **`pkglist.go`** evaluates `pkg.include`/`pkg.exclude` without a shell. Per line:

  ```
  line    := { word } [ comment ]
  comment := "#" ...                    (only where a word starts)
  word    := { literal | "$arch" | "${arch}" | ifsub }
  ifsub   := "$(if [ $arch = X ]; then echo Y; fi)"   (also "!=")
  ```

  Anything else is an error naming `file:line`. `Packages` takes the include
  multiset minus the exclude multiset, as the builder's `comm -2 -3` does.
- **`requires.go`** parses `builder.requires` (phases `configure`/`image`,
  placeholders `{self}`, `{included_features}`, `{all_features}`, per-segment globs
  with `**`; absolute paths and `..` are rejected) and defines each phase's
  contract patterns.
- **`stage.go`**: `StageSet(phase, tree, resolution)` is the union of the contract
  patterns and the requires matches over the resolved features. `StagedTree` is a
  sorted entry list (path, kind, exec bit, source, content hash or link target, plus
  implied parents). `Hash()` has dirhash semantics; `WriteTar` streams the same
  entries (mode 0755/0644 by exec bit, owner 0, symlinks not followed) for
  staging, so the hashed list and the staged bytes cannot diverge.
- **`imageplan.go`** ports `make_list_build_artifacts` +
  `make_get_image_dependencies`. Requested extensions are every resolved feature's
  non-empty `image.*`/`convert.*` (`convert.a~b` yields `.a`), or `.raw` alone when
  none is declared and a platform exists. The producer of an extension is
  `image<ext>` (input `.tar`), `convert<ext>` (input `.raw`), `convert<ext>~<b>`
  (input `.<b>`), or the built-in raw. Two claimants are an error. Steps come out
  topologically ordered.
- **`fstab.go`** ports makepart: `StripFstab`, `PlanPartitions` (deepest mount
  first; `swap`/`linux`/DPS root GUID per arch, `type=` override; `size=` disables
  resize; `syslinux` implicit for `/boot*` and `/efi` when the rootfs has
  `/usr/bin/syslinux`; `final_partition`; root gets `x-systemd.growfs`; unknown
  args are an error), `RenderFstab` (`column -t`, reverse order, up to the root)
  and the size helpers (`ComputedSizeMiB` = 1.5×du rounded up, min 64 MiB;
  `PaddedMiB`).

## `LegacySet` (`legacy_set.go`)

Created once per graph by `BuildGraph` when `legacy-builder/` exists. It loads the
tree, `config.yml`, the tooling confs and locks, and indexes the local binaries of
the arch (from each `debian-pkg-build`'s `control:<bin>` outputs; `Architecture`
must match, udebs are ignored, `Provides` are recorded).

`mapName` maps one GL name: **alias → exact → unique Provides → skip → error**.
`mapNames` collects every error of a resolution, so one run reports all unmapped
names.

`Node(key)` parses `legacy-builder-{rootfs,disk}:<cname>:<arch>` (`ParseLegacyKey`),
returns nothing for another arch, resolves the cname (frankenstein gate:
`GLBX_LEGACY_ALLOW_FRANKENSTEIN` unset/empty or `1`, anything else is an error),
and returns the node and its canonical key. Nodes are memoized by canonical cname.
`BuildGraph` adds the `flavors.yml` disks of the arch as roots and the
`GraphConfig.ExtraKeys` nodes the CLI asked for, and records non-canonical → canonical
mappings in `GraphResult.Canonical` (which `cmd/glbx`'s `canonicalizeKeys` uses to
print `using canonical key …`).

`Plan(cname)` is the whole graph-time computation for one cname (`LegacyPlan`:
resolution, mapped bootstrap and packages, skips, image plan, both staged trees); it
also backs `glbx legacy resolve`.

## `legacy-builder-rootfs` (`legacy_rootfs.go`)

**Depends**: every mapped binary (bootstrap and packages). **Inputs**: `.deb` and
`control:` of the walked closure (`walkBinaries`).

**Identity** (fold order is the contract; seed `legacyRootfsSeed`):

```
IDSeed, legacyRootfsSeed, cname, arch,
"features", <type>:<name> per feature (execution order),
"configure-tooling", <tooling/configure lock file hashes for the arch>,
"staged", <configure StagedTree hash>,
"cert", <cert/ tree hash>,
"env", "untagged", "local", <tempfs_size>,
"bootstrap", <binary identities of the walked bootstrap closure>,
"pkgs", <binary identities of the walked full closure>
```

`BUILDER_TIMESTAMP` is not folded separately: it is derived from the closure
(newest top changelog date, `newestChangelogEpoch`), which the binary identities
already cover.

**Build**:

1. `installSets`: resolve the bootstrap roots and all roots against local packages
   over the configure lock (`install.Resolve`, runtime-narrowed as in the plain
   rootfs). Pass 1 = local ∩ closure(bootstrap); pass 2 = local ∩ closure(all) −
   pass 1; Layer 1 = configure lock − names in Layer 0.
2. Overlay assembly on a tmpfs of `tempfs_size`: Layer 0 = pass 1 + pass 2
   raw-extracted, Layer 1 = configure tooling, Layer 2 = upper.
3. Pass 1: `dpkg --unpack --force-depends` + `dpkg --configure --pending` in a
   container. Then fixed `/etc/hostname` (`localhost`), `/etc/resolv.conf` (a
   comment) and `/etc/fstab` (mmdebstrap's `# UNCONFIGURED FSTAB FOR BASE SYSTEM`
   placeholder) stand in for what mmdebstrap leaves in the bootstrap.
4. `/builder`: a tmpfs with the configure `StagedTree` at `features/`, `cert/`, and
   the on-disk scratch (`<cache>/tmp/glbx-legacy-*`) bound at `.build`, then
   remounted read-only (`stageBuilder`).
5. One container runs the embedded `configure.chroot` equivalent
   (`configureScript`) in two halves: `early` (every `exec.early`), then pass 2
   (`INITRD=No`), then the kernel layout step (`kernelLayoutScript`: installs
   `/boot/vmlinuz-<kver>`, `config-<kver>`, `System.map-<kver>` from
   `/usr/lib/modules/<kver>/`), then `late`: `file.include` (per feature,
   `cp -R --no-target-directory --remove-destination --preserve=mode,link`, then
   `chmod u+rw,go=u-w` on non-symlinks), `file.include.stat`, `exec.config`,
   `exec.late`, `file.exclude` (globstar/nullglob, `rm -rf`). Each stage runs
   across all features before the next, logging `exec: /builder/features/<f>/<s>`.
6. `exec.post` (`postScript`, cwd `/builder`): `$1` is a non-recursive bind of `/`
   at `/tmp/glbx-post-root` with `proc`, `sys`, `dev` rbound into it.
7. `.manifest` = `dpkg-query --show --showformat='${binary:Package} ${Version}\n'`,
   `.release` = `/etc/os-release`.
8. Teardown: remove `/builder`, dpkg's install logs and `/pkgs`; empty `proc sys
   dev run tmp`; unmount; `dropToolingTraces` removes Layer 2 whiteouts with no
   Layer 0 counterpart and directories that only Layer 1 had and that are now empty
   (deleting configure-tooling files must not leave traces in the result). The
   final overlay (Layer 2 over Layer 0) is mounted with `userxattr` so opaque
   directories hide Layer 0 content.
9. Pack: `tar --create --mtime=@TS --sort name --xattrs --xattrs-include
   'security.*' --numeric-owner --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime`
   piped through `gzip -n` → `<base>.tar.gz`.

**Outputs**: `<base>.tar.gz`, `<base>.manifest`, `<base>.release`, and every other
regular file left in `.build`.

## `legacy-builder-disk` (`legacy_disk.go`)

**Depends**: the rootfs node, the `local_tooling` builds, the `local_pkgs` binaries.
**Inputs**: the rootfs `<base>.tar.gz`, the tooling outputs, the `local_pkgs` `.deb`s.

**Identity** (seed `legacyDiskSeed`):

```
IDSeed, legacyDiskSeed, cname, arch, <rootfs identity>,
"features", <type>:<name>...,
"staged", <image StagedTree hash>,
"helpers", <helpers/ tree hash>,
"defs", <requirements.defs hash>,
"cert", <cert/ tree hash>,
"image-tooling", <tooling/image lock file hashes for the arch>,
<local_tooling build identities...>, <local_pkgs binary identities...>,
"signing", <cert file hash per signing key...>
```

**Build**:

1. Decompress `<base>.tar.gz` on the host into the scratch as `.build/<base>.tar`
   (features read an uncompressed tar on `$1`).
2. Assembly container: the image lock + `local_tooling` + `local_pkgs` debs,
   configured with dpkg (the `image.go` machinery). `/builder` holds the image
   `StagedTree`, `cert/`, `helpers/` as `image.d/`, `requirements.defs` and the
   scratch `.build`.
3. Signing: one `signingSession` for `config.yml` `signing:`; sockets bound at
   `/glbx/signing-service/<key>`, its env plus
   `GLBX_PKCS11_MODULE=/usr/lib/<multiarch>/glbx/pkcs11-forward.so`.
4. `.requirements`: an embedded bash snippet (the builder's `image.requirements`)
   declares `requirements`, sets `arch`, sources `requirements.defs` and each
   included `requirements.mod` in feature order, and prints sorted `k=v`.
5. The image plan in order. Before each step every `.build` file is touched to
   `@BUILDER_TIMESTAMP`. A feature step runs
   `./features/<f>/<script> .build/<base><in> .build/<base><ext>` from `/builder`.
6. Harvest every regular file in `.build` except `<base>.tar`; every requested
   extension must be present.

**Built-in raw** (`defaultRaw`): the base fstab is the last included feature's
`fstab` (warning if several), filtered through each `fstab.mod` (stdin → stdout,
comment-stripped after each). The rootfs is extracted with
`--xattrs --xattrs-include='*'`, `/etc/fstab` is written when the plan has a root,
and partitions are made deepest first, each mount point emptied afterwards:

- **ext4**: `mke2fs -t ext4 -b 4096 -I 256 -E hash_seed=<u>,hash_sign=unsigned -U <u>
  [-L label] [-J size=512] -d <dir>` with `E2FSPROGS_FAKE_TIME`, quotas via
  `tune2fs -Q usrquota,grpquota,prjquota`; without `size=` it is minimized
  (`resize2fs -M`, then `PaddedMiB` + 16 MiB). A growfs root gets the large journal.
- **vfat**: `mkfat32 -i <serial> [-n label] -d <dir>` with `MKFAT32_FAKE_TIME`.
- **swap**: `mkswap -U -L`.
- **syslinux**: the rootfs's own `syslinux` through the rootfs's ld.so under
  `datefudge`.

The partition table goes through the `makedisk` helper (TSV on stdin:
`part_uuid type size_MiB syslinux file label`) with `DISK_UUID` set. Every
identifier not given in the fstab derives from the disk identity:
`uuid_hash("<id>:partition:<target>:ext4:uuid")`, `…:part_uuid:<source>`,
`…:disk_uuid`, vfat serials from the same scheme.

## `/builder` staging (`legacy_stage.go`)

`stageBuilder` mounts a 2 GiB tmpfs at `<root>/builder`, extracts each
`builderPart` (a `StagedTree` and its destination) by streaming `WriteTar` into a
host `tar -x --same-owner --same-permissions` run in the mount namespace, binds the
host scratch at `.build`, and remounts the tmpfs read-only. The scratch lives under
`<cache>/tmp/glbx-legacy-*` (on disk, not RAM) and is removed through the mount
namespace first (files may be owned by subordinate ids).

`staticTrees` builds the `cert/`, `helpers/` and `requirements.defs` trees once per
set; the `cert/` tree drops every `*.key` (`StagedTree.DropFiles`) before it is
hashed or staged.

## Environment

`legacyEnv` (both phases): `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`,
`HOME=/root`, `LANG=C.UTF-8`, `BUILDER_CNAME`, `BUILDER_FLAVOR`,
`BUILDER_VERSIONED_FLAVOR`, `BUILDER_ARTIFACT_BASE`, `BUILDER_ARCH`,
`BUILDER_VERSION=untagged`, `BUILDER_COMMIT=local`, `BUILDER_TIMESTAMP`,
`BUILDER_FEATURES`, `BUILDER_FEATURES_{PLATFORMS,ELEMENTS,FLAGS}` (comma-joined),
`TEMPFS_SIZE`, `GARDENLINUX_BUILDER_COMPAT=glbx`, `SOURCE_DATE_EPOCH`.

## CLI

- Keys: `legacy-builder-rootfs:<cname>:<arch>`, `legacy-builder-disk:<cname>:<arch>`
  anywhere a key is accepted; non-canonical cnames print `using canonical key …`.
- `glbx legacy resolve [--arch A] [--conf-dir D] <cname>` prints the resolution,
  the mapped packages (with how each was mapped), skips, the image plan and both
  staged file lists with their hashes. It is the `parse_features` equivalent and
  the quickest way to debug a cname.
- `glbx lockfile legacy-builder:configure|legacy-builder:image [--architectures …]`.
- `internal/restore` (behind `glbx restore-cache`, `cache` input listing and `publish`'s
  input set) collects both tooling locks.

## Tests

- `internal/legacy/features`: golden resolver test, evaluator, requires and
  `StagedTree` (hash equals staged content, scoping), image plan, partition plan.
- `internal/build/legacy_identity_test.go`: scoping of edits over a fixture tree
  (`convert.*`, `requirements.mod`, `fstab`, `helpers`, `requirements.defs` → disk
  only; `file.include`, `exec.config`, `cert`, package set → both; README, markers,
  an unselected feature, a `pkg.include` comment → neither), the name mapping
  order, and the frankenstein gate.
- `make e2e` builds a synthetic tree (`tests/templates/legacy-builder`): platform,
  element and flag, `file.include`, `exec.config`, `exec.post`, `file.exclude`,
  `builder.requires`, an ext4 `fstab` through the built-in raw path and a
  `convert.qcow2`; it checks outputs, content, canonicalization, and that an
  image-phase edit leaves the rootfs identity (and cache) untouched.
- Functional checks against real flavors (manual, outside `make test`):
  - `glbx build --check-reproducible --report r.json` over the `flavors.yml` set;
  - `run-vm.sh legacy-builder-disk:<cname>:<arch>` in the config repo boots a disk
    (secure boot with the enrolled dev keys and a swtpm for `_trustedboot`,
    `BIOS=1` for the syslinux path);
  - Garden Linux's own test suite in chroot mode: build its test distribution
    (`make -f util/build.makefile dist-<arch>` in a copy of `gardenlinux/tests`),
    decompress the rootfs `.tar.gz` and run
    `util/run_chroot.sh .build <cname>-<arch>-untagged-local.tar` as root.
