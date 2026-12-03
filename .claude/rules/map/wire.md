---
paths:
  - "internal/protocol/**"
  - "internal/api/**"
  - "codegen/**"
  - "specs/**"
  - "scripts/vendor-specs.sh"
verified-at: 24e32bdbc0310036ad9f433d0aaaca8cd286320f
---
# Wire layer and codegen
AWS wire codecs, and a generator that writes each service's types, dispatcher and codecs from vendored botocore specs.
- Entry points: `codegen/cmd/gostack-codegen/main.go` (flags `-services`, `-fixtures`, `-out`), `config.go` and `model.go`; `codegen/spec/load.go` and `patch.go`; `internal/protocol/doc.go`.
- How it works:
  - Codecs live under `internal/protocol/`:
    - `query`: SQS, SNS and STS forms;
    - `awsjson`: json 1.0 and 1.1, used by DynamoDB, KMS, SSM and Secrets Manager;
    - `rest` and `restxml`: S3 is rest-xml (`restjson/` holds only generated fixtures);
    - `awschunked`.
  - The top-level files (`reserve-heap.go`, `dense-queue.go`, `max-body.go`, `decode-budget.go`) account body size and decode memory. No cbor, ec2 or event-stream.
  - `RawMembers` leaves an input member as json (`awsjson/raw.go`), as `PutItemInput.ItemJSON`, read through a generated struct holding an `awsjson.RawMember`.
  - Codegen reads `specs/botocore/<svc>/<version>/service-2.json` and applies the RFC 6902 patches in `specs/localstack/spec-patches.json`. SQS query uses `specs/localstack/sqs-query`.
  - Per service it writes types, `codec_json.go` or `codec_query.go`, `dispatch.go`, `operations.go` (the interface and an `Unimplemented` answering NotImplemented), `errors.go`, validation and REST routes.
  - `make gen` generates the `Makefile`'s `GEN_SERVICES`. It also writes conformance tests from `testdata/botocore`. `make gen-check` fails on any change under the generated dirs.
- Touches:
  - Providers in `internal/service/<svc>` implement the generated interfaces (`<svc>.Serve`).
  - Dispatchers use these codecs and `internal/awserr`.
  - The gateway (server card) calls the dispatchers.
- Watch out:
  - Files under `internal/api/**` with the DO NOT EDIT header are generated, as are the `fixturegen_test` dirs; the unmarked `*_test.go` there are hand-written. Change the codegen or the spec patches, then run `make gen`.
  - `specs/**` and `internal/protocol/testdata/botocore/**` change only by re-running `scripts/vendor-specs.sh`, which pins botocore 1.42.59, LocalStack 8b9a79f and moto's `IMPLEMENTATION_COVERAGE.md` (`specs/moto/`, at the moto-ext tag), needs the network and a LocalStack checkout, and writes `specs/SOURCES.lock`.
  - `awsjson` has strict and lenient modes and its own writer; read `awsjson/doc.go` first.
