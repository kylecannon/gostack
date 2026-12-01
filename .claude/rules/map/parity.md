---
paths:
  - "parity/**"
  - "docs/features.md"
  - "docs/parity.md"
verified-at: 145d818b098b21f6002e9ef4c20cbe6f3e9d6e37
---
# Parity oracle and differential harness
Runs LocalStack's own pytest suite against a gostack container and keeps a per-test ledger. Also holds the Go differential harness, which sends the same SDK calls to gostack and LocalStack and compares the answers.
- Entry points:
  - `parity/run.sh` (modes gostack, localstack, runner, collect);
  - `parity/pytest_gostack.py` (the config bridge);
  - `parity/ledger.py` (merge, check, prune, uncommitted);
  - `parity/features.py`;
  - `parity/diff/main.go`, `service.go`, `corpus.go`, `normalize.go`, `known.go`.
- How it works:
  - `run.sh` runs the runner image (`parity/runner/Dockerfile`) with `--network container:<target>`, so the suite's fixed `localhost:4566` reaches the target.
  - With `GOSTACK_PARITY_BRIDGE=1`, the plugin posts each monkeypatched LocalStack config change to the target's `/_localstack/config`.
  - Where the data lives:
    - ledger rows: `parity/ledger/<svc>.json`;
    - exclusions: `parity/exclusions/<svc>.yaml` (grammar in `parity/exclusions/README.md`);
    - reviewed demotions: `parity/demotions.yaml`.
  - `make parity-check` runs the Python unit tests, then `ledger.py check`. It fails when a test that passed at the base now fails and is not a reviewed demotion.
  - `features.py` writes `docs/features.md` from the ledger, `features-services.json` and facts written by `Test_featureFacts` in `cmd/gostack`.
  - `make parity-diff` runs `go run ./parity/diff` with `PARITY_DIFF_SERVICES` (default: every registered service) against the gostack image and the LocalStack image.
    - Each service registers itself from `<svc>.go` (`register` in `service.go`): corpus, rules, client, warm-up and in-process server. Hand-written cases live in `<svc>-cases*.go`, DynamoDB's generated ones in `dynamodb-gen*.go`; today `dynamodb`, `sns` and `kms`.
    - Normalize rules live in each service's `<svc>Rules`, each with its reason; the engine is `normalize.go`. XML bodies decode in `xml.go`.
    - Known differences live in `known/<svc>.yaml`. A difference without an allowed reason is a gostack bug to fix, not to list.
- Touches: Docker; the `../localstack` checkout pinned at 8b9a79f; `docs/parity.md` and `docs/features.md`; the server card (registered services).
- Watch out:
  - `run.sh` refuses a LocalStack checkout that is dirty or not at the pin.
  - A narrowed run (`SERVICES`, `-k`) rewrites only the rows it ran.
  - In the differential harness, a transport error, a timeout or an empty case selection stops the run.
  - Replay a generated case with `-case gen/<lang> -seed N`.
