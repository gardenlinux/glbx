# Legacy-builder compat mode

Garden Linux images have long been built by the *builder*: a generic make + bash
engine that runs a repository of *features* (`features/<name>/` with `info.yaml`,
`pkg.include`, `file.include/`, `exec.config`, `fstab`, `image.*`, `convert.*`, …)
on top of an apt bootstrap. Legacy-builder compat mode lets glbx build the same
images from (lightly adapted) features: the feature contract stays the interface,
but packages come only from the glbx graph, every phase is hermetic, and each
phase's identity covers exactly the files it can see. No builder code runs; the
builder's engine logic is reimplemented in Go inside two artifact kinds.

The mode is enabled by a `legacy-builder/` directory in the config repo. Without
one, nothing changes: the existing `rootfs`/`image` kinds and their identities are
untouched by its presence or absence.

## Two kinds

```mermaid
graph LR
    pkgs["debian-binary-pkg:*"] -->|Depends| rootfs["legacy-builder-rootfs:&lt;cname&gt;:&lt;arch&gt;"]
    rootfs -->|Depends| disk["legacy-builder-disk:&lt;cname&gt;:&lt;arch&gt;"]
    tooling["images.d/tooling builds"] -->|Depends| disk
    localpkgs["local_pkgs binaries"] -->|Depends| disk
```

- **`legacy-builder-rootfs:<cname>:<arch>`** is the builder's bootstrap plus
  `configure` stage: it installs the mapped package set with dpkg in two passes,
  runs every feature's `exec.early`, `file.include`, `file.include.stat`,
  `exec.config`, `exec.late`, `file.exclude` and `exec.post`, and packs the result
  as `<base>.tar.gz`, with `<base>.manifest` (the `dpkg-query` list) and
  `<base>.release` (`/etc/os-release`).
- **`legacy-builder-disk:<cname>:<arch>`** is the builder's image stage: it runs
  the resolution's image plan (`image.*`, `convert.*`, or the built-in default
  `.raw`) in an assembly container and emits every artifact plus
  `<base>.requirements`.

`<base>` is the builder's artifact base, `<cname>-<arch>-untagged-local`, so output
names are drop-ins for the builder's `.build/` files
(`kvm-gardener_prod-amd64-untagged-local.raw`).

There is **no bootstrap node**. The builder's bootstrap is feature-agnostic only
because it is an apt snapshot; in glbx it is ~40 packages unpacked by dpkg in
seconds. It becomes **pass 1** inside the rootfs build, with `exec.early` between
the passes, as in the builder.

There is **one disk node per cname**, not one per extension: the builder's
extension chain (`.tar → .raw → .qcow2`, `.tar → .esp.tar → {.raw, .uki}`) runs as
a small DAG inside one node. A convert-script edit rebuilds the disk node only; the
rootfs is the boundary that matters for caching.

## Targets and canonical names

Any cname the builder's `./build` accepts is a valid target. Feature resolution is
a Go port of the builder's `parse_features` (include closure over the `info.yaml`
DAG, the exclude loop, execution order and canonical cname), validated against the
builder's own output for every Garden Linux flavor. Because the set of valid cnames
is unbounded, legacy nodes are created lazily: every key the CLI is given
(`--target`, `--print-id`, `--invalidate`, `--list-outputs`, `--output-path`,
`--view-logs <K>`, `graph --inputs`, `sbom`, `publish`, …) is passed to graph
construction, which instantiates the legacy nodes it names.

A non-canonical cname (`kvm-_prod-gardener`, or one naming a feature another
already includes) resolves to the canonical node; the CLI prints
`using canonical key …` and uses that key from then on.

`legacy-builder/flavors.yml` is the default set: a list of builder flavors
(`<cname>-<arch>`). A plain `glbx build` adds a disk root for each entry of the
build's architecture. It holds Garden Linux's built flavor matrix minus the
bare flavors and the flavors whose features fetch from the network (see the
divergences below).

**Frankenstein builds** (a platform count other than one) are an opt-in gate, as
`./build --allow-frankenstein` is: set `GLBX_LEGACY_ALLOW_FRANKENSTEIN=1`. The gate
decides only whether the node may be created; it is not part of the key or the
identity.

## Packages come from the graph

`pkg.include`/`pkg.exclude` are evaluated in Go (the subset of shell GL uses:
comments, `$arch`, and the `$(if [ $arch = X ]; then echo Y; fi)` idiom; anything
else is an error), the include/exclude difference is taken as the builder's `comm`
does, and each Garden Linux package name is mapped to a local binary:

1. a `config.yml` `alias` (an explicit override, e.g. the kernel metas to the
   from-source kernel);
2. an exact local binary of that name on the arch;
3. a unique local `Provides`;
4. the `skip` list (`"name [arch] # reason"`), logged.

