# Migrating from LocalStack or localstack-persist

gostack covers fourteen services: DynamoDB, DynamoDB Streams, IAM, KMS,
CloudWatch Logs, Lambda, S3, Secrets Manager, SES, SNS, SQS, SSM, Step
Functions and STS. Lambda stores functions, versions, aliases and tags and does
not invoke them yet: `Invoke` answers `501`. Step Functions holds state machine
definitions only; `StartExecution` answers `501`. Check your project against
that list before you switch. A call to any other LocalStack service answers
`501`.

## The one-line change

```yaml
services:
  aws:
    image: ghcr.io/kylecannon/gostack # was localstack/localstack (or gresau/localstack-persist)
    ports:
      - "127.0.0.1:4566:4566"
```

Everything else in a compose file, `docker run` line or CI job can stay: the
port, `volumes`, `environment`, the init hook mounts and the healthcheck.
Publish the port on `127.0.0.1`, as above. gostack has no authentication and
belongs on a trusted network (see [SECURITY.md](../SECURITY.md)).

## Full or slim, and the tag

| Image | Tag | What it is |
|---|---|---|
| Full | `:latest`, `:<version>` | gostack with bash, curl, python3, awscli and `awslocal`. |
| Slim | `:latest-slim`, `:<version>-slim` | The static binary on distroless. No shell, no python3, no `awslocal`. |

Use the full image unless you know you want the slim one. `:latest` follows the
newest release; pin `:<version>` for a repeatable build. `:edge` follows `main`
and is not a release.

## Check your services

[features.md](features.md) lists every LocalStack service, whether gostack has
it, and each built service's operations. An operation gostack does not
implement answers `501`. [parity.md](parity.md) gives the share of LocalStack's
own tests that pass. [compat.md](compat.md) lists where gostack's answers differ
from LocalStack's.

## What carries over

- **Environment variables.** The ones listed in [compat.md](compat.md) work, in
  the lookup order `GOSTACK_<NAME>`, then `LOCALSTACK_<NAME>`, then `<NAME>`. A
  variable that is not in that list is ignored: gostack does not read all of
  LocalStack's. `LOCALSTACK_AUTH_TOKEN` and `LOCALSTACK_API_KEY` are never used.
- **Init hooks.** `.sh` and `.py` scripts in `/etc/localstack/init/boot.d`,
  `start.d`, `ready.d` and `shutdown.d` run at the same stages, with the same
  environment. `GET /_gostack/init` shows each script's status.
- **`awslocal`.** The full image has it. It points at port 4566 as before.
- **Health.** `GET /_localstack/health` answers in LocalStack's shape. gostack's
  own `GET /_gostack/health` is the liveness probe and `GET /_gostack/ready`
  turns 200 once the `ready.d` hooks finish. The container's HEALTHCHECK runs
  `localstack status services --format=json`, which still works. The log prints
  `Ready.` when startup ends.
- **`PERSIST_*`.** `PERSISTENCE`, `PERSIST_DEFAULT`, `PERSIST_<SERVICE>`,
  `PERSIST_FORMAT`, `PERSIST_FREQUENCY` and `PERSIST_BASE_DIR` are validated by
  localstack-persist's rules, and the default base directory is
  `/persisted-data`. Mount the same volume path you used before.
- **Ports.** Gateway port 4566. The image exposes 4510-4559 as LocalStack's does;
  gostack serves nothing there.

## What does not carry over

- **The data folder.** A localstack-persist folder cannot be read. gostack moves
  its `store.json` aside as `<name>.unloadable-<UTC time>`, logs that the file
  looks like localstack-persist data, and starts that service empty. Its S3
  buckets under `<base>/s3/assets/` are left alone and are not loaded either.
  Re-create what you need with a script or an init hook.
- **`.py` hooks that import `localstack`.** LocalStack runs `.py` hooks inside
  its own process. gostack runs them under `python3` as a subprocess, and there
  is no `localstack` package to import. A `.py` hook that only calls boto3 or
  the AWS CLI works in the full image.
- **The slim image has no shell and no python3.** Every `.py` hook fails
  there, since gostack runs it under `python3`, and so does every `.sh` hook
  whose shebang names an interpreter the image lacks. Hooks are only `.sh` and
  `.py` files: gostack runs no other file in the hook directories.
- **The `localstack` command.** Inside the container it answers `status` and
  `--version` only. Other subcommands print a usage line and exit 2.
- **Services gostack lacks.** Lambda, Kinesis, EventBridge, CloudFormation and
  the rest answer `501 InternalFailure`, and tests that need them cannot run.
- **Health.** `/_localstack/health` lists the services gostack has, not every
  LocalStack service. gostack's `/_gostack/health` adds a `persisted` flag per
  service, `false` when a service's state is not being saved.
- **Testcontainers.** Use the full image with `:latest`. Testcontainers for Java reads any other tag
  as a LocalStack version before 0.11, which switches the module to legacy mode
  with one port per service; in that case construct
  `new LocalStackContainer(image, false)` and name the services with
  `withServices`. Declare the image a substitute with
  `asCompatibleSubstituteFor("localstack/localstack")`. The module replaces the
  entrypoint with a shell, so it cannot start the slim image. Details are in
  [compat.md](compat.md#testcontainers).

## The data folder in 0.0.x

A data folder belongs to the gostack version that wrote it. Nothing promises
that one version reads another's. A file written by a newer gostack is refused
and left untouched: that service runs from memory without saving,
`/_gostack/health` reports `persisted: false` for it, and the log names the file
and both versions. A file that is damaged, or older than the format gostack
reads, is moved aside as `<name>.unloadable-<UTC time>` and the service starts
empty. Only one gostack at a time may use a data folder; a second exits at start
with `another gostack process is using the data dir`.

Copy the folder before you upgrade.

## How to tell it worked

1. Start the container and wait for `Ready.` in its log.
2. `curl -s http://127.0.0.1:4566/_gostack/ready` returns `{"status":"ready"}`.
3. `curl -s http://127.0.0.1:4566/_gostack/services` lists the services and
   their operation counts. Your services are in it.
4. Run one call against each service you use, for example
   `aws --endpoint-url http://127.0.0.1:4566 sqs list-queues`, and then your own
   test suite. A `501` names the service or operation gostack lacks.
5. With persistence on, restart the container and repeat step 4: state you
   created is still there, and `/_gostack/health` shows `persisted: true`.

## Going back

Change the image line back. A data folder gostack wrote is not readable by
localstack-persist, and gostack set the old one aside as described above, so
restore the copy you made before switching. Without one, LocalStack starts
empty.
