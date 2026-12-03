---
paths:
  - "parity/**"
  - "docs/features.md"
  - "docs/parity.md"
verified-at: e164c6f7ec6a44697c34e0b7c7b36f0161d4efbe
---
# Parity oracle and differential harness
LocalStack's pytest suite against a gostack container, into a per-test ledger; a Go harness compares both servers' answers to one set of SDK calls.
- Entry points: `parity/run.sh` (modes gostack, localstack, runner, collect); `parity/pytest_gostack.py` (config bridge); `parity/ledger.py` (merge, check, prune, uncommitted); `parity/features.py`; `parity/localstack_operations.py`; `parity/diff/main.go`, `service.go`, `corpus.go`, `normalize.go`, `known.go`.
- How it works:
  - `run.sh` runs the runner image (`parity/runner/Dockerfile`) in `--network container:<target>`, so `localhost:4566` reaches the target.
  - `GOSTACK_PARITY_BRIDGE=1`: the plugin posts each patched config change to the target's `/_localstack/config`.
  - Data: ledger rows `parity/ledger/<svc>.json`; exclusions `parity/exclusions/<svc>.yaml`; reviewed demotions `parity/demotions.yaml`.
  - `make parity-check` runs the Python unit tests, then `ledger.py check`: a test that passed at the base and now fails fails it, unless a reviewed demotion.
  - `features.py` writes `docs/features.md` from the ledger, `features-services.json`, `Test_featureFacts` facts and `features-localstack.json` (`make features-localstack`, from `../localstack` and `specs/moto`).
  - `make parity-diff` runs `go run ./parity/diff` on every registered service (`SERVICES` narrows it) against the gostack and LocalStack images.
    - `<svc>.go` registers corpus, rules, client and warm-up; cases in `<svc>-cases*.go`, DynamoDB's generated ones in `dynamodb-gen*.go`. Today `dynamodb`, `sns`, `kms`.
    - Tests serve an in-process gostack from `<svc>_internal_test.go`; the binary imports no gostack package.
    - Rules engine `normalize.go`, XML bodies `xml.go`. Known differences: `known/<svc>.yaml`. One without an allowed reason is a gostack bug to fix.
- Touches: Docker; `../localstack` at 8b9a79f; `docs/parity.md`, `docs/features.md`; server card.
- Watch out:
  - `run.sh` refuses a LocalStack checkout that is dirty or not at the pin.
  - A narrowed run (`SERVICES`, `-k`) rewrites only the rows it ran.
  - parity-diff: a transport error or timeout stops the run; finished services stay in the report.
  - A `fact` is a within-side check, compared like a call, not counted as one. A case's `Cross` (`cross.go`) runs after both bodies with the peer's session.
  - Replay a generated case with `-case gen/<lang> -seed N`.
