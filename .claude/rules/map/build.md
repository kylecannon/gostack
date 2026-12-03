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
verified-at: 54da927b592a0aa47023233cb4cae4a23c5154bf
---
# Build, images and CI
The Makefile that pins the Go toolchain, the two images, CI workflows, scripts and the golangci-lint module.
- Entry points: `Makefile`, `docker/Dockerfile` (full), `docker/Dockerfile.slim`, `.github/workflows/{ci,parity,bench,bench-system,bench-system-pr,fuzz,release}.yml`, `scripts/{go-packages,smoke,release,writeback-fault,collect-licenses,check-licenses}.sh`, `tools/go.mod`, `.golangci.yml`.
- How it works:
  - The Makefile reads the toolchain from `go.mod` and exports `GOTOOLCHAIN`. It refuses to run when `go.mod` pins none. Lint runs as `go tool -modfile=tools/go.mod golangci-lint`.
  - `ci.yml` jobs:
    - lint: fmt --diff, tidy-check, gen-check, features-check, benchmarks-check, release-check, fix-check, lint, vulncheck;
    - test: `make test`;
    - parity-ledger: `make parity-check`;
    - build.
  - `parity.yml` builds the image and runs `make parity` for the touched services, then `make parity-check` and `ledger.py uncommitted`; localstack-operations runs `make features-localstack-check` per PR.
  - `fuzz.yml` runs `make fuzz` on a schedule. `release.yml` builds both images natively per arch; main publishes `:edge`, a tag `:<version>` after `scripts/release.sh`'s gate and an amd64 `make smoke`; a manual run with `tag` is a dry run.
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
