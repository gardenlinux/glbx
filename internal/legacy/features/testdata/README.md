# testdata

- `gl-features/` mirrors, from gardenlinux `features/` at commit `bd5da2ec`, only
  what the pure resolver/evaluator/plan tests read: every `info.yaml`, every
  `pkg.include`/`pkg.exclude`, every `image*`/`convert.*` script and the
  `fstab`/`fstab.mod` files.
- `golden.json` is the builder's own `parse_features` output over that mirror,
  regenerated with `python3 gen-golden.py <builder checkout> <gardenlinux checkout>`
  (needs python3-yaml and python3-networkx).
