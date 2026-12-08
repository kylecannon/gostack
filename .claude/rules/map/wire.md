---
paths:
  - "internal/protocol/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 75255ca84f137f929398553ab00380d783ace883
---
# Wire layer and codegen
AWS wire codecs, and a generator writing each service's types, dispatcher and codecs from vendored botocore specs.
- Entry points: `codegen/cmd/gostack-codegen/main.go` `config.go`, `model.go`, `mockshapes.go` (`-mockshapes`); `codegen/spec/{load,patch}.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS, STS, IAM, SES forms;
    - `awsjson`: every json 1.0 and 1.1 service (SQS too);
    - `rest`: `awsjson` for Lambda's rest-json, `restxml` for S3 (`restjson/` is fixtures);
    - `awschunked`.
  - Top-level files (`charge.go`, `in-flight.go`, `max-body.go`, `raise-body.go`, `reserve-heap.go`, `dense-queue.go`) account body size and decode memory; `RaiseBody` lifts the cap for Lambda zips. No cbor, ec2 or event-stream.
  - `RawMembers` keeps an input member as json (`awsjson/raw.go`).
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` and applies the RFC 6902 patches in `specs/localstack/spec-patches.json`. SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go` (the interface, and `Unimplemented` answering NotImplemented), `errors.go`, validation and REST routes.
  - `make gen` generates `GEN_SERVICES` (every registered service), conformance tests from `testdata/botocore`, and with `-mockshapes` `internal/service/stepfunctions/asl/mockshape/shapes_gen.go`. `make gen-check` fails on a diff or untracked file in the generated dirs.
- Touches:
  - Providers in `internal/service/<svc>` implement the generated interfaces (`<svc>.Serve`).
  - Dispatchers use these codecs, `internal/awserr`.
  - The gateway calls the dispatchers.
- Watch out:
  - Files under `internal/api/**` with the DO NOT EDIT header are generated, as are the `fixturegen_test` dirs; the unmarked `*_test.go` there are hand-written. Change codegen or the patches, then `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's `IMPLEMENTATION_COVERAGE.md` (`specs/moto/`, at the moto-ext tag), needs the network and a LocalStack checkout, writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer; read `awsjson/doc.go` first.
