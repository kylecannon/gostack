---
paths:
  - "internal/protocol/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 555e73a3411534f3440b27ab1764687d211e54f2
---
# Wire layer and codegen
AWS wire codecs, and a generator writing each service's code from vendored botocore specs.
- Entry points: `codegen/cmd/gostack-codegen/main.go` `config.go` and `model.go`; `codegen/spec/load.go` and `patch.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS, STS, IAM, SES forms;
    - `awsjson`: json 1.0 and 1.1, DynamoDB, KMS, SSM, Secrets Manager, Logs, Step Functions;
    - `rest`, with `awsjson` for Lambda's rest-json and `restxml` for S3 (`restjson/` is fixtures only);
    - `awschunked`.
  - Top-level files (`charge.go`, `in-flight.go`, `max-body.go`, `raise-body.go`, `reserve-heap.go`, `dense-queue.go`) account body size and decode memory; `RaiseBody` lifts the cap for Lambda zips. No cbor, ec2, event-stream.
  - `RawMembers` keeps an input member as json (`awsjson/raw.go`): `PutItemInput.ItemJSON`.
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` patched by `specs/localstack/spec-patches.json` (RFC 6902). SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go` (the interface and an `Unimplemented` answering 501), `errors.go`, `model.go` (the client model `internal/protocol/model` parses), validation and REST routes.
  - `make gen` generates `GEN_SERVICES` (every registered service) and conformance tests from `testdata/botocore`. `make gen-check` fails on a diff or untracked file in the generated dirs.
- Touches:
  - Providers in `internal/service/<svc>` implement the generated interfaces (`<svc>.Serve`).
  - Dispatchers use these codecs and `internal/awserr`.
  - The gateway (server card) calls the dispatchers.
- Watch out:
  - Files under `internal/api/**` with the DO NOT EDIT header are generated, as are the `fixturegen_test` dirs; the unmarked `*_test.go` there are hand-written. Change codegen or the spec patches, then `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's `IMPLEMENTATION_COVERAGE.md` (`specs/moto/`, at the moto-ext tag), needs the network and a LocalStack checkout, and writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer; read `awsjson/doc.go` first.
