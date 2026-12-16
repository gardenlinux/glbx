#!/usr/bin/env bash
set -euo pipefail

# glbx end-to-end acceptance test: drive the whole pipeline from an empty tree
# to a built image, then smoke-test it inside the sandbox.
#
# Usage:
#   ./full_build_test.sh            # all phases
#   ./full_build_test.sh import     # prepare staging only (import + lockfiles)
#   ./full_build_test.sh graph      # prepare + render graph
#   ./full_build_test.sh build      # prepare + graph + build
#   ./full_build_test.sh verify     # all phases incl. exec-chroot smoke test
#                                   # and the legacy-builder compat checks
#
# Required environment (provided by `make e2e`):
#   GLBX_BIN             — path to the glbx binary
#   GLBX_EXEC_ENV_STUB   — path to exec_env_stub
# Optional:
#   GLBX_WORK_DIR    — work directory (default: a fresh mktemp -d, removed on exit)
#   GLBX_KEEP_WORK   — set to 1 to keep the work dir on exit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

GLBX="${GLBX_BIN:-$PROJECT_DIR/bin/glbx}"
STUB="${GLBX_EXEC_ENV_STUB:-$PROJECT_DIR/bin/exec_env_stub}"

if [ ! -x "$GLBX" ] || [ ! -x "$STUB" ]; then
	echo "ERROR: glbx or stub not built; run \`make build\` (or \`make e2e\`)." >&2
	exit 1
fi

PHASE="${1:-all}"

if [ -n "${GLBX_WORK_DIR:-}" ]; then
	WORK_DIR="$GLBX_WORK_DIR"
	mkdir -p "$WORK_DIR"
else
	WORK_DIR="$(mktemp -d /tmp/glbx-e2e-XXXXXX)"
fi
CACHE_DIR="$WORK_DIR/cache"
STAGING_DIR="$WORK_DIR/staging"
mkdir -p "$CACHE_DIR" "$STAGING_DIR"

cleanup() {
	if [ "${GLBX_KEEP_WORK:-}" = "1" ]; then
		echo "Keeping work dir: $WORK_DIR"
	else
		rm -rf "$WORK_DIR"
	fi
}
trap cleanup EXIT

echo "=== glbx acceptance test ==="
echo "Phase:   $PHASE"
echo "Work:    $WORK_DIR"
echo "glbx:    $GLBX"
echo ""

phase_prepare() {
	GLBX_CACHE="$CACHE_DIR" GLBX_BIN="$GLBX" GLBX_EXEC_ENV_STUB="$STUB" \
		"$SCRIPT_DIR/prepare_staging.sh" "$STAGING_DIR"
}

phase_graph() {
	echo "=== PHASE: dependency graph ==="
	GRAPH_OUTPUT="$WORK_DIR/graph.md"
	"$GLBX" graph --cache "$CACHE_DIR" --conf-dir "$STAGING_DIR" --stub "$STUB" --output "$GRAPH_OUTPUT" \
		|| { echo "FAIL: graph"; exit 1; }
	echo "Written to: $GRAPH_OUTPUT"
}

phase_build() {
	echo "=== PHASE: build artifact graph ==="
	"$GLBX" build --cache "$CACHE_DIR" --conf-dir "$STAGING_DIR" --stub "$STUB" \
		|| { echo "FAIL: build"; exit 1; }

	BUILD_SUMMARY=$("$GLBX" build --cache "$CACHE_DIR" --conf-dir "$STAGING_DIR" --stub "$STUB" 2>/dev/null)
	ROOTFS_BASE_ID=$(echo "$BUILD_SUMMARY" | grep "rootfs-base identity:" | awk '{print $NF}')
	ROOTFS_MIN_ID=$(echo "$BUILD_SUMMARY" | grep "rootfs-min identity:" | awk '{print $NF}')
	if [ -z "$ROOTFS_BASE_ID" ] || [ -z "$ROOTFS_MIN_ID" ]; then
		echo "FAIL: could not determine rootfs identities"
		echo "$BUILD_SUMMARY"
		exit 1
	fi
	echo "Rootfs base identity: $ROOTFS_BASE_ID"
	echo "Rootfs min identity:  $ROOTFS_MIN_ID"

	IMAGE_BASE_ID=$(echo "$BUILD_SUMMARY" | grep "base-ext4 identity:" | awk '{print $NF}')
	if [ -z "$IMAGE_BASE_ID" ]; then
		echo "FAIL: could not determine base-ext4 image identity"
		echo "$BUILD_SUMMARY"
		exit 1
	fi
	echo "Image base-ext4 identity: $IMAGE_BASE_ID"
}

