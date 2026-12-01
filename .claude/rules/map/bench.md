---
paths:
  - "bench/**"
  - "docs/benchmarks.md"
verified-at: a052501367d4945c9942fa15ef9f16405779b780
---
# Benchmarks
The system benchmark (container workloads against gostack, gostack-slim and LocalStack), the CI regression gate, the committed results, and the generated `docs/benchmarks.md`.
- Entry points: `bench/main.go` (subcommands), `doc.go`, `run.go`, `workload.go`, `page.go`, `gate.go`, `compare.go`, `accepted.go`.
- How it works:
  - Workloads per service live in `dynamodb.go`, `s3.go`, `sns.go`, `sqs.go`, `kms.go` and `secrets.go`, plus `largetable.go` and `firstuse.go`.
  - `make bench-system` runs `go run ./bench run` and writes `bench/results/<date>-<sha>.{json,md}`. It compares against the newest result from the same host (`run -compare-dir`). The quick and large profiles write under `bin/` instead.
  - `make benchmarks` writes `docs/benchmarks.md` from `bench/results` (`page.go`). `make benchmarks-check` fails on a diff; CI's lint job runs it.
  - Go micro-benchmarks in CI:
    - `bench select` picks the packages whose test binary differs between base and head, packed into shards.
    - `make bench-ab` interleaves base and head runs.
    - `bench join` merges the shard outputs.
    - `benchstat` feeds `bench gate`, with tier limits from `headline.yaml` and accepted regressions from `accepted.yaml`.
- Touches: Docker; the LocalStack image the parity card uses; `docs/benchmarks.md`; `docs/standards.md` (Benchmarks, Gate tiers); `.github/workflows/bench.yml`, `bench-system.yml` (scheduled and manual) and `bench-system-pr.yml` (the pull request gate).
- Watch out:
  - A `headline.yaml` entry that matches no row of its package fails the gate.
  - `bench-ab` and `bench-select` run `bench-build` with `-C <tree>`, so each tree builds with its own pinned toolchain.
  - `BENCH_SHARD_LIMIT` must match the shard job timeout in `bench.yml`.
  - Nothing in the product imports `bench`.
