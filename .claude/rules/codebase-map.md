# gostack codebase map

gostack is a single Go binary that replaces the LocalStack Community container: it answers the AWS wire protocols on port 4566, keeps per-account and per-region state, and persists it under localstack-persist's `PERSIST_*` contract. Thirteen services are registered: sqs, sts, s3, dynamodb, dynamodbstreams, kms, sns, secretsmanager, ssm, iam, ses, logs, lambda.

## Areas

- server: the binary, gateway, routing, request context, inproc client, `/_gostack` API. `map/server.md`
- wire: AWS protocol codecs, codegen, generated `internal/api`, vendored specs. `map/wire.md`
- state: per-account state bundles, the persistence engine, blob stores. `map/state.md`
- messaging: SQS and SNS. `map/messaging.md`
- s3: S3 buckets, objects, multipart, notifications. `map/s3.md`
- dynamodb: DynamoDB engine and DynamoDB Streams. `map/dynamodb.md`
- keys-and-config: KMS, Secrets Manager, SSM, STS. `map/keys-and-config.md`
- iam: IAM roles and managed policies, stored and never enforced. `map/iam.md`
- ses: SES v1, its mailbox and event destinations. `map/ses.md`
- logs: CloudWatch Logs groups, streams and events, and `internal/logsink`. `map/logs.md`
- lambda: Lambda's control plane: functions, versions, aliases, tags, packages. `map/lambda.md`
- parity: LocalStack's pytest oracle, the ledger, the differential harness. `map/parity.md`
- bench: system benchmark, CI benchmark gate, `docs/benchmarks.md`. `map/bench.md`
- build: Makefile, images, CI workflows, scripts. `map/build.md`

## Key flows

- AWS request: `internal/gateway` middleware -> `internal/route` Detect -> generated `internal/api/<svc>` dispatch and codec -> `internal/service/<svc>` provider -> MarkDirty -> `internal/persist` flush.
- Cross-service call (SNS to SQS and SES, SES to SNS, S3 to SNS/SQS/Lambda, S3 and DynamoDB to KMS, SSM to Secrets Manager, STS to IAM, Lambda to S3): `internal/inproc` client -> the same gateway handler chain.
- Startup: `cmd/gostack/start.go` providers -> `persist.New` -> Load -> bind -> listen -> start and ready hooks -> `Ready.`.
- New operation: botocore spec in `specs/` -> `make gen` -> generated interface in `internal/api/<svc>` -> handler in `internal/service/<svc>`.
- Parity: `make image` -> `make parity GOSTACK_IMAGE=gostack:dev` (LocalStack's pytest against the container) -> `parity/ledger` -> `make features` -> `docs/features.md`.

## Commands

`AGENTS.md` lists the everyday make targets; `parity-diff`, `bench-ab`, `bench-build` and `bench-select` are only in the `Makefile`. Rules for code, tests and benchmarks are in `docs/standards.md`; the parity oracle, layout and persistence contract are in `docs/architecture.md`.

Working in an area that has a card in `.claude/rules/map/`, or editing that card by hand: check the card against `git diff <verified-at> -- <its paths>` yourself, never asking the person; correct only a line that no longer holds and set `verified-at` to `git rev-parse HEAD` in the same commit as your change, under 2.5 KB; a card that still holds is recorded with the codebase-mapper plugin's `record_check` tool and nothing is committed for it; never make a commit only to move `verified-at`, which need not name the commit it sits in; never stamp a card nobody checked.