phase_verify() {
	[ -z "${ROOTFS_BASE_ID:-}" ] && phase_build
	echo "=== PHASE: exec-chroot smoke test (base) ==="
	EXEC_OUTPUT=$("$GLBX" exec-chroot --cache "$CACHE_DIR" "$ROOTFS_BASE_ID" bash -c 'echo ACCEPTANCE_OK && ls /usr/bin/cat && id' 2>&1) || {
		echo "FAIL: exec-chroot base"; echo "$EXEC_OUTPUT"; exit 1;
	}
	echo "$EXEC_OUTPUT" | grep -q "ACCEPTANCE_OK" || { echo "FAIL: unexpected exec-chroot output"; echo "$EXEC_OUTPUT"; exit 1; }
	echo "$EXEC_OUTPUT"

	echo "=== PHASE: exec-chroot smoke test (min) ==="
	# The min image ships bash + coreutils but not dpkg; prove both facts.
	MIN_OUTPUT=$("$GLBX" exec-chroot --cache "$CACHE_DIR" "$ROOTFS_MIN_ID" bash -c 'echo MIN_OK && ls /usr/bin/cat && ! ls /usr/bin/dpkg 2>/dev/null && echo NO_DPKG' 2>&1) || {
		echo "FAIL: exec-chroot min"; echo "$MIN_OUTPUT"; exit 1;
	}
	echo "$MIN_OUTPUT" | grep -q "MIN_OK" || { echo "FAIL: unexpected min output"; echo "$MIN_OUTPUT"; exit 1; }
	echo "$MIN_OUTPUT" | grep -q "NO_DPKG" || { echo "FAIL: dpkg unexpectedly present in min image"; echo "$MIN_OUTPUT"; exit 1; }
	echo "$MIN_OUTPUT"

	echo "=== PHASE: disk-image check (base-ext4) ==="
	# Pull the harvested image blob out of the cache and confirm it is a valid
	# ext4 holding the rootfs — proving the type script ran in-container and the
	# output was harvested from the staging namespace. Checked from outside any
	# container with host tooling only. The build targets the host arch by
	# default, so resolve the output path for that arch rather than hard-coding one.
	ARCH=$(dpkg --print-architecture 2>/dev/null || echo amd64)
	IMG_PATH=$("$GLBX" build --cache "$CACHE_DIR" --conf-dir "$STAGING_DIR" --stub "$STUB" \
		--output-path "image:base-ext4:$ARCH" image 2>/dev/null) || {
		echo "FAIL: could not resolve base-ext4 image output path"; exit 1;
	}
	[ -f "$IMG_PATH" ] || { echo "FAIL: image blob $IMG_PATH missing"; exit 1; }
	FILE_OUT=$(file -b "$IMG_PATH")
	echo "image: $IMG_PATH"
	echo "file:  $FILE_OUT"
	echo "$FILE_OUT" | grep -qi "ext[234] filesystem" || {
		echo "FAIL: base-ext4 image is not reported as an ext filesystem"; exit 1;
	}
	# When debugfs is available, assert the rootfs landed in the filesystem.
	if command -v debugfs >/dev/null 2>&1; then
		LS_OUT=$(debugfs -R 'ls /' "$IMG_PATH" 2>/dev/null) || true
		echo "$LS_OUT" | grep -q "usr" || { echo "FAIL: /usr not found in ext4 image"; echo "$LS_OUT"; exit 1; }
		echo "debugfs ls / contains expected top-level entries"
	fi
}