Any other name is an error (`GL package X has no local build`): an arbitrary cname
fails loudly instead of silently shipping less. `config.yml`'s `bootstrap` list
(the mmdebstrap `required` set in Garden Linux names) is mapped the same way and
gives pass 1. Pass 2 installs the rest of the closure. Closures follow `Depends`
only, which is what `--no-install-recommends` asks for. apt is not built and so not
shipped; feature calls into apt are guarded (below).

## Phase-scoped staging and `builder.requires`

What a sandbox can see is exactly what is hashed into its identity. Each phase
stages, for every resolved feature, only the builder-contract files it consumes,
into a read-only `/builder/features`:

| phase | staged per resolved feature |
|---|---|
| configure (rootfs) | `exec.early`, `file.include/**`, `file.include.stat`, `exec.config`, `exec.late`, `file.exclude`, `exec.post` |
| image (disk) | `fstab`, `fstab.mod`, `image`, `image.*`, `convert.*`, `requirements.mod` |

`info.yaml`, `pkg.include`/`pkg.exclude`, READMEs, test markers and unselected
features are never staged. A feature whose scripts read further files declares them
in an optional `builder.requires` (ignored by the builder):

```yaml
# _usi/builder.requires
image:
  - "{included_features}/initrd.include"
  - "{included_features}/usi.config"
```

Patterns are `<placeholder>/<glob>` with `{self}`, `{included_features}` or
`{all_features}`; `**` matches any depth, a matched directory brings its subtree,
and matching nothing is fine. The same ordered list of staged entries is hashed
(dirhash semantics) and written into the sandbox, so nothing else can leak in.

The other staged inputs follow the same rule: `cert/` (`/builder/cert`, both
phases), `helpers/` (`/builder/image.d`, image phase) and `requirements.defs`
(`/builder/requirements.defs`, image phase). As in Garden Linux, `cert/` holds a
certificate's private key next to it (`<name>.key` beside `<name>.crt`); every
`*.key` is dropped from the staged tree, so private keys are read only by the
host-side signing service and never enter a sandbox or an identity.

## Fold effects, not files

Files whose *effect* is computed at graph time are not hashed as bytes. The
resolved feature list (with types) folds instead of `info.yaml`, and the resolved
binary set (through the binary identities) instead of `pkg.include` and the package
map. A comment edit in `pkg.include`, a README change or an edit to an unselected
feature rebuilds nothing; a `convert.qcow2` or `requirements.mod` edit rebuilds the
disk only; a `file.include` or `exec.config` edit rebuilds the rootfs and so the
disk. Exact fold orders are in [the field guide](../impl/legacy-builder.md).

## The builder's environment

Feature scripts see what the builder gives them: `BUILDER_CNAME`, `BUILDER_FLAVOR`,
`BUILDER_VERSIONED_FLAVOR`, `BUILDER_ARTIFACT_BASE`, `BUILDER_ARCH`,
`BUILDER_VERSION=untagged`, `BUILDER_COMMIT=local`, `BUILDER_TIMESTAMP`,
`BUILDER_FEATURES` and its per-type lists, `TEMPFS_SIZE`, plus
`SOURCE_DATE_EPOCH=$BUILDER_TIMESTAMP` and `GARDENLINUX_BUILDER_COMPAT=glbx`.
`BUILDER_TIMESTAMP` is the newest changelog date over the rootfs closure:
deterministic, realistic, and representable on FAT. Scripts run from `/builder`,
and `/builder/.build` is an on-disk scratch directory whose leftover files are
harvested as extra outputs of the node that ran.

`GARDENLINUX_BUILDER_COMPAT=glbx` is the one switch a feature may branch on where
behavior must differ (no apt, glbx signing). The builder leaves it unset, so feature
changes stay valid for both.

## Signing

`config.yml` `signing:` uses the `build.yml` schema. The disk node starts one
[out-of-container signing](out-of-container-signing.md) service per key, binds its
socket at `/glbx/signing-service/<key>`, and points `GLBX_PKCS11_MODULE` at the
PKCS#11 forward module (a `local_pkgs` binary). Only the certificate hashes fold
into identity. `_trustedboot/usi.config` has a compat branch that signs with
`sbsign --engine pkcs11 --key pkcs11:token=glbx` through OpenSSL's pkcs11-provider.

## Determinism

The engine pins the timestamp, packs with sorted, numeric-owner, fixed-mtime tar
(keeping `security.*` xattrs) and `gzip -n`, touches `.build` inputs before each
image step, derives every identifier of the built-in raw path from the disk
identity, uses reproducible image helpers (patched mke2fs with pinned inode times
and directory-hash signedness, mkfat32, mv-data), and drops dpkg's own install logs.
Everything else is the features' job, as in the builder (GL's cleanup features
scrub logs, caches and machine ids; dracut runs `--reproducible`).
Where a Garden Linux feature was not reproducible, the config repo fixes the
feature itself, unconditionally (so the old builder benefits too): a fixed
dracut temp path in `_legacy`, a pinned EROFS cpio in `_usi`, the vmdk descriptor
CID (`openstack`, `vmware`), normalized ova members (`vmware`), the VHD
footer's timestamp and UUID (`azure`), the squashfs checksum cpio appended to
the PXE initrd (`_pxe`, `_bfpxe`), and the ISO's file times (`_iso`). `glbx build --check-reproducible` over the
legacy nodes of the default flavor set matches on every node.

