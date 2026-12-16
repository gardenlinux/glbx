#!/usr/bin/env python3
"""Regenerate golden.json: parse_features output for every GL flavor plus odd cases.

Usage: gen-golden.py <builder checkout> <gardenlinux checkout>

Runs the builder's own parse_features (needs python3-yaml and python3-networkx)
against the info.yaml mirror in gl-features/ next to this script, once per target
and output type, with and without --allow-frankenstein. Each case records either
the five outputs or the error (the last stderr line).
"""
import json
import os
import subprocess
import sys

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
FEATURES = os.path.join(HERE, "gl-features")

# Hand-picked combinations beyond flavors.yaml: non-canonical orderings,
# frankenstein (zero and two platforms), exclude conflicts, unknown features.
EXTRA = [
    "aws-_prod-gardener",
    "_prod-gardener-kvm",
    "gardener_prod-kvm",
    "kvm",
    "base",
    "server",
    "_prod",
    "kvm-aws-gardener_prod",
    "kvm-metal",
    "kvm-gardener-firewall",
    "kvm-gardener-_selinux",
    "kvm_usi_legacy",
    "kvm-server_usi_legacy",
    "metal-capi-khost",
    "kvm-nosuchfeature",
    "kvm--_prod",
    "container-pythonDev",
    "kvm-cis-cisPartition",
    "baremetal_pxe",
    "openstack-gardener-metal_prod_usi",
    "aws-gardener_prod_trustedboot_tpm2",
    "kvm_trustedboot_usi",
    "vmware-gardener_prod",
    "lima",
    "gcp-gardener_fips_prod",
]

TYPES = ["cname", "features", "platforms", "elements", "flags"]


def flavor_targets(gl):
    data = yaml.safe_load(open(os.path.join(gl, "flavors.yaml")))
    out = []
    for t in data["targets"]:
        for fl in t.get("flavors") or []:
            feats = fl.get("features") or []
            # flags attach without a separator, as in a cname
            s = t["name"]
            for f in feats:
                s += f if f.startswith("_") else "-" + f
            out.append(s)
    return out


def run(builder, target, frank):
    res = {}
    for typ in TYPES:
        argv = [sys.executable, os.path.join(builder, "builder", "parse_features"),
                "--feature-dir", FEATURES, "--target", target]
        if frank:
            argv.append("--allow-frankenstein")
        argv.append(typ)
        p = subprocess.run(argv, capture_output=True, text=True)
        if p.returncode != 0:
            lines = [l for l in p.stderr.strip().splitlines() if l]
            return {"error": lines[-1] if lines else "exit %d" % p.returncode}
        res[typ] = p.stdout.strip()
    return res


def main():
    builder, gl = sys.argv[1], sys.argv[2]
    targets = []
    for t in flavor_targets(gl) + EXTRA:
        if t not in targets:
            targets.append(t)
    cases = []
    for t in targets:
        for frank in (False, True):
            cases.append({"target": t, "allow_frankenstein": frank, "result": run(builder, t, frank)})
    json.dump(cases, open(os.path.join(HERE, "golden.json"), "w"), indent=1, sort_keys=True)
    print("%d cases" % len(cases))


if __name__ == "__main__":
    main()
