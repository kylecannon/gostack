---
paths:
  - "internal/protocol/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 8d70e41abb08abd41e7c64539b4292cc89fff5c5
---
# Wire layer and codegen
The AWS wire codecs, plus a generator that reads vendored botocore specs and writes each service's types, dispatcher and codecs.
- Entry points: `codegen/cmd/gostack-codegen/main.go` (flags `-services`, `-fixtures`, `-out`), `config.go` and `model.go`; `codegen/spec/load.go` and `patch.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS, STS and SES forms;
    - `awsjson`: json 1.0 and 1.1, used by DynamoDB, KMS, SSM and Secrets Manager;
    - `rest` and `restxml`: S3 is rest-xml (`restjson/` holds only generated fixtures);
    - `awschunked`.
  - The top-level files (`reserve-heap.go`, `dense-queue.go`, `max-body.go`, `decode-budget.go`) do the shared body-size and decode-memory accounting. No cbor, ec2 or event-stream codec exists.
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` and applies the RFC 6902 patches in `specs/localstack/spec-patches.json`. SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go`, `errors.go`, validation and REST routes. `operations.go` holds the interface and an `Unimplemented` struct that answers NotImplemented.
  - `make gen` generates `GEN_SERVICES` (`Makefile`: sts, sqs, s3, dynamodb, dynamodbstreams, sns, kms, secretsmanager, ssm, ses). It also writes conformance tests from `testdata/botocore`. `make gen-check` fails on any diff or untracked file under the generated dirs.
- Touches:
  - Service providers in `internal/service/<svc>` implement the generated interfaces and are served through `<svc>.Serve(impl, w, ctx)`.
  - The dispatchers use the codecs here and `internal/awserr`.
  - The gateway (server card) calls them.
- Watch out:
  - Files under `internal/api/**` with the DO NOT EDIT header are generated, as are the `fixturegen_test` dirs; the unmarked `*_test.go` there are hand-written. Change the codegen or the spec patches, then run `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's `IMPLEMENTATION_COVERAGE.md` (`specs/moto/`, at the moto-ext tag), needs the network and a LocalStack checkout, and writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer. Read `awsjson/doc.go` first.
