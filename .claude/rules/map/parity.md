---
paths:
  - "parity/**"
  - "docs/features.md"
  - "docs/parity.md"
verified-at: 87b58605c0bb3e6fbd2d97e34f63e2e0c7ec09a4
---
# Parity oracle and differential harness
Runs LocalStack's pytest suite against a gostack container into a per-test ledger, and the Go differential harness, which sends the same SDK calls to both and compares answers.
- Entry points: `parity/run.sh`; `parity/pytest_gostack.py` (config bridge); `parity/ledger.py`; `parity/features.py`; `parity/diff/main.go`, `service.go`, `corpus.go`, `normalize.go`, `known.go`.
- How it works:
  - `run.sh` runs the runner image (`parity/runner/Dockerfile`) with `--network container:<target>`, so `localhost:4566` reaches the target.
  - With `GOSTACK_PARITY_BRIDGE=1`, the plugin posts each patched LocalStack config change to the target's `/_localstack/config`.
  - Data: ledger `parity/ledger/<svc>.json`; exclusions `parity/exclusions/<svc>.yaml`; reviewed demotions `parity/demotions.yaml`.
  - `make parity-check` runs the Python tests, then `ledger.py check`: fails when a base pass now fails, unless a reviewed demotion.
  - `features.py` writes `docs/features.md` from the ledger, `features-services.json` and `Test_featureFacts` facts.
  - `make parity-diff` runs `./parity/diff` on every registered service (`SERVICES` narrows) against both images.
    - `<svc>.go` registers corpus, rules, client, options type (a call's service), warm-up and `needs` (services its cases call, also warmed and served); cases in `<svc>-cases*.go`, generated in `dynamodb-gen*.go`, `sns-gen-filter.go`. Corpora: dynamodb, sns, kms, secretsmanager, ssm; `sqs` has none (SNS needs it).
    - Each `<svc>_internal_test.go` registers its service's in-process gostack; the binary imports no gostack package.
    - Rules engine `normalize.go`, XML bodies `xml.go`. Known differences: `known/<svc>.yaml`. One without an allowed reason is a gostack bug to fix.
- Touches: Docker; `../localstack` pinned at 8b9a79f; `docs/parity.md`, `docs/features.md`; the server card.
- Watch out:
  - `run.sh` refuses a LocalStack checkout that is dirty or not at the pin.
  - A narrowed run (`SERVICES`, `-k`) rewrites only the rows it ran.
  - In parity-diff, a transport error or timeout stops the run, keeping the finished services in the report; a `-case` matching nothing writes none.
  - A `fact` is a within-side check, compared like a call but not counted as one. A case's `Cross` (`cross.go`) runs after both bodies, given the peer's session.
  - Replay a generated case with `-case <svc>/gen/<lang> -seed N`.