## Store footprint

Every flavor stores its compressed rootfs plus every disk format of its image
plan, per architecture: roughly 1–3 GiB per flavor, and more for formats that
are not sparse (azure's fixed 4 GiB VHD next to its raw makes about 6 GiB), so
the default set takes on the order of 100 GiB per architecture. Outputs of
flavors or edits no longer in the current graph are reclaimed with
`glbx cache gc` (`--dry-run` first): the keep-set is computed from the current
checkout, legacy nodes of the default set included.

## Omissions and divergences

| builder behavior | compat mode | why |
|---|---|---|
| apt repo, mmdebstrap, `REPO`, keyring, apt sources | none; dpkg from the graph; bootstrap = pass 1 | from-source guarantee |
| mmdebstrap leftovers (`/etc/hostname`, `/etc/resolv.conf` copied from the host, placeholder `/etc/fstab`) | fixed contents written after pass 1 | host-independent; features see the files they expect |
| apt shipped in the image (required set) | not shipped (not built); `apt-mark` and `systemctl preset apt-daily*` calls guarded | no apt in glbx images |
| version / commit / timestamp | `untagged` / `local` / closure changelog epoch | no apt-repo version exists |
| `--allow-frankenstein` flag | `GLBX_LEGACY_ALLOW_FRANKENSTEIN=1`; not part of identity | same gate, kept out of the generic CLI |
| per-extension make targets (`./build x.qcow2`) | the disk node builds the whole chain | simple; the DAG is explicit and can be split later |
| `.sbom` (syft) | omitted | glbx has its own SBOM machinery; wiring the legacy kinds in is follow-up |
| `.artifacts`, `.log` files, `.build` symlinks | `--list-outputs` / `--view-logs` | engine-native |
| package name lookup | `alias` wins over an exact name | an alias is a deliberate override (the kernel metas exist locally but are stand-ins) |
| GL kernel packages ship `/boot/vmlinuz-<kver>` | the from-source kernel ships it under `/usr/lib/modules/<kver>/`; after pass 2 the rootfs build installs the classic `/boot/{vmlinuz,config,System.map}-<kver>` copies (no kernel hooks, as with `INITRD=No`) | features glob `/boot/vmlinuz-*` |
| Garden Linux's own kernel build (its kernel config) | the config repo's kernel package, mapped through `alias` | package content belongs to the config repo; checks on kernel options (e.g. GL's `CONFIG_MAGIC_SYSRQ`/`CONFIG_BTRFS` tests) follow that package's config |
| no `SOURCE_DATE_EPOCH` in the environment | exported as `$BUILDER_TIMESTAMP` | pins the time of tools that honor it (mkfs.vfat, xorriso, mksquashfs without explicit times); mksquashfs rejects it next to `-mkfs-time`/`-all-time`, so `_pxe`/`_bfpxe` unset it for that call |
| `gzip` in the required set | skipped (not built locally); the configure tooling provides it while scripts run | no local build |
| `exec.post` in the builder container | in the configure container, `$1` = non-recursive bind of the root | saves a container and a lock; GL scripts need only coreutils, openssl, mount, chroot, setfiles |
| `exec.early` sees only bootstrap files | also sees the pass-2 payload (unpacked, unconfigured) | one Layer 0; only `server/exec.early` exists and is unaffected |
| `make_reproducible_*` + debugfs time fixups | Go + reproducible tooling | determinism by construction |
| ext4 dirhash signedness from the target-arch mke2fs | pinned `hash_sign=unsigned` on both arches | cross-arch reproducibility; the kernel reads the flag |
| version-constant UUID seeds in the default raw path | seeds derived from the disk identity | glbx convention; scripts' own `uuid_hash` seeds are unchanged |
| KMS signing (`--kms`, `.arn`) | glbx signing service | keys never enter a sandbox |
| `fake_xattr`, `chcon`, `/native_bin` qemu-user | not needed / not supported | real xattrs on a userns tmpfs; native per-arch builds |
| `khost`, `sapmachine` (apt-get from third-party repos in `exec.late`), `pythonDev` (`pip install` from PyPI in `exec.config`) | unsupported (they fail); their flavors are not in the default set | unpinned network fetches contradict from-source; no apt |
| bare flavors (`bare_flavors`, `unbase_oci`) | out of scope | not feature-driven |
| `_iso` on arm64 (installs the x86 `isolinux` boot files, an `Architecture: all` package Debian builds on amd64) | not in the default set | every arch builds its packages on its own, and the syslinux source builds only on x86 |
| packages GL wants that are not built | explicit `skip` list; anything else is an error | loud failure for arbitrary cnames |
