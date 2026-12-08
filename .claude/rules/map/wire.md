---
paths:
  - "internal/protocol/**"
  - "internal/pyjson/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 55b7a2c4e351f157e0e8cb67711b663e207e4b99
---
# Wire layer and codegen
AWS wire codecs, and a generator writing each service's code from vendored botocore specs.
- Entry points: `codegen/cmd/gostack-codegen/main.go`, `config.go`, `model.go`, `mockshapes.go` (`-mockshapes`); `codegen/spec/{load,patch}.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS, STS, IAM, SES forms;
    - `awsjson`: every json 1.0 and 1.1 service (SQS too);
    - `rest`: `awsjson` for Lambda's rest-json, `restxml` for S3 (`restjson/` is fixtures);
    - `awschunked`.
  - `client`: botocore as a client (requests from a client model, answers back), with `internal/pyjson` values.
  - Top-level files (`charge.go`, `in-flight.go`, `max-body.go`, `raise-body.go`, `reserve-heap.go`, `dense-queue.go`) account body size and decode memory; `RaiseBody` lifts it for Lambda zips. No cbor, ec2, event-stream.
  - `RawMembers` keeps an input member as json (`awsjson/raw.go`).
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` patched by `specs/localstack/spec-patches.json`. SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go` (the interface and an `Unimplemented` answering 501), `errors.go`, `model.go` (the unpatched client model), validation and REST routes.
  - `make gen` generates `GEN_SERVICES`, conformance tests from `testdata/botocore`, and `internal/service/stepfunctions/asl/mockshape/shapes_gen.go`. `make gen-check` fails on a diff or untracked file in the generated dirs.
- Touches:
  - Providers in `internal/service/<svc>` implement the generated interfaces (`<svc>.Serve`).
  - Dispatchers use these codecs and `internal/awserr`; the gateway (server card) calls them.
- Watch out:
  - `internal/api/**` files headed DO NOT EDIT are generated, as are `fixturegen_test` dirs; unmarked `*_test.go` there are hand-written. Change codegen or the spec patches, then `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's coverage (`specs/moto/`), needs the network and a LocalStack checkout, writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer; see `awsjson/doc.go`.
