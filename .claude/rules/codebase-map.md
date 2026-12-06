# gostack codebase map

One Go binary replacing the LocalStack Community container: AWS wire protocols on port 4566, per-account and per-region state, persisted under localstack-persist's `PERSIST_*` contract. Fourteen services, registered in `cmd/gostack/services.go`.

## Areas

- server: binary, gateway, routing, inproc client, `/_gostack`. `map/server.md`
- wire: codecs, codegen, `internal/api`, specs. `map/wire.md`
- state: account bundles, persistence, blob stores. `map/state.md`
- messaging: SQS, SNS. `map/messaging.md`
- s3: S3. `map/s3.md`
- dynamodb: DynamoDB and Streams. `map/dynamodb.md`
- keys-and-config: KMS, Secrets Manager, SSM, STS. `map/keys-and-config.md`
- iam: roles and policies, never enforced. `map/iam.md`
- ses: SES v1 and its mailbox. `map/ses.md`
- logs: CloudWatch Logs and `internal/logsink`. `map/logs.md`
- stepfunctions: state machines and the ASL validator. `map/stepfunctions.md`
- lambda: functions, versions, aliases, Invoke in Docker (`internal/container`). `map/lambda.md`
- parity: pytest oracle, ledger, differential harness. `map/parity.md`
- bench: system bench, CI gate. `map/bench.md`
- build: Makefile, images, CI, scripts. `map/build.md`

## Key flows

- AWS request: `internal/gateway` -> `internal/route` Detect -> `internal/api/<svc>` dispatch -> `internal/service/<svc>` -> MarkDirty -> `internal/persist` flush.
- Cross-service calls (SNS, SES, S3, DynamoDB, SSM, STS, Lambda, Step Functions to another service): `internal/inproc` -> the same handler chain.
- Startup: `cmd/gostack/start.go` providers -> `persist.New` -> Load -> listen -> hooks -> `Ready.`.
- New operation: `specs/` -> `make gen` -> `internal/api/<svc>` interface -> `internal/service/<svc>` handler.
- Parity: `make image` -> `make parity` -> `parity/ledger` -> `make features`.

## Commands

`AGENTS.md` lists the make targets; `parity-diff`, `bench-ab`, `bench-build`, `bench-select` are only in the `Makefile`. Rules are in `docs/standards.md` and `docs/architecture.md`.

Working in an area that has a card in `.claude/rules/map/`, or editing that card by hand: check the card against `git diff <verified-at> -- <its paths>` yourself, never asking the person; correct only a line that no longer holds and set `verified-at` to `git rev-parse HEAD` in the same commit as your change, under 2.5 KB; a card that still holds is recorded with the codebase-mapper plugin's `record_check` tool and nothing is committed for it; never make a commit only to move `verified-at`, which need not name the commit it sits in; never stamp a card nobody checked.
