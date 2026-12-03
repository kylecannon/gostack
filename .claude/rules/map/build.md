---
paths:
  - "/Makefile"
  - "/go.mod"
  - "/.agentic-quality"
  - "docker/**"
  - ".github/workflows/**"
  - "scripts/**"
  - "tools/**"
  - "/.golangci.yml"
verified-at: 2f7bddfa6355e6c08ad77f3519b151a0e18b161a
---
# Build, images and CI
The Makefile that pins the Go toolchain, the two images, CI workflows, scripts and the golangci-lint module.
- Entry points: `Makefile`, `docker/Dockerfile` (full), `docker/Dockerfile.slim`, `.github/workflows/{ci,parity,bench,bench-system,bench-system-pr,fuzz,release}.yml`, `scripts/{go-packages,smoke,writeback-fault,collect-licenses,check-licenses}.sh`, `tools/go.mod`, `.golangci.yml`.
- How it works:
  - The Makefile reads the toolchain from `go.mod` and exports `GOTOOLCHAIN`. It refuses to run when `go.mod` pins none. Lint runs as `go tool -modfile=tools/go.mod golangci-lint`.
  - `ci.yml` jobs:
    - lint: fmt --diff, tidy-check, gen-check, features-check, benchmarks-check, fix-check, lint, vulncheck;
    - test: `make test`;
    - parity-ledger: `make parity-check`;
    - build.
  - `parity.yml` builds the image and runs `make parity` for the services the change touches, then `make parity-check` and `ledger.py uncommitted`; localstack-operations runs `make features-localstack-check` per PR.
  - `fuzz.yml` runs `make fuzz` on a schedule. `release.yml` builds both images natively per arch and publishes only from main (`:edge`, `:sha-<7>`) and `v*` tags (`:<version>`, `:latest`, `:slim`); `:latest` and `:slim` move only on a tag.
  - `go-packages.sh` maps files to packages for the pre-commit gate.
  - `make smoke IMAGE=<ref>` runs the README compose block: health, ready, `SMOKE_VERSION`, a call per service, state across a kill. Full uses its awslocal, slim `amazon/aws-cli`.
  - `make licenses-check`: both images hold LICENSE, NOTICE and a licence per build-info module, laid out by `collect-licenses.sh` under `/usr/share/licenses/gostack`.
  - `scripts/writeback-fault.sh`: persistence tests in a privileged container.
- Pins: Dockerfile FROM and syntax digests, hashed `docker/requirements.txt`, actions by SHA.
- Touches: every area through make targets; `go.mod`; the wire card (`gen`, `gen-check`).
- Watch out:
  - Run Go through `make`. A bare `go` may pick the wrong toolchain; CI's `setup-go` sets `GOTOOLCHAIN=local`, which the Makefile overrides.
  - `GEN_SERVICES` in the Makefile must match `codegen/cmd/gostack-codegen/config.go`.
  - `CI=true` skips the features refresh after parity.
  - `parity-diff` builds the image only when `GOSTACK_IMAGE` is left at its default.
