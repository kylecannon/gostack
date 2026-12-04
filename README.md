# gostack

> [!WARNING]
> gostack is in active development. Behaviour, configuration, the internal
> `/_gostack` API and the on-disk persistence format can change drastically
> between commits, with no migration path. No release has been published yet.
> Don't rely on it for anything you can't rebuild from scratch.

gostack is a Go reimplementation of LocalStack Community. It speaks the same
AWS APIs on port 4566, reads the same environment variables, and keeps state
under the same `PERSIST_*` contract as gresau/localstack-persist, so an
existing compose file works after one line changes.

Status: pre-alpha. Twelve of LocalStack's services have code: CloudWatch Logs,
DynamoDB, DynamoDB Streams, IAM, KMS, Lambda, S3, Secrets Manager, SNS, SQS,
SSM and STS. For DynamoDB, DynamoDB Streams, KMS, SQS, SSM and STS, every
LocalStack test that LocalStack itself passes also passes against gostack,
except the exclusions in `parity/exclusions/`. S3, SNS and Secrets Manager fail
only tests that need a Lambda operation gostack does not serve yet, such as
`AddPermission` or `Invoke`. Lambda serves its control plane (functions,
versions, aliases and tags) and invokes nothing. IAM stores the roles and
policies that Lambda and Step Functions tests create, and the users and access
keys STS's tests create, and enforces none of them. CloudWatch Logs serves log
groups, streams and events. Some operations still answer 501.
[docs/features.md](docs/features.md) lists each service's status and
operations, and [docs/parity.md](docs/parity.md) has the test numbers. No other
service exists yet.

## Drop-in usage

```yaml
services:
  aws:
    image: ghcr.io/kylecannon/gostack # was localstack/localstack
    ports:
      - "4566:4566"
```

`GET /_gostack/health` is the liveness probe. `GET /_gostack/ready` is the
readiness probe and waits for the `ready.d` hooks to finish.
`/_localstack/health` also works and returns LocalStack's response shape.

## Building

```
make fmt lint test build
```

The Makefile sets the Go toolchain from `go.mod`. Editors and gopls need
`export GOTOOLCHAIN=$(make -s toolchain)` to use the same one.
`docs/standards.md` lists the gates.

## Documentation

- [docs/architecture.md](docs/architecture.md): parity oracle, layout, HTTP
  stack, internal API, container and persistence contract, dependencies.
- [docs/standards.md](docs/standards.md): code, test and benchmark rules, and
  the gates.
- [docs/compat.md](docs/compat.md): the environment variables gostack reads.
- [docs/features.md](docs/features.md): what each service has built and what
  answers 501 (generated).
- [docs/parity.md](docs/parity.md): parity with LocalStack, per service
  (generated).

## License

MIT. See [LICENSE](LICENSE). The vendored API definitions, test fixtures and
the behaviour gostack follows come from botocore, LocalStack, moto and
localstack-persist, all Apache-2.0: see [NOTICE](NOTICE) and
[LICENSES/Apache-2.0.txt](LICENSES/Apache-2.0.txt). Both images carry LICENSE,
NOTICE and the licence of every Go module in the binary under
`/usr/share/licenses/gostack`.

gostack is not affiliated with or endorsed by LocalStack, and "LocalStack" is
a trademark of its owners.
