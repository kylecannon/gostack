---
paths:
  - "internal/protocol/**"
  - "internal/pyjson/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 3bf033164d6c9585c1068ec6a3420090de7d4b1b
---
# Wire layer and codegen
AWS wire codecs, and a generator writing each service's code from vendored botocore specs.
- Entry points: `codegen/cmd/gostack-codegen/main.go` `config.go` and `model.go`; `codegen/spec/load.go` and `patch.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS, STS, IAM, SES forms;
    - `awsjson`: every json 1.0 and 1.1 service, SQS too;
    - `rest`, with `awsjson` for Lambda's rest-json and `restxml` for S3 (`restjson/` is fixtures only);
    - `awschunked`; `eventstream`: Lambda's streamed invoke.
  - `client`: botocore as a client (requests from a model, answers back) in `internal/pyjson` values.
  - Top-level files (`charge.go`, `in-flight.go`, `max-body.go`, `raise-body.go`, `reserve-heap.go`, `dense-queue.go`) account body size and decode memory; `RaiseBody` lifts it for Lambda zips. No cbor, ec2.
  - `RawMembers` keeps an input member as json (`awsjson/raw.go`): `PutItemInput.ItemJSON`.
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` patched by `specs/localstack/spec-patches.json`. SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go` (the interface and an `Unimplemented` answering 501), `errors.go`, `model.go` (the unpatched client model), validation and REST routes.
  - `make gen` generates `GEN_SERVICES` (every registered service) and conformance tests from `testdata/botocore`. `make gen-check` fails on a diff or untracked file in the generated dirs.
- Touches:
  - Providers in `internal/service/<svc>` implement the generated interfaces (`<svc>.Serve`).
  - Dispatchers use these codecs and `internal/awserr`; the gateway (server card) calls them.
- Watch out:
  - `internal/api/**` files headed DO NOT EDIT are generated, as are `fixturegen_test` dirs; unmarked `*_test.go` there are hand-written. Change codegen or the spec patches, then `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's coverage (`specs/moto/`), needs the network and a LocalStack checkout, and writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer; read `awsjson/doc.go` first.