# legacy-builder compat mode over the synthetic feature tree in
# templates/legacy-builder: the default build already produced the flavors.yml
# disk; check the rootfs and disk outputs, key canonicalization, and that
# edits are scoped to the phase that stages them.
phase_legacy() {
	echo "=== PHASE: legacy-builder compat ==="
	local arch cname rootfs_key disk_key gl=("$GLBX" build --cache "$CACHE_DIR" --conf-dir "$STAGING_DIR" --stub "$STUB")
	arch=$(dpkg --print-architecture 2>/dev/null || echo amd64)
	cname=e2eplat-e2ebase
	rootfs_key="legacy-builder-rootfs:$cname:$arch"
	disk_key="legacy-builder-disk:$cname:$arch"
	local base="$cname-$arch-untagged-local"

	local rootfs_id disk_id alias_out
	rootfs_id=$("${gl[@]}" --print-id "$rootfs_key" 2>/dev/null) || { echo "FAIL: print-id $rootfs_key"; exit 1; }
	disk_id=$("${gl[@]}" --print-id "$disk_key" 2>/dev/null) || { echo "FAIL: print-id $disk_key"; exit 1; }
	echo "legacy rootfs identity: $rootfs_id"
	echo "legacy disk identity:   $disk_id"

	# A non-canonical cname (the flag is already included by the element)
	# resolves to the same node, with a notice.
	alias_out=$("${gl[@]}" --print-id "legacy-builder-disk:${cname}_e2eflag:$arch" 2>&1) || { echo "FAIL: print-id of non-canonical key"; echo "$alias_out"; exit 1; }
	echo "$alias_out" | grep -q "using canonical key $disk_key" || { echo "FAIL: no canonical-key notice"; echo "$alias_out"; exit 1; }
	echo "$alias_out" | grep -qx "$disk_id" || { echo "FAIL: non-canonical key resolved to another identity"; echo "$alias_out"; exit 1; }

	local outs
	outs=$("${gl[@]}" --list-outputs "$rootfs_key" 2>/dev/null) || { echo "FAIL: list-outputs $rootfs_key"; exit 1; }
	for o in "$base.tar.gz" "$base.manifest" "$base.release"; do
		echo "$outs" | grep -qxF "$o" || { echo "FAIL: rootfs output $o missing"; echo "$outs"; exit 1; }
	done
	outs=$("${gl[@]}" --list-outputs "$disk_key" 2>/dev/null) || { echo "FAIL: list-outputs $disk_key"; exit 1; }
	for o in "$base.raw" "$base.qcow2" "$base.requirements"; do
		echo "$outs" | grep -qxF "$o" || { echo "FAIL: disk output $o missing"; echo "$outs"; exit 1; }
	done

	# rootfs content: file.include, exec.config (with the BUILDER_* env),
	# the flag's exec.config and file.exclude, exec.post, the pass-2 package.
	local tarball listing check
	tarball=$("${gl[@]}" --output-path "$rootfs_key" "$base.tar.gz" 2>/dev/null)
	listing=$(tar -tzf "$tarball")
	for f in etc/e2e/marker etc/e2e/config etc/e2e/flag etc/e2e/post usr/bin/dpkg usr/bin/bash; do
		echo "$listing" | grep -qxF "$f" || { echo "FAIL: $f missing from the legacy rootfs"; exit 1; }
	done
	if echo "$listing" | grep -q "^usr/share/doc/.\|^builder/\|^pkgs/"; then
		echo "FAIL: excluded or staging paths in the legacy rootfs"; echo "$listing" | grep "^usr/share/doc/.\|^builder/\|^pkgs/" | head; exit 1
	fi
	check=$(tar -xzOf "$tarball" etc/e2e/config)
	[ "$check" = "$cname e2eplat,_e2eflag,e2ebase" ] || { echo "FAIL: unexpected exec.config output: $check"; exit 1; }
	grep -q "^dpkg " "$("${gl[@]}" --output-path "$rootfs_key" "$base.manifest" 2>/dev/null)" || { echo "FAIL: dpkg not in .manifest"; exit 1; }
	grep -qx 'uefi=false' "$("${gl[@]}" --output-path "$disk_key" "$base.requirements" 2>/dev/null)" || { echo "FAIL: .requirements"; exit 1; }

	# The disk: a GPT image whose ROOT partition is an ext4 holding the rootfs
	# (with the fstab the built-in raw path wrote), and its qcow2 conversion.
	local raw qcow2 start sectors part
	raw=$("${gl[@]}" --output-path "$disk_key" "$base.raw" 2>/dev/null)
	qcow2=$("${gl[@]}" --output-path "$disk_key" "$base.qcow2" 2>/dev/null)
	file -b "$qcow2" | grep -qi "qemu qcow" || { echo "FAIL: qcow2 output is not a qcow2 image"; file -b "$qcow2"; exit 1; }
	if command -v sfdisk >/dev/null 2>&1 && command -v debugfs >/dev/null 2>&1; then
		read -r start sectors < <(sfdisk -d "$raw" | sed -n 's/.*start= *\([0-9]*\), *size= *\([0-9]*\).*name="ROOT".*/\1 \2/p')
		[ -n "${start:-}" ] || { echo "FAIL: no ROOT partition in the raw disk"; sfdisk -d "$raw"; exit 1; }
		part="$WORK_DIR/root.ext4"
		dd if="$raw" of="$part" bs=512 skip="$start" count="$sectors" status=none
		debugfs -R 'cat /etc/e2e/marker' "$part" 2>/dev/null | grep -q "included by e2ebase" || { echo "FAIL: rootfs not in the ROOT partition"; exit 1; }
		debugfs -R 'cat /etc/fstab' "$part" 2>/dev/null | grep -q "^LABEL=ROOT" || { echo "FAIL: /etc/fstab not written"; exit 1; }
		rm -f "$part"
		echo "raw disk: ROOT partition holds the rootfs"
	fi

	# Phase scoping: a README edit changes nothing; an edit to a file only the
	# image phase stages (via builder.requires) changes the disk but leaves
	# the rootfs identity, and so its cached build, untouched.
	local feat="$STAGING_DIR/legacy-builder/features/e2eplat"
	cp "$feat/README.md" "$WORK_DIR/README.md.orig"
	cp "$feat/qcow2.opts" "$WORK_DIR/qcow2.opts.orig"
	echo "edited" >> "$feat/README.md"
	[ "$("${gl[@]}" --print-id "$rootfs_key" 2>/dev/null)" = "$rootfs_id" ] || { echo "FAIL: README edit changed the rootfs identity"; exit 1; }
	[ "$("${gl[@]}" --print-id "$disk_key" 2>/dev/null)" = "$disk_id" ] || { echo "FAIL: README edit changed the disk identity"; exit 1; }
	echo "compat=0.10" > "$feat/qcow2.opts"
	[ "$("${gl[@]}" --print-id "$rootfs_key" 2>/dev/null)" = "$rootfs_id" ] || { echo "FAIL: image-phase edit changed the rootfs identity"; exit 1; }
	[ "$("${gl[@]}" --print-id "$disk_key" 2>/dev/null)" != "$disk_id" ] || { echo "FAIL: image-phase edit left the disk identity"; exit 1; }
	"${gl[@]}" --target "$disk_key" --no-recurse || { echo "FAIL: rebuild of the disk on a cached rootfs"; exit 1; }
	cp "$WORK_DIR/README.md.orig" "$feat/README.md"
	cp "$WORK_DIR/qcow2.opts.orig" "$feat/qcow2.opts"
	echo "legacy-builder: outputs, canonicalization and phase scoping OK"
}

case "$PHASE" in
	import|lockfile) phase_prepare ;;
	graph)           phase_prepare; phase_graph ;;
	build)           phase_prepare; phase_graph; phase_build ;;
	verify|all)      phase_prepare; phase_graph; phase_build; phase_verify; phase_legacy
	                 echo "=== ACCEPTANCE COMPLETE: image built entirely from source ===" ;;
	*) echo "Unknown phase: $PHASE"; echo "Usage: $0 [import|graph|build|verify|all]"; exit 1 ;;
esac
