---
paths:
  - "parity/**"
  - "docs/features.md"
  - "docs/parity.md"
verified-at: 363102900e2411dd40a762e19bf99b135d67b522
---
# Parity oracle and differential harness
Runs LocalStack's own pytest suite against a gostack container and keeps a per-test ledger. Also holds the Go differential harness, which sends the same SDK calls to gostack and LocalStack and compares the answers.
- Entry points: `parity/run.sh` (modes gostack, localstack, runner, collect); `parity/pytest_gostack.py` (config bridge); `parity/ledger.py` (merge, check, prune, uncommitted); `parity/features.py`; `parity/diff/main.go`, `service.go`, `corpus.go`, `normalize.go`, `known.go`.
- How it works:
  - `run.sh` runs the runner image (`parity/runner/Dockerfile`) with `--network container:<target>`, so the suite's fixed `localhost:4566` reaches the target.
  - With `GOSTACK_PARITY_BRIDGE=1`, the plugin posts each patched LocalStack config change to the target's `/_localstack/config`.
  - Data: ledger rows `parity/ledger/<svc>.json`; exclusions `parity/exclusions/<svc>.yaml`; reviewed demotions `parity/demotions.yaml`.
  - `make parity-check` runs the Python unit tests, then `ledger.py check`: it fails when a test that passed at the base now fails and is not a reviewed demotion.
  - `features.py` writes `docs/features.md` from the ledger, `features-services.json` and `Test_featureFacts` facts.
  - `make parity-diff` runs `go run ./parity/diff` on every registered service (`SERVICES` narrows it) against the gostack and LocalStack images.
    - `<svc>.go` registers corpus, rules, client and warm-up; cases in `<svc>-cases*.go`, DynamoDB's generated ones in `dynamodb-gen*.go`. Today `dynamodb`, `sns`, `kms`.
    - Tests serve an in-process gostack from `<svc>_internal_test.go`; the binary imports no gostack package.
    - Rules engine `normalize.go`, XML bodies `xml.go`. Known differences: `known/<svc>.yaml`. One without an allowed reason is a gostack bug to fix.
- Touches: Docker; `../localstack` pinned at 8b9a79f; `docs/parity.md`, `docs/features.md`; the server card.
- Watch out:
  - `run.sh` refuses a LocalStack checkout that is dirty or not at the pin.
  - A narrowed run (`SERVICES`, `-k`) rewrites only the rows it ran.
  - In parity-diff, a transport error or timeout stops the run, keeping finished services in the report.
  - A `fact` is a within-side check, compared like a call but not counted as one. A case's `Cross` (`cross.go`) runs after both bodies, given the peer's session.
  - Replay a generated case with `-case gen/<lang> -seed N`.
