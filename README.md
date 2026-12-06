# gostack

> [!WARNING]
> gostack is in active development. Behaviour, configuration, the internal
> `/_gostack` API and the on-disk persistence format can change between
> versions. A data folder written by another version is not promised to load
> (see [docs/migrating.md](docs/migrating.md)). Don't rely on it for anything
> you can't rebuild from scratch.

Coming from LocalStack or localstack-persist? Read
[docs/migrating.md](docs/migrating.md) first.

gostack is a Go reimplementation of LocalStack Community. It speaks the same
AWS APIs on port 4566 and keeps state under the same `PERSIST_*` contract as
gresau/localstack-persist, so an existing compose file works after one line
changes. A localstack-persist data folder does not carry over: gostack cannot
read it.

## What it covers

gostack serves fourteen services: DynamoDB, DynamoDB Streams, IAM, KMS,
CloudWatch Logs, Lambda, S3, Secrets Manager, SES, SNS, SQS, SSM, Step
Functions and STS. Lambda stores functions and does not invoke them yet, and
Step Functions stores and validates state machines but runs no executions yet.
No other LocalStack service exists yet, and a call to one answers 501.
[docs/features.md](docs/features.md) lists each service's status and
operations.

Status: pre-alpha. For most services, every LocalStack test that LocalStack
itself passes also passes against gostack, except the exclusions in
`parity/exclusions/`. Step Functions is one exception, since most of its tests
start an execution. IAM and CloudWatch Logs are the others: both store
what other services' tests create and enforce little or nothing, so their
share is lower. Lambda serves its control plane (functions, versions, aliases
and tags) and invokes nothing yet, so Lambda's tests that invoke fail, and so
do the S3, SNS and Secrets Manager tests that need `Invoke` or `AddPermission`.
[docs/parity.md](docs/parity.md) has the numbers per service. Some operations
still answer 501. The variables gostack reads are listed in
[docs/compat.md](docs/compat.md); a variable that is not there is ignored.

## Drop-in usage

```yaml
services:
  aws:
    image: ghcr.io/kylecannon/gostack # was localstack/localstack
    ports:
      - "127.0.0.1:4566:4566"
```

gostack has no authentication: it accepts any credentials. Keep it on a trusted
network, as the compose example does by publishing the port on 127.0.0.1 only.
See [SECURITY.md](SECURITY.md).

Testcontainers users: use the full image with the tag `latest`. A version or
build tag reads as an old LocalStack version to Testcontainers for Java. The
slim image (`latest-slim`) has no shell, so that module cannot start it; use it
only from clients that run the image's own entrypoint. See
[docs/compat.md](docs/compat.md#testcontainers).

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

- [docs/migrating.md](docs/migrating.md): moving from LocalStack or
  localstack-persist.
- [docs/architecture.md](docs/architecture.md): parity oracle, layout, HTTP
  stack, internal API, container and persistence contract, dependencies.
- [docs/standards.md](docs/standards.md): code, test and benchmark rules, and
  the gates.
- [docs/compat.md](docs/compat.md): the environment variables gostack reads,
  and where it differs from LocalStack.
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
