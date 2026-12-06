# Environment variables

The variables gostack reads. The lookup order (`GOSTACK_<NAME>`, then
`LOCALSTACK_<NAME>`, then `<NAME>`) is in `architecture.md`, under "Other
compatibility aliases". The persistence rules are under "Persistence". The
source of truth for this list is `variables` in `internal/config/config.go`,
`internal/config/persist.go` and `internal/lifecycle`. A variable that is not
here is ignored.

`GET /_localstack/config` reports each setting under its LocalStack name, and
`POST /_localstack/config` changes it at run time when
`ENABLE_CONFIG_UPDATES=1`. Services read their settings on every request, so a
change applies from the next one.

## Gateway and process

| Variable | Effect |
|---|---|
| `GATEWAY_LISTEN` | Comma separated `host:port` list. The default is port 4566 on `0.0.0.0` in a container and on `127.0.0.1` outside one. |
| `LOCALSTACK_HOST` | The host and port clients use to reach gostack. Defaults to `localhost.localstack.cloud` and the first listen port. It goes into the URLs gostack hands out (SQS queue URLs) and counts as an internal domain for CORS. `POST /_localstack/config` takes it as `host:port` text and the next queue URL uses it. LocalStack keeps that text as a string and then fails every queue URL, so the parity bridge never posts it to LocalStack. |
| `CUSTOM_SSL_CERT_PATH` | A PEM file holding the certificate and its key. Unset means a self-signed certificate generated at startup. |
| `SHUTDOWN_TIMEOUT` | Whole seconds from SIGTERM to SIGKILL, shared by the shutdown hooks, the drain of requests in flight and the save of persisted state, which ends 500 ms before the kill (budget table in `architecture.md`, "Shutdown"). Defaults to 5; 0 means no limit. |
| `OVERRIDE_IN_DOCKER` | Overrides the container detection that picks the `GATEWAY_LISTEN` host default. |
| `FAIL_FAST` | A recovered panic answers 501 instead of 500. |
| `DEBUG` | Mounts `/_localstack/diagnose`. `LS_LOG=trace` or `trace-internal` count as `DEBUG=1`. |
| `LOCALSTACK_RESPONSE_HEADER_ENABLED` | The `x-localstack` and `x-gostack` response headers, on unless set to a false value. |
| `ENABLE_CONFIG_UPDATES` | Mounts `GET` and `POST /_localstack/config`, and logs LocalStack's warning that the endpoint can expose sensitive information. With the Docker socket mounted, any caller that reaches the endpoint can set `LAMBDA_DOCKER_FLAGS`, and with it flags such as `--privileged` or `-v /:/host` on every function's container, as in LocalStack. |
| `GOSTACK_COMPAT_PATHS` | `0` turns off the `/_localstack` and `/_aws` developer aliases. Only the `GOSTACK_` form exists. |
| `GOSTACK_MAX_REQUEST_BODY` | The most bytes of a request body that is not streamed gostack reads: a form, a json body, an XML document. A number of bytes, or a number with a `KiB`, `MiB` or `GiB` suffix (`16MiB` and `16777216` are equal). Defaults to 16 MiB; `0` means no limit, which is LocalStack's behavior. A value that does not parse logs a warning and keeps the default. Read at start-up only: `POST /_localstack/config` does not change it. A streamed payload (an S3 object body) is never limited. Over the limit, S3 answers `400 MaxMessageLengthExceeded`, DynamoDB answers `413` with `{"__type":"413"}`, the json services other than DynamoDB and SQS, and Lambda, answer `413 RequestEntityTooLarge`, and SQS json answers `400 MalformedQueryString`. A query form (SQS, STS, SNS) answers `400 MalformedQueryString` whether its Action is in the URL, in the body, or its path is an SQS queue URL; when the bodies in flight leave it no room, or the shutdown stops its wait, it answers `400 Throttling`, at an SQS queue URL too. A form that carries the Action in its body is read by the gateway to find it, and when that read fails (the body is over the limit, cannot be read, holds more pairs than the decode budget allows, or finds no room) the Action may be lost with it. The service the SigV4 `Authorization` header names, or that the `Host` alone names (`sqs.<region>.localhost.localstack.cloud`), then writes the answer, in its namespace: SNS answers `text/xml` and nothing else, and STS and SQS answer JSON when the client asks with `Accept: application/json`. When no service is named, the gateway writes it in the query protocol, in XML with no namespace. These answers stay as they were: a call for a service LocalStack has and gostack does not serve, or signed for a service neither knows (`501`, see [Services gostack does not build](#services-gostack-does-not-build)), a preflight while `DISABLE_PREFLIGHT_PROCESSING` is set (`200`), an internal path (`404`), a call signed for the `dynamodb` scope, which DynamoDB and DynamoDB Streams share, with no `X-Amz-Target` (`404`), a call signed for KMS, SSM or Secrets Manager with no target (`400 InvalidAction` in `application/x-amz-json-1.1`, written by that service), and an unsigned form whose call S3 claims by its fallback: with an aws-cli `User-Agent` or an `AWS ` authorization S3 answers `405 MethodNotAllowed`, and with presign parameters in the URL it answers `400 AuthorizationQueryParametersError`. A body that is only not UTF-8 is not a failed read: with no Action it answers as any other form with none. Only the `GOSTACK_` form exists. |
| `GOSTACK_MAX_IN_FLIGHT_BODIES` | The most bytes the request bodies being read at once, and what decoding them holds past 1 MiB each, may take in all. Same units as `GOSTACK_MAX_REQUEST_BODY`. Defaults to 64 MiB. A value below twice one byte over `GOSTACK_MAX_REQUEST_BODY` is raised to that, so a body at the cap always fits with as much room again for decoding it; `0` means no bound. A request that finds no room waits in order for up to 5 s, then gets its protocol's throttling answer (see [Request memory limits](#request-memory-limits)). Read at start-up only. Only the `GOSTACK_` form exists. |
| `GOMEMLIMIT` | The Go runtime's soft memory limit, honored as the runtime reads it (`off` included). When it is not set, gostack sets it at start-up to 85% of the memory it may use, the smaller of its cgroup memory limit and the machine's `MemTotal` (how each is read: [architecture.md, "Request memory"](architecture.md#request-memory)), and logs both numbers once at INFO; on darwin, where it reads neither, it sets none. When it is set, that 85% still caps the room DynamoDB's decode budget takes from it. gostack-only: LocalStack runs on Python and has none. See [Request memory limits](#request-memory-limits). |
| `GOSTACK_REQUEST_BODY_IDLE_TIMEOUT` | Whole seconds a request body of any size that a service reads whole may send nothing before its request is answered and what it holds of `GOSTACK_MAX_IN_FLIGHT_BODIES` is given back. Each read that returns data starts the window again, so a read that waits for several bytes, such as the 10-byte gzip header of a gzip-encoded body, a chunk-size line or a TLS record split across packets, is timed as one. Defaults to 20; `0` means no limit. A streamed S3 object body, the fields of an S3 browser `POST` form, an SNS `/phone-opt-outs` body and the first 64 KiB S3 reads of a `POST ?delete` or browser `POST` body to route it are never timed this way, and with `GOSTACK_MAX_IN_FLIGHT_BODIES=0` no body is. Read at start-up only. Only the `GOSTACK_` form exists. |
| `INCLUDE_STACK_TRACES_IN_HTTP_RESPONSE` | Accepted and reported by the config endpoint. gostack sends no stack traces, so it changes nothing. |
| `SERVICES`, `EAGER_SERVICE_LOADING`, `LS_LOG`, `LOG` | Parsed and reported by the config endpoint. Nothing else reads them yet. |
| `PARITY_AWS_ACCESS_KEY_ID` | Only for the parity harness: `AKIA` and `ASIA` access keys decode to an account, as in LocalStack's IAM patch. |

## CORS

| Variable | Effect |
|---|---|
| `DISABLE_CORS_CHECKS` | No origin is refused. |
| `DISABLE_CORS_HEADERS` | No CORS header is sent. |
| `DISABLE_PREFLIGHT_PROCESSING` | An `OPTIONS` request is passed on instead of answered with 204. |
| `DISABLE_CUSTOM_CORS_S3` | S3 requests get the gateway's CORS checks and headers instead of S3's own. |
| `DISABLE_CUSTOM_CORS_APIGATEWAY` | API Gateway requests get the gateway's CORS checks and headers instead of API Gateway's own. |
| `EXTRA_CORS_ALLOWED_ORIGINS` | Comma separated origins added to the allowed list. |
| `EXTRA_CORS_ALLOWED_HEADERS` | Comma separated headers added to the allowed list. |
| `EXTRA_CORS_EXPOSE_HEADERS` | Comma separated headers added to the exposed list. |

## SQS

| Variable | Effect |
|---|---|
| `SQS_ENDPOINT_STRATEGY` | How queue URLs are built: `standard` (the default, `sqs.<region>.<host>`), `domain` (`<region>.queue.<host>`), `path` (`<host>/queue/<region>`), `dynamic` (picks one of those from the request's host) or `off` (`<host>` alone). Any other value builds the `off` form. |
| `SQS_DELAY_RECENTLY_DELETED` | A queue deleted less than 60 seconds ago cannot be created again. |
| `SQS_DELAY_PURGE_RETRY` | A queue purged less than 60 seconds ago refuses another `PurgeQueue`. |
| `SQS_ENABLE_MESSAGE_RETENTION_PERIOD` | A queue drops visible messages older than its `MessageRetentionPeriod`. Without it the attribute is stored and ignored. |
| `SQS_DISABLE_MAX_NUMBER_OF_MESSAGE_LIMIT` | `ReceiveMessage` accepts a `MaxNumberOfMessages` above 10. |

## S3

| Variable | Effect |
|---|---|
| `S3_SKIP_SIGNATURE_VALIDATION` | Defaults to `1`. `0` checks a presigned URL's signature, its expiry, the 7-day limit on `X-Amz-Expires` and the `x-amz-*` headers it did not sign. A missing presign parameter is refused, and the headers a presigned query carries move into the request, whatever the setting. A key from `AssumeRole`, `AssumeRoleWithWebIdentity` or `AssumeRoleWithSAML` signs with the secret STS issued it, and an IAM user's key with the secret `CreateAccessKey` issued, while the session lasts or the key exists; LocalStack's internal keys sign with `__internal_call__`; every other key, a deleted or expired one included, signs with `test`. See [IAM](#iam). |
| `S3_SKIP_KMS_KEY_VALIDATION` | Defaults to `1`: S3 takes the KMS key a write names without asking KMS. `0` looks the key up in KMS, for writes and for reads of an `aws:kms` object, and refuses a key that is missing, disabled or pending deletion. |

## SNS

| Variable | Effect |
|---|---|
| `SNS_CERT_URL_HOST` | The host of the `SigningCertURL` in the messages SNS signs. Empty means `LOCALSTACK_HOST`. |
| `SNS_SES_SENDER_ADDRESS` | The sender of the email SNS delivers to email subscriptions. Empty means `admin@localstack.com`. |
| `LEGACY_SNS_GCM_PUBLISHING` | Accepted and reported by the config endpoint. gostack records platform endpoint publishes and never sends them, so it changes nothing. |

## DynamoDB

| Variable | Effect |
|---|---|
| `DYNAMODB_ERROR_PROBABILITY` | A number from 0 to 1: the chance that an item read or write (`GetItem`, `Query`, `Scan`, `BatchGetItem`, `TransactGetItems`, `PutItem`, `UpdateItem`, `DeleteItem`, `BatchWriteItem`, `TransactWriteItems`) answers `400 ProvisionedThroughputExceededException`. One draw per request, except `BatchWriteItem`, which draws once per write request and returns each throttled one in `UnprocessedItems`; LocalStack draws the same way. |
| `DYNAMODB_READ_ERROR_PROBABILITY`, `DYNAMODB_WRITE_ERROR_PROBABILITY` | The same for the reads alone or the writes alone, tested before the general one. |
| `DYNAMODB_SHARE_DB` | An integer; any but `0` puts every account's and region's tables in one namespace, as DynamoDB Local's shared database does. ARNs still carry the caller's account and region. |
| `DYNAMODB_REMOVE_EXPIRED_ITEMS` | Removes expired items every hour from tables with time to live on. Off, they are removed only by `DELETE /_aws/dynamodb/expired` (canonical `/_gostack/services/dynamodb/expired`). The sweep's timer exists only while the setting is on and a table has time to live on; LocalStack reads the setting at start only, gostack when a table turns time to live on and at each sweep. |

A probability or `DYNAMODB_SHARE_DB` that does not parse as a number refuses
start, as LocalStack's `config.py` does. DynamoDB Local's own JVM settings
(`DYNAMODB_HEAP_SIZE`, `DYNAMODB_LOCAL_PORT`, `DYNAMODB_IN_MEMORY`,
`DYNAMODB_DELAY_TRANSIENT_STATUSES`, `DYNAMODB_OPTIMIZE_DB_BEFORE_STARTUP`,
`DYNAMODB_CORS`) are ignored: gostack runs no DynamoDB Local.

## Lambda containers

`Invoke` needs the Docker socket mounted at `/var/run/docker.sock`
(`-v /var/run/docker.sock:/var/run/docker.sock`), as LocalStack does.

| Variable | Effect |
|---|---|
| `MAIN_CONTAINER_NAME` | The name of gostack's container, `localstack-main` by default. gostack finds its own container by its hostname first, then by this name, and names a function's container `<its own container's name>-lambda-<function>-<id>`. |
| `LAMBDA_DOCKER_NETWORK` | The network a function's container joins; the first of a comma-separated list is used. Unset, it joins the network gostack's own container is on. |
| `HOSTNAME_FROM_LAMBDA` | The host a function's container reaches gostack by. Unset, it is gostack's address on that network, or `host.docker.internal` when gostack runs outside Docker. Docker Desktop resolves that name to the host; Docker Engine on Linux does not, so a gostack run outside Docker on Linux needs this set to an address of the host a container reaches, such as the default bridge's gateway, `172.17.0.1`, and `GATEWAY_LISTEN` set to listen there, since outside a container gostack listens on `127.0.0.1` alone. Neither setup outside Docker has been run against a function; gostack in a container is the setup the parity suite runs. |
| `LAMBDA_KEEPALIVE_MS` | How long a container waits idle for the next invocation of its version before it is removed; 600000 when unset. `0` removes the container right after each invocation, as LocalStack does. |
| `LAMBDA_RUNTIME_ENVIRONMENT_TIMEOUT` | Seconds a new container has to report ready; 20 by default. Past it, `Invoke` answers `500 ServiceException`, "Timeout while starting up lambda environment". |
| `LAMBDA_INIT_BIN_PATH` | The lambda-runtime-init binary copied into each container; the image's `/usr/lib/gostack/lambda-runtime-init/init` by default. |
| `LAMBDA_DOCKER_FLAGS` | Extra `docker run` flags for each function's container, the ones LocalStack's `parse_additional_flags` takes: `--add-host`, `-e`/`--env`, `--env-file`, `--compose-env-file`, `-l`/`--label`, `--network`, `--platform` (passed to Docker as written, `os[/arch[/variant]]`; one with an empty part or a fourth part fails the start, as Docker refuses it), `--privileged`, `-p`/`--publish`, `--ulimit`, `-u`/`--user`, `-v`/`--volume` and `--dns`. An `-e` variable wins over the function's own, and of two `--add-host` lines of one host the later wins. An env file is read inside gostack's container, not on the host; a bare `KEY` line in it takes gostack's own value of `KEY`. A compose env file takes `export`, quotes and trailing comments; gostack does not expand `${VAR}` in it, where LocalStack's python-dotenv does. Any other flag or word, or a flag whose value starts with `-` and is neither a negative number nor a word with a blank that names no flag (argparse's own `-h` and `--help` count as flags), fails the container's start, as LocalStack's argparse refuses it, and `Invoke` answers `500 ServiceException`, "Internal error while executing lambda". |
| `LAMBDA_IGNORE_ARCHITECTURE` | Runs every function's container on Docker's own platform instead of the one its `Architectures` names. A `--platform` in `LAMBDA_DOCKER_FLAGS` wins over both. |
| `LAMBDA_INIT_USER` | The user lambda-runtime-init runs the function as, set in the container as `LOCALSTACK_USER`. Unset, the image's user; set empty, `LOCALSTACK_USER` is set empty, as LocalStack sets it. |
| `LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES` | The largest response lambda-runtime-init takes from a function, as `LOCALSTACK_MAX_PAYLOAD_SIZE`; 6291556 bytes by default. |
| `LAMBDA_RETRY_BASE_DELAY` | Seconds between an asynchronous invocation that failed and its first retry; the second retry waits twice it. 60 by default. `POST /_localstack/config` sets it as `LAMBDA_RETRY_BASE_DELAY_SECONDS`, the name LocalStack's `config.py` gives it. |

A value of `LAMBDA_KEEPALIVE_MS`, `LAMBDA_RUNTIME_ENVIRONMENT_TIMEOUT`,
`LAMBDA_RETRY_BASE_DELAY` or `LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES`
that does not parse as an integer refuses start, as LocalStack's `config.py` does. Every container is
removed when gostack stops.

A function's container resolves `localhost.localstack.cloud` to gostack's
address through a line in its hosts file, where LocalStack answers the name
from its own DNS server. The line names that host alone, so a subdomain such
as `s3.localhost.localstack.cloud` does not resolve, and it is added only
when gostack's address on the network is an IP address. An `--add-host` of
the same name wins. An `Invoke`
with an `X-Amzn-Trace-Id` header passes its `Root`, `Parent`, `Lineage` and
other fields but `Self` to the function with `Sampled=1`, as LocalStack's
`trace_header.py` reads them: a `Root` or `Parent` given empty is left out,
and a field without `=` other than `Self` makes the header malformed, read as
none. Without a header, or with a malformed one, the function gets a new
root.

`LAMBDA_LIMITS_CONCURRENT_EXECUTIONS`,
`LAMBDA_LIMITS_MINIMUM_UNRESERVED_CONCURRENCY`, `LAMBDA_LIMITS_CODE_SIZE_*`,
and `LAMBDA_RUNTIME_VALIDATION` are taken and ignored.

## Persistence

| Variable | Effect |
|---|---|
| `PERSISTENCE` | `1` persists every service under `/var/lib/localstack/state`, unless a `PERSIST_*` variable is set or a volume is mounted at or under `/persisted-data`; then the log names both directories when the first still holds state. |
| `PERSIST_DEFAULT` | The setting for a service with no `PERSIST_<SERVICE>` of its own. |
| `PERSIST_<SERVICE>` | `1`, `0`, `true` or `false`, for one service (`PERSIST_SQS`). Case-insensitive name. |
| `PERSIST_FORMAT` | `json` and/or `binary`, comma separated, in the order a load tries them. |
| `PERSIST_FREQUENCY` | Decimal seconds a change waits before the save. Defaults to 10. |
| `PERSIST_BASE_DIR` | Where the state lives. Defaults to `/persisted-data`. |

gostack logs a warning at startup for each group of persisting services whose own directory under the base directory is not on a volume that lasts: on no mounted volume, so the state is lost with the container, on a memory filesystem (`--tmpfs`, `/dev/shm`), or on an anonymous volume, which survives a restart but not `docker rm` or `docker compose down` (`architecture.md`, Persistence). A volume per service, `-v s3:/persisted-data/s3`, covers that service. It logs nothing when no service persists or where `/proc/self/mountinfo` cannot be read. The `PERSISTENCE=1` state directory relies on the runtime mounting the image's `VOLUME /var/lib/localstack`: Docker and Podman do, and CRI-O's default only makes the directory. localstack-persist logs none of this: its `config.py` never checks `PERSIST_BASE_DIR` against a mount.

A data directory belongs to one gostack version and one process (`architecture.md`, Persistence). A state file a newer gostack wrote is left byte for byte: that service runs without saving, `/_gostack/health` reports it `persisted: false`, and the log names the file and the version. localstack-persist's `store.json` is moved aside with a log line saying gostack cannot read localstack-persist data. A second gostack on the same base directory or the same service directory, another container on the same volume (a volume at `/persisted-data/s3` included) or the new one of a rolling update, exits with status 1 at start, before it loads or removes anything, while the first holds `<base>/.gostack.lock` or `<base>/<service>/.gostack.lock`. `/_gostack/health` reports a service `persisted: false` from its first failed save, such as on a full disk or a read-only mount, until a save succeeds. localstack-persist does none of this.

S3 persists its buckets, objects, versions and uploads in progress, bodies included. Its on-disk layout differs from localstack-persist's, so a data directory does not move between the two. The bodies live in `<base>/s3/assets/.gostack/`, and gostack never touches anything else in `<base>/s3/assets/`, where localstack-persist keeps its buckets: a volume swapped from localstack-persist keeps those files, buckets named `tmp` or `blobs` included. When the assets directory cannot be made, as on a read-only base directory, gostack still starts, keeps S3 in memory, saves nothing for it, and `/_gostack/health` reports S3 as `persisted: false`. The same happens, until restart, once a sync of the bodies to disk fails, such as on an I/O error or a full thin-provisioned volume: S3 keeps serving from memory, the last saved state stays on disk, and a restart loads it, so what changed since that save is lost (`architecture.md`, persistence assets).

S3 writes acknowledged since the last save are lost at `docker stop` when the shutdown save takes longer than its window. It does when another writer has a lot of data unsynced on the same volume. Raise `SHUTDOWN_TIMEOUT`, with Docker's stop timeout (`docker stop -t`, Compose `stop_grace_period`) raised to match, to widen the window, and lower `PERSIST_FREQUENCY` to leave less unsaved. Persistence with no volume mounted at `PERSIST_BASE_DIR` lands on the container's own overlay layer and takes the slower per-file sync path. The startup log names the filesystem and the sync path for each service (`persist: asset sync`). The window, the measurements and the filesystems that get each path are in `architecture.md`, Persistence, Assets.

When a save runs out of its window, gostack says so at the next start. localstack-persist has no counterpart: it has no save deadline of its own to run out of. The flush writes a marker file, `<PERSIST_BASE_DIR>/<service>/.gostack-save-abandoned`, for each service the window cut off or left with a change unsaved, the moment it ends, so it is on disk even when the save is inside work that cannot be cut short. The startup logs one warning naming those services and the time of the last completed save of each: `persist: a save was abandoned at its deadline before this start, so what changed after the last completed save is lost`. The restart loads that save. A marker written and not yet fsynced when the process is killed can be lost by a power cut, which loses the warning and never state. A save that completes removes the marker, unless the service changed since the save took its snapshot, and then the next save that finds it unchanged does; a shutdown that saves everything leaves none. Delete a marker to silence the warning for a data directory you mean to keep as it is (`architecture.md`, Persistence, Assets).

On macOS, S3's shutdown save no longer runs out of time for a thousand objects: each body gets a plain `fsync` and the drive's cache is flushed once per save, not once per body (`architecture.md`, Persistence, Assets). Linux is unchanged.

SSM persists every parameter with all its versions, labels and tags, and its maintenance windows. A `SecureString` is written as it is stored, `kms:<key id>:<plaintext>` with `alias/aws/ssm` as the default key id, so its plaintext is on disk in the clear. No KMS call encrypts it, as in LocalStack.

KMS persists every key with its metadata, state, deletion date, policy, tags, rotation setting and replica links, its aliases and grants, and the import tokens `GetParametersForImport` handed out with their wrapping keys, as LocalStack's `KmsStore` holds them. Key material is written in plaintext, as LocalStack pickles it: the current material, every material a rotated key still decrypts with, imported material and material pending rotation, and the private key of every RSA and elliptic-curve key, in `<PERSIST_BASE_DIR>/kms/store.json` (or `store.bin` with `PERSIST_FORMAT=binary`). Anyone who can read that file can decrypt and sign as every key, so treat the persistence directory as holding secrets. gostack creates the file readable by its owner only (mode 0600). A file whose key material does not match the digest saved beside it is refused and moved aside, so a damaged file never restores a key that decrypts nothing it encrypted. A deletion date, rotation date or import expiry is only reported after a restart, as before it: nothing in gostack or LocalStack deletes or rotates a key when its date comes.

## Image and init

| Variable | Effect |
|---|---|
| `LOCALSTACK_AUTH_TOKEN`, `LOCALSTACK_API_KEY` | Never used. gostack prints one `gostack <version>` line at startup and none of LocalStack's Community or Pro notices, whether or not either is set. |
| `SUPERVISOR_PID` | Set by the supervisor, so a restart request reaches it. Not a setting. |

The binary, under either name the image installs (`gostack`, `localstack`),
takes three command lines: none, which starts gostack; `--version`; and
`status [services] [--format=json|plain|table]`, the image's healthcheck. Any
other, such as `localstack wait -t 5`, `localstack config show` or
`gostack version`, prints a usage line and exits 2 without reading the
configuration, so `docker exec` never starts a second gostack beside the
running one.

## Testcontainers

The full image has `/usr/local/bin/docker-entrypoint.sh`, LocalStack's
entrypoint path, which runs gostack with its arguments. Testcontainers for
Java's `LocalStackContainer` replaces the entrypoint with an `sh` loop that waits
for `/testcontainers_start.sh` and runs it, and that script runs
`/usr/local/bin/docker-entrypoint.sh`. gostack is then not PID 1: it serves
without its supervisor, and a stop signal sent to the container goes to that
`sh`, not to gostack. The module checks the image name and reads the tag as a
LocalStack version:

- Declare the image a substitute:
  `DockerImageName.parse("ghcr.io/kylecannon/gostack:<tag>").asCompatibleSubstituteFor("localstack/localstack")`.
- Use the tag `latest`, which the module reads as the newest LocalStack and
  which works as it is. Any other tag, a version such as `0.0.1` or
  a build tag such as `main-<sha7>`, reads as a LocalStack version before 0.11
  or as no version, either of which puts the module in legacy mode, one port
  per service. Use the two-argument constructor with `false`,
  `new LocalStackContainer(image, false)`, and name the services with
  `withServices(...)`, which such a tag requires. For a version below 2.0.0 the
  module sets `HOSTNAME_EXTERNAL`, which gostack does not read, so set
  `LOCALSTACK_HOST` with `withEnv` when queue URLs must name the container's
  host.

The slim image (`docker/Dockerfile.slim`) has no shell, so Testcontainers for
Java cannot start it: use the full image there. `:latest-slim` is for clients
that run the image's own entrypoint, such as `docker run` and compose.

# Differences from LocalStack

Where gostack behaves differently from LocalStack Community, and why. The parity
suite pins what LocalStack does where AWS has a recorded answer. Where it pins
nothing, gostack follows AWS, and these rows are the places it does.

## Where gostack follows AWS

| Behavior | LocalStack | gostack | AWS source |
|---|---|---|---|
| `ReceiveMessage` with `MaxNumberOfMessages=0` | Takes it as 1 | `400 InvalidParameterValue`, "Must be between 1 and 10, if provided." Absent still means 1. | `ReceiveMessage` API reference: "Valid values: 1 to 10. Default: 1." |
| Numeric queue attributes on `CreateQueue` and `SetQueueAttributes` | No range check | `400 InvalidAttributeValue` outside `DelaySeconds` 0-900, `MaximumMessageSize` 1024-1048576, `ReceiveMessageWaitTimeSeconds` 0-20, `VisibilityTimeout` 0-43200, `KmsDataKeyReusePeriodSeconds` 60-86400, or `MessageRetentionPeriod` above 1209600. `MessageRetentionPeriod` has no lower bound, because the parity suite sets it to 2. A value that is not a whole number is refused too. | botocore `CreateQueue.Attributes`, `SetQueueAttributes.Attributes` |
| `FifoThroughputLimit` `perMessageGroupId` with `DeduplicationScope` `queue` | Stored | `400 InvalidAttributeValue`, checked on the values the queue has after the call | botocore: "The perMessageGroupId value is allowed only when the value for DeduplicationScope is messageGroup." |
| `messageGroup` deduplication scope | One record per deduplication id, the last send wins | One record per group and id | botocore: "deduplication occurs at the message group or queue level" |
| `PurgeQueue` while a long poll holds a message | The held message comes back after its visibility timeout | The held message is deleted | `PurgeQueue` API reference: "Deletes available messages in a queue (including in-flight messages)" |
| Tags that are not valid UTF-8 | Stored | Stored when the request carries them as text: a query `%FF` in a tag key or value stays the text `%FF` in both, and `TagQueue` and `CreateQueue` answer 200 (probed against LocalStack 8b9a79f). A json lone surrogate escape in a tag is `400 SerializationException`, where LocalStack answers 200; a json body with a raw byte that is not UTF-8 is `400 SerializationException`, as for broken json, where LocalStack answers 500. The limits the SQS quotas page lists (128 and 256 characters, the `aws:` prefix, 50 tags) are not enforced, as in LocalStack, because AWS documents no error for them. | SQS quotas: "Tagging supports Unicode characters in UTF-8". No recorded AWS answer. |
| `MD5OfMessageSystemAttributes` in a `SendMessageBatch` entry | Never returned | Returned, as `SendMessage` returns it | botocore `SendMessageBatchResultEntry` |
| `RedriveAllowPolicy` | Stored, not read, and never checked | The same: any text is stored in `CreateQueue` and `SetQueueAttributes`, and nothing enforces it. gostack used to refuse an unknown `redrivePermission` and a `byQueue` list that is empty or over 10; those messages were gostack's own and are gone. | botocore `CreateQueue.Attributes` lists the permissions and "up to 10 source queue ARNs" but no error. No recorded AWS answer, so gostack matches LocalStack. |
| Integers, floats and blobs written the way Python's `int()`, `float()` and `b64decode()` read them, on the query and json protocols and in STS | Takes `" 5"`, `"+5"`, `"1_0"`, Unicode digits, json `"5"`, `5.0`, `5.7` (truncated), `1e1` and `true` as integers, an integer of any size, base64 with extra `=`, with characters outside the alphabet skipped, or with data after the padding. Refuses `5.0`, `0x10`, `1e1` and an empty value in a query, and unpadded base64, with a 500. | Takes the same values. What LocalStack refuses is a `400` (`InvalidParameterValue`, or `SerializationException` in json). An integer past the int32 range reaches the range check on the member, which answers `InvalidParameterValue` with LocalStack's reason and echoes the number sent (`ReceiveMessage` `WaitTimeSeconds` and `MaxNumberOfMessages`). A FIFO `SendMessage` with a `DelaySeconds` past the int32 range echoes the nearest bound. Timestamps are unchanged. | No recorded AWS answer for any of these. LocalStack 8b9a79f probed in `ReceiveMessage` and `SendMessage`; `internal/protocol/testdata/python-parse.json` holds about 6,400 inputs run through Python 3.13. |
| A message attribute name of exactly 256 characters | `400 InvalidParameterValue`, "must be shorter than 256 Bytes" | Accepted. 257 characters is refused with the same text. Names count by characters, and Latin letters with diacritics still pass. The `DataType` limit and batch entry ids (80 characters) are unchanged. | SQS developer guide, message metadata: a name "can be up to 256 characters long". |
| `RedrivePolicy` checks | Validates after it stores the attribute, so a refused policy stays on the queue, and answers a 500 for text that is not json, a json value that is not an object, and a count that is a list or object. `CreateQueue` checks nothing. | Same messages and range (1 to 1000), the same accepted counts (`"5"`, `" 5"`, `"1_0"`, `5.9`, `true`) and any truthy target. A refused policy is never stored, the crash cases answer `400 InvalidParameterValue`, and `CreateQueue` checks the policy as `SetQueueAttributes` does. | AWS's `SetQueueAttributes` page shows `"maxReceiveCount":"5"` as a string. The rest is LocalStack's text; no recorded AWS answer. |
| A json request body that is not valid UTF-8 | `500 CommonServiceException`: "exception while calling sqs with unknown operation: HTTP body could not be parsed as JSON." | `400 SerializationException`, the answer broken json and a lone surrogate escape already get | LocalStack's 500 is a crash in its parser. No recorded AWS answer. |
| `RedrivePolicy` on `CreateQueue` | Stores whatever it is given and fails later, when a message is moved to the dead-letter queue | Checks the policy at `CreateQueue` as `SetQueueAttributes` does, and refuses a bad one with `400 InvalidParameterValue` before the queue exists | Kept under the rule not to copy a LocalStack crash or stuck state. No recorded AWS answer. |
| A move task cut off by a restart | The task is left `RUNNING` for good: its state is saved but nothing restarts it (`provider.py:458` "restoring move tasks from persistence doesn't work"). Read from the code, not run. | A `RUNNING` task becomes `FAILED` with the `FailureReason` `ServiceRestarted`, and a `CANCELLING` one `CANCELLED`. | The statuses and `FailureReason` are in botocore's `ListMessageMoveTasksResultEntry`. AWS has no restart, so `ServiceRestarted` is gostack's. A stuck state is not copied. |
| STS `DurationSeconds`, `RoleSessionName` and federated `Name` outside the model's bounds | Accepted | `400 ValidationError` with AWS's "N validation errors detected" text, for `DurationSeconds` outside 900-43200 (`AssumeRole`, `AssumeRoleWithWebIdentity`, `AssumeRoleWithSAML`) or 900-129600 (`GetFederationToken`, `GetSessionToken`). A `RoleSessionName` must be 2-64 characters and a federated `Name` 2-32, both matching the ASCII class `[A-Za-z0-9_+=,.@-]*`, as AWS defines it. Non-ASCII letters and digits ("José", "日本") are refused with the pattern error; LocalStack accepts them. AWS also caps `AssumeRole` at the role's `MaxSessionDuration`; gostack reads only the RoleId from IAM, so it applies only the model's ceiling. | botocore `sts` shapes `roleDurationSecondsType`, `durationSecondsType`, `roleSessionNameType`, `userNameType` |
| STS `GetAccessKeyInfo` | Answers the caller's account, whatever the key (moto) | Answers the account the key ID stands for, decoded as the gateway decodes the key of every call: an `LSIA` or `LKIA` key gives its account (`ASIA` and `AKIA` under `PARITY_AWS_ACCESS_KEY_ID`), any other key gives `000000000000`. `AccessKeyId` must be 16-128 characters matching `[\w]*`, so a 12-digit account number, which the gateway takes as a key elsewhere, is refused with `400 ValidationError`. | `GetAccessKeyInfo` API reference: "Returns the account identifier for the specified access key ID."; botocore `accessKeyIdType` (min 16, max 128, pattern `[\w]*`) |
| STS `RoleArn` under 20 or over 2048 characters (`AssumeRole`, `AssumeRoleWithWebIdentity`, `AssumeRoleWithSAML`) | Accepted if it has the six fields of an ARN: `arn:a:b:::x` passes | `400 ValidationError` with "1 validation error detected: Value '…' at 'roleArn' failed to satisfy constraint: Member must have length greater than or equal to 20" (or "less than or equal to 2048"), counted with the call's other constraint failures. It answers before the "… is invalid" ARN-shape error, whose wording the validated snapshots record. The constraint wording is AWS's standard form; no recorded answer has it. | botocore `arnType` (min 20, max 2048); `test_sts_invalid_parameters` (`aws.validated`) records `ValidationError` for a malformed `RoleArn` |
| STS `AssumeRole` session tags: more than 50 tags or 50 transitive keys, an empty key or one over 128 characters, a value over 256, or a character outside the pattern | Accepted | `400 ValidationError` with the constraint text, one violation per failed member: `tags`, `tags.N.member.key`, `tags.N.member.value`, `transitiveTagKeys` and `transitiveTagKeys.N.member`. Keys 1-128 characters matching `[\p{L}\p{Z}\p{N}_.:/=+\-@]+`, values 0-256 characters matching the same class with `*`. A missing key or value is "Member must not be null". The member names and the list rendering `[a, b]` are gostack's. The duplicate-key and transitive-key-not-in-tags errors, which the validated snapshots record, still come after these checks. | botocore `tagListType`, `tagKeyListType`, `tagKeyType`, `tagValueType`; `AssumeRole` API reference ("You can pass up to 50 session tags") |
| STS `AssumeRole` with a tag whose key (any case) is a transitive tag the calling session inherited | Accepted | `400 InvalidParameterValue`, "One of the specified transitive tag keys can't be set because it conflicts with a transitive tag key from the calling session." The session keeps the tags it was issued with and passes the transitive ones, its own and inherited, to every role it assumes, so the check holds along a chain of three roles or more. A tag that was not transitive is not inherited and may be set. | `test_iam_role_chaining_override_transitive_tags` (`aws.validated`, recorded 10-04-2025): same code and message, exact and different-case keys. It passes in the ledger, and `Test_AssumeRole_transitiveTags` covers it too. |
| IAM `DeleteUser` on a user that still has access keys | Deletes the user (moto `delete_user`); its keys stay in moto's `access_keys` | `409 DeleteConflict`, "Cannot delete entity, must delete access keys first." Delete the keys with `DeleteAccessKey` first, as `test_get_caller_identity_user_access_key` does. | `DeleteUser` API reference: "you must delete the items attached to the user manually", access keys among them; `DeleteConflict` is listed for the call |
| Query call with no `Action`, or an empty one | 500 | `400 MissingAction`. An unknown `Action` still answers `InvalidAction`, and a queue-URL call with no `Action` still answers LocalStack's 404 `UnknownOperationException`. The one exception is a form body that could not be read whole, over `GOSTACK_MAX_REQUEST_BODY` for one: its Action may be lost, so it answers `MalformedQueryString` (or `Throttling`) as the same form with its Action in the URL does; see `GOSTACK_MAX_REQUEST_BODY`. | AWS Common Errors: "MissingAction ... HTTP 400" |
| `Content-Type` of a json-protocol error | `application/json` | `application/x-amz-json-1.0`, as on success responses | Smithy awsJson1_0: "static value of application/x-amz-json-1.0" |
| A message past `maxReceiveCount` when its dead-letter queue is gone or refuses it | The receive answers `QueueDoesNotExist`, and the message is in neither queue | The message stays on its source and is delivered as an ordinary received message. The failure is logged once per queue. | SQS keeps a message until it is deleted or its retention ends; no documented path drops it on a failed redrive |
| Message attributes of a custom type (`String.x`, `Number.x`) | Content checks apply to exact `String` only | `String.*` gets the `String` rules and `Number.*` the character check. A control character in the value is refused at send instead of reaching a query response as malformed XML. | SQS message attributes: a custom type label is appended to a supported data type and keeps its rules |
| `StartMessageMoveTask` with `DestinationArn` equal to `SourceArn` | Accepted; the task never ends | `400 InvalidParameterValue`. The wording is gostack's. | No recorded AWS answer; a task that moves a queue into itself has no end |
| A SigV4 presigned URL whose `X-Amz-Expires` is not a whole number or is negative, or whose `X-Amz-Date` does not parse | 500 | `400 AuthorizationQueryParametersError`: "X-Amz-Expires should be a number", "X-Amz-Expires must be non-negative", or "X-Amz-Date must be in the ISO8601 Long Format \"yyyyMMdd'T'HHmmss'Z'\"" | S3 Error Responses: `AuthorizationQueryParametersError`, 400 |
| A SigV2 presigned URL with `x-amz-security-token` | Reads the token only from `X-Amz-Security-Token`, so botocore's lower-case parameter is left out of the string to sign and the signature does not match when signatures are checked | The token is signed as the `x-amz-security-token` header, as botocore's `HmacV1QueryAuth` signs it | botocore `HmacV1QueryAuth` |
| `PostObject` with `success_action_status` 200, or a value other than 200, 201 or 204 | 200 with an empty `<PostResponse/>`; any other value is echoed as the status | 200 with no body; any other value answers 204 | POST Object: "If the value is set to 200 or 204, Amazon S3 returns an empty document ... If the value is not set or if it is set to an invalid value, Amazon S3 returns an empty document with a 204 status code." |
| `PostObject` form fields after the `file` field | Read | Ignored | POST Object: "The file or text content must be the last field in the form. Any fields below it are ignored." |
| `PostObject` form fields before the file over 20 KiB | Accepted | `400 MaxPostPreDataLengthExceeded`, without the `MaxPostPreDataLengthBytes` member. Each field counts its value, its part headers, its boundary and 8 bytes of line breaks. | HTML forms: "The form data and boundaries (excluding the contents of the file) cannot exceed 20 KB." |
| `UploadPartCopy` with an SSE-C source or an SSE-C upload | Checks no customer key | Needs the `x-amz-copy-source-server-side-encryption-customer-*` headers for an SSE-C source and the `x-amz-server-side-encryption-customer-*` headers for an SSE-C upload, and refuses a missing or mismatched key | UploadPartCopy API reference, the copy-source and SSE-C request headers; `TestS3SSECEncryption::test_copy_object_with_sse_c` and CopyObject's `copy-obj-no-src-sse-c` (`aws.validated`) record the refusal for a missing source key; LocalStack 8b9a79f does not check them on `UploadPartCopy` |
| A matching `If-Match` with a failed `If-Unmodified-Since` | 412 | Succeeds. This covers `GetObject`, `HeadObject` and the `CopyObject` copy-source pair (`x-amz-copy-source-if-match` and `-if-unmodified-since`). | botocore `s3/2006-03-01/service-2.json:5788` and `:2633`, the `GetObject` and `HeadObject` pages: "If both of the If-Match and If-Unmodified-Since headers are present ... If-Match condition evaluates to true, and; If-Unmodified-Since condition evaluates to false; then, S3 returns 200 OK" |
| `aws-chunked` body whose declared decoded length (`x-amz-decoded-content-length`) differs from the bytes sent | Crashes: an unhandled error, answered 500 | `400 IncompleteBody`. A malformed chunk header still answers 500, as LocalStack's `test_upload_part_chunked_cancelled_valid_etag` pins. | S3 Error Responses: `IncompleteBody`, 400; the 500 on a malformed header is LocalStack's. A crash is not copied (`docs/architecture.md`, "Behavior the suite does not pin"). |
| An `aws-chunked` `x-amz-trailer` that names `x-amz-checksum-crc32c` | Matches the algorithm by substring, finds CRC32 inside it and refuses the request | Matches whole names: `x-amz-checksum-crc32c` is CRC32C alone, and two different algorithms are refused | S3 User Guide, trailing checksums: `x-amz-trailer: x-amz-checksum-crc32c` is a valid trailer. `trailerAlgorithm` pins it. |
| A request body of malformed XML, on an operation whose generated reader decodes it | `500 InternalError` | `400 MalformedXML`: "The XML you provided was not well-formed or did not validate against our published schema". `TestMalformedXMLBodyAnswersAWSText` pins the text. | S3 Error Responses: `MalformedXML`, 400, "The XML you provided was not well-formed or did not validate against our published schema."; `TestS3PresignedPost::test_post_object_with_tags[notxml]` (`aws.validated`) records the 400; LocalStack 8b9a79f answers 500 |
| `ListObjects` (v1) `IsTruncated` | Looks ahead: true only when a further key or prefix follows the page | The same. A page that ends the listing exactly is not truncated, and `NextMarker` is set only with a delimiter. A probe against LocalStack found no difference. | `ListObjects` API reference: `IsTruncated` is true when the results exceed `MaxKeys` and `NextMarker` is returned only with a delimiter |
| A non-streaming request body over `GOSTACK_MAX_REQUEST_BODY` (16 MiB by default), such as an XML configuration document | No limit; reads it whole | `400 MaxMessageLengthExceeded`: "Your request was too big.", in S3's error XML. The reader stops at the limit and fails with `rest.ErrBodyTooLarge`, which the generated S3 reader answers this way. A body of exactly the limit reads. `GOSTACK_MAX_REQUEST_BODY=0` removes the limit, as in LocalStack. A streamed payload (`PutObject`, `UploadPart`) has no limit. `TestXMLBodyOverMaxBodyAnswersMaxMessageLengthExceeded` pins it. | S3 Error Responses: `MaxMessageLengthExceeded`, 400, "Your request was too big." AWS documents no size limit for a configuration document; the cap is gostack's, to keep a body from filling memory. |
| A json request body over `GOSTACK_MAX_REQUEST_BODY` (16 MiB by default), on a json service other than SQS: DynamoDB, DynamoDB Streams, KMS, Secrets Manager, SSM, and on Lambda, the body of a call to a function URL included | No limit; reads it whole, a function URL's body too: LocalStack's gateway holds it to no cap | DynamoDB: `413` with the body `{"__type":"413"}` and no message, as the LocalStack image answers (checked with 16.5 MiB and 17 MiB `PutItem` bodies; the image writes the same body with a space after the colon and `Content-Type: application/json`, where gostack writes every json error compact in `application/x-amz-json-1.0`). The other services: `413 RequestEntityTooLarge` in the json error shape: "The request body is over the limit of N bytes. GOSTACK_MAX_REQUEST_BODY sets the limit." It was `400 MalformedQueryString` with the form message, which a json client never sees. A body within the limit that decodes into more than the decode budget (see Request memory limits) is not a body over the limit: it answers `400 SerializationException`, "The request body decodes into more than gostack allows.", which names no variable. A body of exactly the limit reads. `GOSTACK_MAX_REQUEST_BODY=0` removes the limit. SQS keeps `400 MalformedQueryString` for its json protocol, as the SQS developer API tests record, and answers a form as the `GOSTACK_MAX_REQUEST_BODY` row says; so do STS, SNS and SES. `Test_Serve_JSONBodyOverTheCap` (kms), `TestBodyOverLimit` (lambda) and `TestURLBodyOverLimit` (a function URL, after any gzip decoding) pin the 413, `Test_decodeBudget_pastTheLimitsIsRefusedBeforeDecoding` (dynamodb) the bare one, and `Test_Serve_JSONBodyUnderTheCapOverTheDecodeBudget` the 400. | The cap is gostack's, to keep a body from filling memory. 413 is the HTTP status for a body over a server's limit. AWS documents limits on single operations (the botocore DynamoDB model says `BatchWriteItem` fails when "total request size exceeds 16 MB"), not one for every request. |
| A presigned URL whose `X-Amz-Credential` does not parse, such as one containing `;` or `%zz` | Not recorded | `400 AuthorizationQueryParametersError`: "Error parsing the X-Amz-Credential parameter; the Credential is mal-formed; expecting "<YOUR-AKID>/YYYYMMDD/REGION/SERVICE/aws4_request"." Checked whether or not signatures are, by `readV4Params` with `account.ParseScope`. | S3 Error Responses: `AuthorizationQueryParametersError`, 400; the wording is the one AWS uses for a credential that is not `<AKID>/<date>/<region>/<service>/aws4_request` |
| DynamoDB `DescribeContinuousBackups` and `UpdateContinuousBackups` on a missing table | `200` with a default description | `400 TableNotFoundException` "Table not found: <name>"; enabled point-in-time recovery answers `RecoveryPeriodInDays` (35 by default) and the restorable times | The API reference lists `TableNotFoundException`; the aws.validated snapshot of `test_continuous_backup_update` has the period and times. The message text is unverified |
| DynamoDB time to live, point-in-time recovery and Kinesis destinations after `DeleteTable` | Kept by table name, so a table created again under the name inherits them | Deleted with the table | A recreated table that removes items it was never told to expire is a stuck state |
| DynamoDB `EnableKinesisStreamingDestination` | `400 ValidationException` "User does not have a permission to use kinesis stream" unless Kinesis has the stream | Takes any stream ARN and stores the destination; nothing is delivered | gostack has no Kinesis to ask |
| DynamoDB `ListGlobalTables` | Every record, in creation order, ignoring `Limit`, `RegionName` and `ExclusiveStartGlobalTableName` | Sorted by name, filtered by `RegionName`, paged by `Limit` | The API reference |
| DynamoDB `ReplicaUpdates` that create a replica in the owning region or in a region holding a table of that name | Records it, and `DescribeTable` then lists the owning region twice | `400 ValidationException` "Failed to create a the new replica ... already existed as tables." | The message names the condition |
| DynamoDB `IndexSizeBytes` of a secondary index in `DescribeTable`, `DeleteTable` and `UpdateTable` | The table's `TableSizeBytes`, for every index | The index's own size: the items it holds, as `ItemCount` counts them. The indexes are still listed in the image's order, which a probe of the image showed is the same in `DescribeTable`, `UpdateTable` and `DeleteTable`, and `CreateTable` still leaves a local index's size out. | botocore `LocalSecondaryIndexDescription.IndexSizeBytes` and `GlobalSecondaryIndexDescription.IndexSizeBytes`: "The total size of the specified index, in bytes" |
| DynamoDB global index created by `UpdateTable` | `CREATING` with `Backfilling` false in every later answer, `DeleteTable` included; a later `UpdateTable` on the table answers `400 ResourceInUseException` "Can't update table while indexes are in CREATING, isBackfilling=false status" | `CREATING` in the `UpdateTable` answer, `ACTIVE` from the next call on | An index that never leaves `CREATING` is a stuck state |
| DynamoDB `UpdateTable` called in a replica region | `TableArn` names the owning region | `TableArn` names the caller's region, as `DescribeTable` does there | |
| DynamoDB PartiQL `INSERT` of a key that exists, through `ExecuteStatement` | `400`, `__type` `DuplicateItem` | `400 DuplicateItemException`, same message | botocore's `ExecuteStatement` error shape is `DuplicateItemException` |
| DynamoDB `ExecuteStatement` `ConsumedCapacity` and `LastEvaluatedKey` | Never answered | Answered: `ConsumedCapacity` when `ReturnConsumedCapacity` asks, `LastEvaluatedKey` beside a `NextToken` | The `ExecuteStatement` API reference lists both response members |
| DynamoDB `ExecuteTransaction` `ConsumedCapacity` | Never answered | Answered when `ReturnConsumedCapacity` asks | The `ExecuteTransaction` API reference lists it |
| DynamoDB PartiQL `SELECT` with `WHERE <hash key> IN [...]` | One Query per value, in DynamoDB Local's order | One Scan with the `IN` as its filter: the same items, possibly in another order | Unverified; only the order differs |
| DynamoDB PartiQL `SELECT ... ORDER BY <range key> DESC` with `Limit` | Reads the first `Limit` items in ascending order and returns them reversed | Reads from the highest range key down, as a Query with `ScanIndexForward` false | The PartiQL `SELECT` reference: `DESC` orders the result descending |
| DynamoDB `ExecuteStatement` with no `Statement` | `500 InternalError` | `400 ValidationException` "The statement was empty." | A crash is not copied; the message is the one an empty batch gets |
| DynamoDB `DescribeEndpoints` | `400 UnknownOperationException`, from DynamoDB Local | `200` with one endpoint: `Address` is `LOCALSTACK_HOST`, `CachePeriodInMinutes` 1440 | `DescribeEndpoints` API reference: the response is a list of `Endpoint` with `Address` and `CachePeriodInMinutes` |

### S3 versioning and Object Lock

| Behavior | LocalStack | gostack | AWS source |
|---|---|---|---|
| A write to a bucket whose versioning is `Suspended` | The new null version keeps the slot of the old one | The new null version replaces the old one and is the newest in the chain | S3 User Guide, versioning-suspended buckets: a write adds a version with the ID `null` and overwrites an existing null version, which makes it the current one |
| `GetBucketVersioning` on a bucket that stored `MfaDelete` | Drops it | Returns it | `GetBucketVersioning`: "MfaDelete ... is only returned if the bucket has been configured with MFA delete." gostack stores and reports it and checks no MFA code. |

### S3 default encryption

| Behavior | LocalStack | gostack | AWS source |
|---|---|---|---|
| `GetBucketEncryption`, and the encryption of a write, after `DeleteBucketEncryption` | The rule is dropped: `GetBucketEncryption` answers `200` with an empty body (`Content-Length: 0`, no `ServerSideEncryptionConfiguration`), a `PutObject` without encryption headers is stored and answered with no `x-amz-server-side-encryption`, and an `aws:kms` write with no key id gets no key. | The delete resets the bucket to the SSE-S3 rule a new bucket has, `AES256` with `BucketKeyEnabled` false: `GetBucketEncryption` answers it, a plain `PutObject` is `AES256`, and an `aws:kms` write with no key id gets the managed key, as on a new bucket. A `CopyObject` of an `aws:kms` object onto itself with no encryption headers, which LocalStack refuses with `400 InvalidRequest` after a delete, succeeds and makes the object `AES256`, as it does on a new bucket. A snapshot saved by a build that left no rule restores with the SSE-S3 rule. | `DeleteBucketEncryption` API reference: "resets the default encryption for the bucket as server-side encryption with Amazon S3 managed keys (SSE-S3)". `GetBucketEncryption`: "By default, all buckets have a default encryption configuration that uses ... SSE-S3". LocalStack's `test_s3_default_bucket_encryption` calls `get_bucket_versioning` after the delete, so no snapshot records the answer. |

### S3 where AWS is unverified

`docs/architecture.md` ("Behavior the suite does not pin") has gostack match
LocalStack where AWS's answer is inferred, and not copy a crash. These rows are
what a probe settled by sending the same requests to LocalStack 8b9a79f. Each
"matches" row has no difference to report. The others are departures.

| Behavior | LocalStack | gostack | Evidence |
|---|---|---|---|
| `x-amz-copy-source` (`CopyObject`, `UploadPartCopy`) | Read with Python's `urlparse`: a scheme, a `//host`, a `#fragment` (which hides a `?versionId` after it), the `?query` and the `;params` of the last segment (for a schemeless value or one of the schemes `urlparse` gives params to, such as `http`) are dropped. A value with no `/` after that is `400 InvalidArgument`, "Invalid copy source object key". | Matches | `s3/utils.py:162-174`; `TestCopySourceIsReadAsUrlparseReadsIt` has the probed rows |
| `x-amz-object-lock-mode`, `-retain-until-date` and `-legal-hold` on `PutObject`, `CopyObject` or `CreateMultipartUpload` for a bucket without Object Lock | Stores them and returns them on `HEAD` and `GET`. The mode and date must still come together and the mode must be known. | Matches. `GetObjectRetention` and `GetObjectLegalHold` still answer `400 InvalidRequest` on such a bucket. | AWS's answer is inferred. `TestLockHeadersOnABucketWithoutObjectLock` |
| `PutObjectRetention` after the retain-until date has passed | The date is never compared to the clock: clearing an expired retention, or replacing an expired `COMPLIANCE` with `GOVERNANCE`, is refused (`403`), and clearing an expired `GOVERNANCE` needs the bypass header. Extending always works. | Matches | AWS's answer is inferred. `TestRetentionChangeAfterTheDateHasPassed` |
| A default retention of `Days` or `Years` 0 or less | `PutObjectLockConfiguration` stores it. A later `PutObject` of -1 gets a retain-until date in the past; of 0 it fails with a 500 (`get_retention_from_now`). | Stores it. -1 matches. With 0 the object's retention ends at once, and the `PutObject` succeeds, because a crash is not copied. | `TestDefaultRetentionOfZeroOrLess` |
| `HttpRedirectCode` of a website routing rule | Any value is stored. It is served as the status: 100 to 999 as itself, and a value that is not a number, below 100, above 999 or empty gives a malformed status line or a 500. | Any value is stored. 200 to 999 is served as itself. Anything else, 100 to 199 included, is served as `301`, since `net/http` cannot send those. | `TestWebsiteRedirectCodeIsAnyValue` |
| `PutBucketMetricsConfiguration` with an `id` that differs from the body's `Id` | Stores the body under the `id` in the query | Matches. `PutBucketAnalyticsConfiguration` (`MalformedXML`), `PutBucketIntelligentTieringConfiguration` (`MalformedXML`) and `PutBucketInventoryConfiguration` (`IdMismatch`) refuse a mismatch in LocalStack and in gostack. | `provider.py:4671-4701`; `TestMetricsConfigurationPaging` |
| A method no S3 operation takes, such as `PATCH /bucket` or `PATCH /bucket/key` | Crashes: `500 InternalError`, "Unable to find operation for request to service s3" | `405 MethodNotAllowed`, "The specified method is not allowed against this resource.", in S3's error XML with `Method` and `ResourceType` (`BUCKET` or `OBJECT`). A method token chi does not know reaches S3 too. | AWS's recorded 405s carry the same members (`test_s3.snapshot.json`, the website 405 pages). `TestMethodsNoOperationTakesAnswer405` |
| `x-amz-object-lock-retain-until-date` in a response | Written with `.000Z` | Matches | LocalStack's serializer, `_timestamp_iso8601`. `TestRetainUntilHeaderCarriesMilliseconds` |

### KMS

An operation of the KMS model that gostack does not build answers `501
InternalFailure`, "API action '`<operation>`' for service 'kms' not yet
implemented", the message LocalStack's provider skeleton writes for one it
does not implement (`services/kms/provider.py` at 8b9a79f). The LocalStack
image answers the same status and code with its service catalog's message,
"The API for service kms is either not included in your current license plan
or has not yet been emulated by LocalStack."; the differential case
`kms/unimplemented` calls all eight such operations (the custom key store
operations, `ListKeyRotations` and `UpdatePrimaryRegion`) and lists each
message difference as `unbuilt`. [features.md](features.md#kms) lists the
operations gostack builds and the ones that answer 501, and agrees with
`/_gostack/services`. `DeriveSharedSecret` with a `Recipient` answers `501` too
(its row below). Every KMS row of LocalStack's suite passes, with no exclusions
(`parity/ledger/kms.json`).

Kept from LocalStack because its tests build and read them, though AWS differs:

- The symmetric ciphertext is LocalStack's byte layout (`docs/architecture.md`,
  "KMS"). The tests import `HEADER_LEN`, `IV_LEN` and
  `_serialize_ciphertext_blob` and build blobs with them. AWS documents no blob
  format.
- `Encrypt` with an RSA key seals the symmetric blob under the key's symmetric
  material; `EncryptionAlgorithm` only sets the plaintext size limit and is
  echoed. AWS encrypts with the RSA public key.
- `Decrypt` of an RSA blob made offline uses OAEP with SHA-256 whatever
  `EncryptionAlgorithm` names, so `RSAES_OAEP_SHA_1` data does not decrypt.
- Key material is in plaintext in the persisted state, as LocalStack pickles it
  (Persistence, above).
- Grants and key policies are stored and never evaluated (the row below).

| Behavior | LocalStack | gostack | AWS source |
|---|---|---|---|
| `EnableKey`, `DisableKey` and `CancelKeyDeletion` on a key made with `Origin=EXTERNAL`, which has no material until `ImportKeyMaterial` | Answer 200 and leave the key `Enabled` or `Disabled` (`_get_kms_key` looks at Disabled, PendingDeletion and Enabled only). The key then encrypts, signs and makes data keys under the material `CreateKey` made, which nobody imported, and the first import replaces it (probe: `ScheduleKeyDeletion`, `CancelKeyDeletion` then `EnableKey` leave a symmetric key `Enabled` and `Encrypt` answers 200; an `RSA_2048` key signs). The parity suite pins no such call: its `EXTERNAL` keys are only imported, rotated, described and scheduled for deletion (read `tests/aws/services/kms/test_kms.py`, and `s3`, `secretsmanager` and `ssm` for an `EXTERNAL` key that is enabled or disabled; none). | `400 KMSInvalidStateException`, "`<key ARN>` is pending import." The key stays `PendingImport`. `ScheduleKeyDeletion`, `UpdateKeyDescription`, `TagResource`, `UntagResource`, `PutKeyPolicy`, `CreateAlias` and `UpdateAlias` still pass, as the table has them. `CancelKeyDeletion` of such a key, never imported or with its import deleted, moves it back to `PendingImport`, not `Disabled`, so `EnableKey` stays refused; no data operation uses an `EXTERNAL` key without imported material, whatever its state. A snapshot written before that move can hold such a key `Enabled` or `Disabled`; it restores as `PendingImport`. | "Key states of AWS KMS keys", Pending import column: `EnableKey`, `DisableKey` fail ([5]), `CancelKeyDeletion` fails ([4]); the rows above pass. `CancelKeyDeletion` API reference: "the key state of the KMS key is `Disabled`"; the same table has a key with no imported key material in `PendingImport`. |
| `ImportKeyMaterial` with a `ValidTo` outside years 1 to 9999 | `500 InternalError`, "Invalid type when parsing DateType: '`<value>`' cannot be parsed to timestamp.", before the token is read: the parser reads it into a Python `datetime` (probe: `253402300799` and `-62135596800` are read, `253402300800` and `-62135596801` refused) | `400 ValidationException` with LocalStack's message, before the token is read. The value is written as epoch seconds, so `253402300800.0` is quoted as `253402300800`. The first instant of year 1, `-62135596800`, is taken as LocalStack takes it, but it is Go's zero time, which the generated `KeyMetadata` leaves out, so DescribeKey shows `KEY_MATERIAL_EXPIRES` with no `ValidTo`; LocalStack stores no `ValidTo` for any import (`provider.py`: "TODO actually set validTo"). A second past 9223371974719179007, or a number outside int64, never reaches this check: the decoder refuses it as `400 SerializationException`, "Start of structure or map found where not expected." LocalStack refuses these too, so no accepted value differs; its `datetime.fromtimestamp` raises `OSError` or `OverflowError` there, which the parser's `ValueError` catch does not take (read from `parser.py`, not run). A snapshot holds any time a key can carry, so no value stops a save | None checked; the bound is LocalStack's |
| `ReplicaRegion` on `ReplicateKey` that the gateway does not serve | `500 InternalError`, "'`<region>`' is not a valid AWS region name for kms", for a name botocore does not know (`""`, `not a region`, `xx-fake-9`); `cn-north-1` makes a replica (probe) | `400 ValidationException` with LocalStack's message for any region the gateway rewrites to `us-east-1`, `cn-north-1` included, since no request could reach a replica there | `RegionType` in the model: 1 to 32 characters, `^([a-z]+-){2,3}\d+$` |
| A key a request supplies that is larger than `RSA_4096`: a `Recipient`'s attestation public key, `_custom_key_material_`, and an asymmetric key's `ImportKeyMaterial` | Not checked here; OpenSSL bounds the modulus (unverified) | `400 ValidationException`, "The key is larger than any key a KMS key spec holds: an RSA modulus is at most 4096 bits.", for DER over 4096 bytes, refused before it is parsed, and for an RSA modulus over 4096 bits. An `AttestationDocument` over 262144 bytes is the model's `400 ValidationException` | `AttestationDocumentType`: at most 262144 bytes; `RSA_4096` is the largest RSA key spec |
| `KeySpec` and `NumberOfBytes` on `GenerateDataKey` and `GenerateDataKeyWithoutPlaintext` | Reads neither and makes 32 bytes | `AES_128` makes 16 bytes, `AES_256` 32 and `NumberOfBytes` that many. Both at once is `400 ValidationException`, "Please specify either number of bytes or key spec." (wording unverified), and `NumberOfBytes` outside 1 to 1024 or an unknown `KeySpec` is `400 ValidationException`. Neither still makes 32 bytes, because `TestKMSMultiAccounts::test_cross_accounts_access` sends neither. | `GenerateDataKey` API reference: "You must specify either the `KeySpec` or the `NumberOfBytes` parameter (but not both)"; `AES_128` is "a 128-bit symmetric key". |
| KMS data calls LocalStack answers with a 500 | `500 InternalError` for `Encrypt` without `Plaintext`; `GenerateDataKeyPair` without `KeyPairSpec` or with a symmetric or HMAC one; `Encrypt` or `GenerateDataKey*` with a key whose material is not an AES key (an RSA or ECC key made from custom DER material); `Decrypt` of offline RSA data that does not decrypt; `ReEncrypt` without `SourceKeyId`; `ReEncrypt` or `Decrypt` of a blob without `KeyId`, `ReEncrypt` without `DestinationKeyId`; `Decrypt` with an RSA `KeyId` and no blob; `Decrypt` of a symmetric blob under a key made from custom DER material; a null value in an `EncryptionContext` (each found against the image) | `400 ValidationException` with AWS's "must not be null" or enum message for the first two; `400 KMSInvalidStateException` for the third; `400 InvalidCiphertextException` with no message for the fourth; `ReEncrypt` reads the source key from the blob, as `Decrypt` does. A missing `KeyId` or `DestinationKeyId` is `400 NotFoundException`, "Invalid keyId ''". `Decrypt` with an RSA `KeyId` and no blob, and a symmetric blob under a custom-DER key, are `400 InvalidCiphertextException`. A null context value answers 200. | Model: `Plaintext` and `KeyPairSpec` are required and `KeyPairSpec` is the `DataKeyPairSpec` enum. `ReEncrypt` API reference: `SourceKeyId` is required only for an asymmetric key. |
| `Recipient` on `GenerateDataKey`, `GenerateDataKeyPair` and `GenerateRandom` | Never read: 200 with the data key, the private key in the clear or the random bytes. `Decrypt` builds a CMS envelope for an attestation document that holds an RSA public key (`test_decrypt_recipient`) and ignores one that does not, answering the `Plaintext` (`test_decrypt_recipient_invalid_attestation`). | All four answer as LocalStack's `Decrypt`: the plaintext, data key, private key or random bytes only in `CiphertextForRecipient`, LocalStack's envelope (RSAES-OAEP SHA-256 to the document's key, AES-256-CBC content), with no plaintext beside it; a document with no RSA key, an empty `Recipient` and a null one are ignored and the call answers as without one. A document whose RSA key cannot wrap the data key, a modulus under 1024 bits, is `400 ValidationException`, "The public key in the Recipient's attestation document cannot be used to encrypt: an RSA key must have a modulus of at least 1024 bits.", with none of Go's text; LocalStack's envelope code crashes on such a key, which is not copied, and the error AWS answers for an invalid recipient key is not in the model's error lists (unverified, `ValidationException` as the other bounds on a supplied key). The attestation's signature and measurements are not checked, in LocalStack either. `GenerateDataKeyWithoutPlaintext` and `GenerateDataKeyPairWithoutPlaintext` have no `Recipient` member. `DeriveSharedSecret` still answers 501 for one (the `DeriveSharedSecret` row below). | `GenerateDataKey`, `GenerateDataKeyPair` and `GenerateRandom` API references: with a `Recipient`, the plaintext field is null and `CiphertextForRecipient` holds it. `grep -rn Recipient tests/aws/services/kms` finds only the two `Decrypt` calls (`test_kms.py:2517`, `2575`). |
| `ImportKeyMaterial` refusals LocalStack does not make | Takes a token of another key, never expires a token (it reports 100 days), takes material of any length or shape, answers 500 for material that does not unwrap and for `RSA_AES_KEY_WRAP_SHA_1`, and takes other material into a symmetric key whose import was deleted, leaving it `Enabled` with no current material, so every `Encrypt` answers 500 | `InvalidImportTokenException` for another key's token; `ExpiredImportTokenException` after the 24 hours `ParametersValidTo` reports; `InvalidCiphertextException` for material that does not unwrap; `IncorrectKeyMaterialException` for symmetric material other than 32 bytes, HMAC material outside its spec's lengths (28 to 64 bytes for `HMAC_224`, 32 to 64, 48 to 128, 64 to 128), a private key not of the key's spec, and, after a delete, material other than the deleted current material. `RSA_AES_KEY_WRAP_SHA_1` unwraps. `RSAES_PKCS1_V1_5` still unwraps, as in LocalStack. The parity suite imports only valid material with fresh tokens (`grep -rn import_key_material tests/aws/services/kms`). | `ImportKeyMaterial` API reference, Errors; `GetParametersForImport`: "These items are valid for 24 hours"; Importing key material, "Requirements for imported key material". |
| `DeleteImportedKeyMaterial` on a key whose material KMS made | Deletes the material and moves the key to `PendingImport`, where no import can reach it, since `GetParametersForImport` refuses the key | `400 UnsupportedOperationException`, "`<key ARN>` origin is AWS_KMS which is not valid for this operation.", as `GetParametersForImport` answers. The answer carries `KeyId` and, for a symmetric key, `KeyMaterialId`; LocalStack's is empty. | `DeleteImportedKeyMaterial` API reference: the key's origin must be `EXTERNAL`; response `KeyId`, `KeyMaterialId`. |
| `GenerateDataKey`, `GenerateDataKeyWithoutPlaintext`, `GenerateDataKeyPair` and `GenerateDataKeyPairWithoutPlaintext` on a key pending import | Answer 200 with a data key | `400 KMSInvalidStateException`, "`<key ARN>` is pending import." `Encrypt` and `Decrypt` answer that on both. | Key states of AWS KMS keys: a key pending import fails every cryptographic operation. Found by probing against the image. |
| `ReEncrypt` with a `SourceKeyId` or `DestinationKeyId` that is a key ARN of another account, and with `SourceKeyId` `""` | The ARN's account is dropped, so the key is looked up in the caller's account: `400 NotFoundException`, "Key 'arn:...:000000000000:key/`<id>`' does not exist". `""` is `400 NotFoundException`, "Invalid keyId ''". | A key ARN of another account finds that account's key, as `Encrypt` and `Decrypt` do, so the call answers 200. `SourceKeyId` `""` is no key id, so the source key is read from the blob, as `Decrypt` does with `KeyId` `""`: 200. | Found by probing against the image. AWS's answer for a cross-account key ARN is not recorded. |
| A blob whose tag is right and whose padding is wrong (the last byte 0x00, 0xff or 0x11 over 16 bytes) | `200` with an empty `Plaintext` | `400 InvalidCiphertextException` with no message. | AWS's answer is not recorded; only LocalStack's own code or a forger makes such a blob. Found by probing. |
| An encryption context whose pairs run together: `{"a":"bc"}` decrypts what `{"ab":"c"}` encrypted, `{"a":"b","c":"d"}` what `{"a":"bcd"}` did | The additional data is the keys and values sorted and joined with nothing between, so these collide. | Kept. The ciphertext format is LocalStack's, which tests build and parse, so the additional data cannot change. AWS's answer is not recorded. | Found by probing on both sides. `ciphertext.Context` |
| `Decrypt` or `ReEncrypt` without a key id of a blob whose id field is not a key id: an alias such as `alias/aws/ssm` padded with zeros, or an alias ARN with no account such as `arn::alias/aws/ssm` or `arn:aws:kms:us-west-2::alias/aws/es` | `400 NotFoundException`, "Unable to find KMS alias with name `<alias>`", and nothing is made, while the NULs after the name keep it from being a managed alias. An id of exactly 36 bytes has no NUL, so `arn:aws:kms:us-east-1:::alias/aws/s3` makes `alias/aws/s3` and its key, then answers `400 IncorrectKeyException` (against the image). | `400 NotFoundException` and nothing is made, whatever the form: "Unable to find KMS alias with name `<alias>`" for an alias or alias ARN, without the NULs LocalStack's message carries, and "Invalid keyId '`<id>`'" for anything else. A blob holds a bare key id (a key ARN does not fit in its 36 bytes), so no other id is resolved: resolving an AWS managed alias, bare or in an ARN, makes it and its key in the caller's region, and a forged blob must not do that. A blob that names an alias an operator made is refused the same way. | Found by probing. |
| `_custom_key_material_` with a length that no AES key has | Any length is kept for a `SYMMETRIC_DEFAULT` key, and `Encrypt` then fails inside the cipher | `400 ValidationException` at `CreateKey` unless the value is 16, 24 or 32 bytes. An HMAC key takes any length up to its spec's longest key, 64 bytes for `HMAC_224` and `HMAC_256` and 128 for the others, and `400 ValidationException` beyond it, "The custom key material of a `<spec>` key must be at most `<n>` bytes, but it is `<m>`" (a LocalStack test gives `HMAC_256` 24 bytes, so no length is too short; LocalStack kept 500,043 bytes), and an RSA or ECC key must be a private key of its spec's size or curve. | AES key sizes; the LocalStack test `test_create_key_custom_key_material_hmac` |
| Grants and key policies as permissions | `CreateGrant` stores a grant and no call looks at it; `PutKeyPolicy` stores a policy and no call evaluates it. Grant constraints are stored, never applied | The same: there is no policy evaluation in KMS, so a grant, a grant constraint or a policy never refuses a call and never allows one the key's state would refuse. The differential case `kms/policy/enforcement` pins it on both sides: a key made with a policy that denies `kms:*` to everyone describes, encrypts and decrypts, takes a second such policy and encrypts again, and `Encrypt` with the token of a grant whose `EncryptionContextEquals` the call does not meet answers 200 | None: AWS evaluates grants and policies, and gostack has no principals to evaluate them for. |
| `Limit` below 1 or over 1000 on the KMS list calls | `ListKeys`, `ListGrants` and `ListResourceTags` slice by the `Limit` as sent: 0 answers no items, `Truncated` true and the first item's token as `NextMarker`, and -1 every item but the last. `ListAliases` and `ListRetirableGrants` read `limit or default`, so 0 is their default page and -1 every item but the last. `ListKeyPolicies` does not read `Limit`. 1001 is taken as a page size | `400 ValidationException`, "1 validation error detected: Value '`<n>`' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1" (or "less than or equal to 1000"), on `ListKeys`, `ListAliases`, `ListGrants`, `ListRetirableGrants`, `ListResourceTags` and `ListKeyPolicies`. The differential cases `kms/list/keys-paging`, `aliases-paging`, `grants-paging`, `tags-paging` and `kms/list/policies` send each of these -1, 0, 1, 1000 and 1001: 1 and 1000 answer a page on both sides, and the other three are listed in `parity/diff/known/kms.yaml`. The narrower ranges some calls document (1 to 100 for `ListAliases` and the grant lists, 1 to 50 for `ListResourceTags`) are not enforced | botocore `LimitType`: `min` 1, `max` 1000, the range every one of these `Limit` members has; each member's documentation: "If you include a value, it must be between 1 and `<n>`, inclusive." |
| `CreateGrant` `Operations` | Accepts LocalStack's `VALID_OPERATIONS`: `CreateKey` is in the list, `GenerateMac`, `VerifyMac` and `DeriveSharedSecret` are not. Its error text shows the literal `['Operations']` where the value belongs | Accepts the botocore `GrantOperation` enum, which has `GenerateMac`, `VerifyMac` and `DeriveSharedSecret` and no `CreateKey`; anything else is `400 ValidationException`, "1 validation error detected: Value `<values>` at 'operations' failed to satisfy constraint: Member must satisfy constraint: [Member must satisfy enum value set: `<enum>`]", the form AWS gives a model constraint | botocore `GrantOperation`; KMS API reference, Common Errors, `ValidationException`. LocalStack's list predates the three MAC and key-agreement operations. |
| The grant a `CreateGrant` or `ListGrants` answers | `ListGrants` answers the bare key id in `KeyId` and no `IssuingAccount`; a repeated `Name` on a key answers the same `GrantId` with the same token; a grant made on another account's key is kept in the caller's account | `KeyId` is the key ARN and `IssuingAccount` the caller's `arn:<partition>:iam::<account>:root`; a repeated `Name` on a key answers the same `GrantId` with a new token, and every token of a grant names it until `RetireGrant` or `RevokeGrant` removes the grant. Grants stay in the caller's account and region, so `ListGrants` on another account's key shows only the caller's grants | `ListGrants` API reference (`KeyId` is "the Amazon Resource Name (ARN) of the KMS key", `IssuingAccount` is an ARN); `CreateGrant` `Name`: "the returned grant token is unique with every CreateGrant request ... All grant tokens for the same grant ID can be used interchangeably." |
| Grant calls and MAC calls LocalStack answers with a 500 | `500 InternalError` for `RetireGrant` with a `GrantToken` that is not base64 of three colon-separated parts, `RetireGrant` with a grant id and key that no grant has, and `GenerateMac` or `VerifyMac` without `Message`, `MacAlgorithm` or (for `VerifyMac`) `Mac` | `400 InvalidGrantTokenException` for the token, `400 InvalidGrantIdException` for the id, and `400 ValidationException` with the "must not be null" text for the missing members | Model: `Message`, `MacAlgorithm` and `Mac` are required members. `RetireGrant` API reference lists `InvalidGrantIdException` and `InvalidGrantTokenException`. |
| `Sign` and `Verify` with a `SigningAlgorithm` of another family than the key: an `RSASSA_*` algorithm on an elliptic-curve key, `ECDSA_*` on an RSA key, or any on a `SIGN_VERIFY` key of a symmetric or HMAC spec | `500 InternalError` (the padding or curve object does not fit the key) | `400 InvalidKeyUsageException`, "Algorithm `<algorithm>` is incompatible with key spec `<spec>`.", the wording AWS gives `GenerateMac`. Another digest within the family (`ECDSA_SHA_512` on an `ECC_NIST_P256` key) signs, as LocalStack signs it. | Model, `InvalidKeyUsageException`: "The encryption algorithm or signing algorithm specified for the operation is incompatible with the type of key material in the KMS key (KeySpec)"; the message is the aws.validated snapshot of `test_invalid_generate_mac`, unverified for `Sign` |
| `Sign`, `Verify` and `DeriveSharedSecret` without a required member (`Message`, `Signature`, `SigningAlgorithm`, `KeyAgreementAlgorithm`, `PublicKey`) | `500 InternalError`, except a missing `KeyAgreementAlgorithm`: `400 ValidationException`, "Value 'None' at 'keyAgreementAlgorithm' failed to satisfy constraint: Member must satisfy enum value set: [ECDH]" | `400 ValidationException` with AWS's "Member must not be null" for each missing member | Model: the members are required. Each case was checked against the image. |
| `Sign` and `Verify` with a `Message` of 0 bytes or more than 4096, and `Verify` with an empty `Signature` | Signs and verifies any length: `200`. An empty `Signature` is `400 KMSInvalidSignatureException` | `400 ValidationException`, "Value at 'message' failed to satisfy constraint: Member must have length greater than or equal to 1" (or "less than or equal to 4096"), and the same at 'signature' for an empty one, in one report. It is checked before the key is looked up, so it comes first whatever the key | Model: `Message` is `PlaintextType`, 1 to 4096 bytes, and `Signature` is `CiphertextType`, at least 1 byte. Found by probing |
| `GetPublicKey` on a symmetric or HMAC key | `200` with the key's attributes and no `PublicKey` | The same. `TestKMSMultiAccounts::test_cross_accounts_access` calls it on a symmetric key and expects 200 | `GetPublicKey` API reference: a symmetric or HMAC key has no public key, and the call answers `UnsupportedOperationException` |
| `KeyAgreementAlgorithms` of a `KEY_AGREEMENT` key, in `CreateKey`, `DescribeKey` and `GetPublicKey` | Left out | `["ECDH"]` | Model, `KeyMetadata.KeyAgreementAlgorithms`, which `CreateKey` and `DescribeKey` answer: "The key agreement algorithm used to derive a shared secret."; `GetPublicKeyResponse.KeyAgreementAlgorithms` adds "This field is present only when the KMS key has a `KeyUsage` value of `KEY_AGREEMENT`." No snapshot records a `KEY_AGREEMENT` key's metadata |
| `CreateKey` of an ECC key with `KeyUsage` `ENCRYPT_DECRYPT` | Accepted, and the key lists `RSAES_OAEP_SHA_1` and `RSAES_OAEP_SHA_256` as its encryption algorithms | Accepted, as LocalStack does, and the key lists no encryption algorithm: the RSA ones do not apply to an ECC key | `CreateKey` API reference, `KeyUsage`: an ECC key other than SM2 takes `SIGN_VERIFY` or `KEY_AGREEMENT`, so AWS refuses the pair. No snapshot records it, so CreateKey follows LocalStack |
| `_custom_key_material_` that is a private key of another size, curve or type than the `KeySpec` (an RSA 4096 key under `RSA_2048`, a P-384 key under `ECC_NIST_P256`, an RSA key under an ECC spec), or DER with a byte after the key | `200`: the key is kept and signs with the supplied key, and `Sign` answers 500 when the key's type does not fit the spec. A byte after the key is `500 InternalError` | `400 ValidationException` at `CreateKey`, naming the size or curve found, or "not a DER private key" | No AWS source: the tag is LocalStack's. Found by probing |
| `Sign`, `Verify` and `DeriveSharedSecret` on a key pending import | `Sign` and `DeriveSharedSecret` answer `200`; `Verify` answers `400 KMSInvalidSignatureException` | `400 KMSInvalidStateException`, "`<key ARN>` is pending import.", as `Encrypt` and `GenerateDataKey` answer | Key states of AWS KMS keys: a key pending import fails every cryptographic operation. Found by probing |
| `ECC_SECG_P256K1` signatures | Made by OpenSSL with a random nonce; about half are high-S (11 of 30 in the run) | Made by the secp256k1 dependency, deterministic (RFC 6979) and always low-S. `Verify` accepts a high-S signature, as LocalStack does | AWS's answer is not recorded. Found by probing |
| `ListGrants` with a `Marker` whose grant was revoked, or that names no grant of the key | Paging starts again at the first grant, so a grant already listed comes back | The same | AWS's answer is not recorded. Found by probing |
| `EnableKeyRotation` and `DisableKeyRotation` on a key automatic rotation cannot turn, and `RotationPeriodInDays` outside 90 to 2560 | `200`: an RSA, ECC or HMAC key, or one of imported material, records the setting, and any period is kept | `400 UnsupportedOperationException` with no message for a spec other than `SYMMETRIC_DEFAULT`, and "`<key ARN>` origin is EXTERNAL which is not valid for this operation." for an `EXTERNAL` key, after the key's state is checked; `400 ValidationException`, "Value '`<n>`' at 'rotationPeriodInDays' failed to satisfy constraint: Member must have value greater than or equal to 90" (or "less than or equal to 2560"), before the key is looked up. The messages are those AWS gives `RotateKeyOnDemand` (aws.validated); for these calls they are unverified. The parity suite enables rotation only on symmetric keys with periods of 90, 180 and none (`grep -rn enable_key_rotation tests/`) | `EnableKeyRotation` API reference: "You cannot enable automatic rotation of asymmetric KMS keys, HMAC KMS keys, KMS keys with imported key material, or KMS keys in a custom key store"; `DisableKeyRotation` says the same. Model: `RotationPeriodInDaysType` is 90 to 2560 |
| `ReplicateKey`'s `Policy` and `Tags` | The replica keeps a copy of the primary's policy and no tags; `ReplicaPolicy` and `ReplicaTags` are not answered | The replica gets the request's `Policy`, or the default key policy, and the request's `Tags`, stored as given with no tag checks, and both are answered. As in LocalStack, the replica is a copy of the primary at that moment (material, earlier materials, rotation setting, state) and rotates apart from it afterwards; `UpdatePrimaryRegion` and `ListKeyRotations` answer 501 | `ReplicateKey` API reference: "If you do not provide a key policy, AWS KMS attaches the default key policy"; `Tags` "assigns one or more tags to the replica key". The aws.validated snapshot of `test_replicate_key` answers `ReplicaPolicy` |
| `DeriveSharedSecret` with a peer `PublicKey` that parses but is not a key of the KMS key's curve (another curve, or an RSA key), and with a `Recipient` | `500 InternalError` from the key exchange; a `Recipient` is ignored and the secret answered in the clear | `400 ValidationException` with no message, as LocalStack answers a peer that does not parse; `501` for a `Recipient`: the envelope the other calls answer is not wired here, since no known client sends one | Model, `DeriveSharedSecretRequest.PublicKey`: a DER SubjectPublicKeyInfo of the peer's elliptic-curve key; that it must be of the KMS key's curve, and the error otherwise, are unverified. `DeriveSharedSecretResponse.SharedSecret`: with `CiphertextForRecipient` the secret is null or empty |
| `GetKeyPolicy` and `PutKeyPolicy` with no `PolicyName`, and the `PolicyName` `GetKeyPolicy` answers | `GetKeyPolicy` answers `400 NotFoundException`, "No such policy exists", and `PutKeyPolicy` `400 UnsupportedOperationException`, "Only default policy is supported". `GetKeyPolicy` answers `Policy` alone | No `PolicyName` is `default`: `GetKeyPolicy` answers the policy and `PutKeyPolicy` stores it. `GetKeyPolicy` answers `PolicyName` `default` beside `Policy`. Any other name answers as LocalStack does | Model, `GetKeyPolicyRequest.PolicyName` and `PutKeyPolicyRequest.PolicyName`: "If no policy name is specified, the default value is default"; `GetKeyPolicyResponse.PolicyName`. Found by the differential harness (`parity/diff`, `kms/policy/crud`) |
| `Truncated` in `ListKeys`, `ListAliases` and `ListGrants`, and `LastUpdatedDate` in `ListAliases` | `Truncated` only when it is true (it sends `false` for `ListKeyPolicies` and `ListResourceTags`); an alias has no `LastUpdatedDate` | `Truncated: false` on the last page, and each alias carries `LastUpdatedDate`, the time it was last pointed at a key | The Example Responses of the `ListKeys`, `ListAliases` and `ListGrants` API references end with `"Truncated": false`, and each `ListAliases` entry there carries `LastUpdatedDate`. Found by the differential harness |
| A required member missing from `UpdateKeyDescription` (`KeyId`, `Description`), `CreateGrant` (`KeyId`, `GranteePrincipal`, `Operations`), `DescribeKey` (`KeyId`) or `UntagResource` (`KeyId`, `TagKeys`) | `UpdateKeyDescription` and `CreateGrant` answer 200: the image passes a missing member to the provider as None, so `UpdateKeyDescription` stores None and `DescribeKey` then leaves `Description` out, and `_validate_grant_request`'s "not in data" check never fires, so a grant with no grantee is stored. A missing `Operations` reaches the same loop and answers `500 InternalError`, as do `DescribeKey` with no `KeyId` and `UntagResource` with no `TagKeys`. Both look the key up first, so `UpdateKeyDescription` of a key that does not exist answers `400 NotFoundException` whether or not it has a `Description` | `400 ValidationException`, "1 validation error detected: Value null at 'description' failed to satisfy constraint: Member must not be null", naming the member, one failure per missing member in the model's order, and nothing changes. The request is checked before the key is looked up, so a missing member of a call on a key that does not exist answers this and not `NotFoundException`; `CreateGrant` checks its `Operations` enum there too. That order is inferred from AWS checking a model constraint before it runs the operation; no AWS answer to such a call is recorded | Model: `UpdateKeyDescriptionRequest`, `CreateGrantRequest`, `DescribeKeyRequest` and `UntagResourceRequest` list these members as required; KMS API reference, Common Errors, `ValidationException`. Found by the differential harness |
| `Sign` and `Verify` with `MessageType` `DIGEST` and a digest of the wrong length for an RSA key | `400 ValidationException`, "The provided data must be the same length as the hash algorithm's digest size." (the cryptography library's text) | `400 ValidationException`, "Digest is invalid length for algorithm `<algorithm>`." | `test_sign_verify` (aws.validated), the `bad-digest` snapshot |
## Services gostack does not build

A call to a service LocalStack has and gostack does not build, such as
`awslocal redshift describe-clusters`, answers LocalStack's
`501 InternalFailure` in that service's protocol, with the message
`Service 'redshift' is not enabled: gostack does not implement it` in place
of LocalStack's pointer to the `SERVICES` variable, which gostack does not
filter on. The first such call for each service logs one warning,
`gostack does not implement this service; its calls answer 501 service=redshift`.

A call signed for a service that is not in gostack's list of LocalStack's
services (`internal/route/known.go`), such as bedrock or eks, gets the same
answer, named after its signing name, where it used to fall through to S3 and
answer `NoSuchBucket`. Its protocol is read from the request: json with an
`X-Amz-Target`, query with a form body, rest-json otherwise, so a rest-xml
client (CloudFront, Route 53), a CBOR client, or a query call sent as a GET
gets the 501 status with a body it cannot parse. A call signed for
`s3express` or `s3-object-lambda`, which S3's own calls use, still reaches S3,
and so does a signing name that is not lowercase letters, digits and hyphens.
A path-style call whose first path segment names a bucket that exists is S3's
whatever it is signed for, as in LocalStack: GET `/foundation-models` signed
for bedrock lists that bucket when there is one.

## Request nesting limits

How deeply a request body may nest before gostack refuses it. Each bound sits
far above any real request: the deepest legitimate nesting found is a DynamoDB
item, which AWS caps at 32 levels of `M` or `L` (about 67 json levels with the
request around it), and the deepest S3 document nests eight elements. A body at
the 16 MiB cap built to nest as deeply as its syntax allows is answered in
under 0.5 s on every protocol, and the process keeps serving.

| Protocol | Bound | Over it | LocalStack |
|---|---|---|---|
| json 1.0, json 1.1, rest-json | 10,000 levels of arrays and objects: the limit of Go's `encoding/json/v2`, which every json body meets in `awsjson.Decode`. A recursive member (DynamoDB's `AttributeValue`) counts two levels per `M` or `L`. | `400 SerializationException` | `500`, "An unknown error occurred when trying to parse the request" |
| rest-xml (S3) | 64 elements, `restxml.MaxDepth` | `400 MalformedXML`. The decoder stops at the 65th open element without reading the rest, so a client still sending the body may see the connection close instead of the answer. | `500 InternalError` |
| query (SQS, STS, SNS) | The input shape. Generated decoding walks the operation's input shape and looks up the keys it expects, so a key nested deeper than the shape is ignored. No query input holds itself, and the generator refuses one that does, since its decoding would recurse once per level of a key. | Ignored | `500 InternalError` |
| Documents a service parses: S3 bucket and POST policies, SQS `Policy` and `RedrivePolicy`, STS SAML assertions | 10,000 levels, the limit of `encoding/json` and of `encoding/xml`'s `Unmarshal`. An S3 POST policy is also held to the 20 KiB of form fields before the file. The others are held to their length first, under "Request memory limits". | `PutBucketPolicy`: `400 MalformedPolicy`. `RedrivePolicy`: `400 InvalidParameterValue`. SAML: `400 InvalidIdentityToken`. Any SQS `Policy` that is not a json object is stored with 200, and a later `AddPermission` on that queue answers `500 InternalError`, as LocalStack does. | Not measured |

`Test_Gateway_DeeplyNestedBodies`, `Test_Decode_NestingBound`,
`Test_Decoder_NestedToTheBodyCap` and `Test_queryFile_RecursiveInput` pin these.
DynamoDB's own limit, 32 levels of `M` or `L` in an item or an expression
value, is its handler's (`value.MaxDepth`), answered as DynamoDB Local's
`ValidationException`.

## Request memory limits

LocalStack reads every request body whole and decodes all of it, so a 16 KB
gzipped body of empty batch entries costs it as much as the decoded 16 MiB
would. gostack bounds what one request may decode and what all requests may
hold at once (`docs/architecture.md`, "Request memory"). None of these limits
refuses a request a real SDK sends: the largest legal request of each kind
below decodes.

| Limit | What is refused | Answer |
|---|---|---|
| Decode budget: what decoding a body may hold, twice the decoded body plus 16 MiB (DynamoDB: 256 times, since its lists of small values decode into 164 to 199 times their bytes; every request AWS accepts by size is under it) | A body that decodes into more than that: `"Entries":[{},{},...]`, a lifecycle configuration of empty `<Rule/>`, `DeleteObjects` of empty `<Object/>`, `CompleteMultipartUpload` of empty `<Part/>` | json: `400 MalformedQueryString` for SQS, and `400 SerializationException` ("The request body decodes into more than gostack allows.") for the other json services, which is not their over-cap answer. S3: `400 MaxMessageLengthExceeded`. Refused while decoding, before the values are built. |
| Query pairs: 128 bytes charged per `name=value` pair against the same budget | A form of millions of short keys | `400 MalformedQueryString`, before the keys are parsed |
| XML tag length: 4 KiB from `<` to `>` | A start or end tag holding thousands of attributes or a very long name | `400 MalformedXML`, before the tag is built |
| In-flight bound (`GOSTACK_MAX_IN_FLIGHT_BODIES`) | A body over 64 KiB, or the decoding of any body past 1 MiB, that finds no room within 5 s. A body that states its length waits for all of it at once, with the room a json or xml body plans for decoding (twice its length), and holds nothing while it waits. | json: `400 ThrottlingException`. Query: `400 Throttling`. S3: `503 SlowDown`. SDKs retry all three. |
| SQS request length: 6 MiB and 64 KiB, the longest a valid request can be encoded (a 1 MiB message or batch with every character json's six-byte `\u` escape, plus room for the queue URL, ids and framing) | An SQS body longer than that, json or form, at `/` or at a queue URL. One that states its length is answered after its first 64 KiB, holding none of the in-flight bound; a chunked or gzip one is read up to the length and answered there. This holds with the in-flight bound off too. An unsigned form whose Action is only in its body is read whole to find its service, so it is bounded only by `GOSTACK_MAX_REQUEST_BODY`. The 1,048,577-byte message and batch AWS's own tests send are under it and reach the service unchanged. | `SendMessage`: `400 InvalidParameterValue`, "One or more parameters are invalid. Reason: Message must be shorter than 1048576 bytes.", as LocalStack answers a json one. `SendMessageBatch`: `400 AWS.SimpleQueueService.BatchRequestTooLong`, "Batch requests cannot be longer than 1048576 bytes. You have sent N bytes.", where N is the body's stated length, or 6,356,993 for a body of unknown length; LocalStack counts the messages' bytes. Any other operation: `400 MalformedQueryString`, the answer to a body over `GOSTACK_MAX_REQUEST_BODY`. LocalStack answers a form that states 2 MiB or more `500 InternalError` ("exception while calling sqs with unknown operation"); gostack answers it as a json one. The answer above the length is matched to LocalStack, not verified against AWS. |
| Go memory limit (set from the memory the process may use, or `GOMEMLIMIT`) | A DynamoDB body charged past twice its length plus 16 MiB, which every other service refuses, when the heap its decoded value can keep does not fit the room under the limit beside what is live, or when its turn does not come within 2 s. One such body is decoded at a time; another waits its turn in the order it joined, for up to 2 s from its first try, holding a heap reservation for its own bytes and none of the in-flight bound, and is served in its turn when it fits. Which bodies are throttled instead of waiting: [architecture.md, "The dense queue"](architecture.md#dynamodbs-decode-budget). One that reaches an idle server with room is served; with no limit read (darwin) the room fits every legal body beside an empty store. How the heap is bounded and the room weighed, and the measurements under 512 MiB and 256 MiB containers: [architecture.md, "DynamoDB's decode budget" and "Memory under a container limit"](architecture.md#dynamodbs-decode-budget). | No room: json `400 SerializationException`, "The request body decodes into more than gostack allows.", refused before the values are built; waiting does not make room for it. A body that fits alone can still get this answer beside another such body that is read but not yet waiting, when that body's bytes tip it (["The remaining too-large case beside another body"](architecture.md#dynamodbs-decode-budget)). A wait that ends first, a body that does not wait, or a waiting body turned away for the one being decoded: json `400 ThrottlingException`, which SDKs retry, since the body fits once the others are done. AWS has no equivalent: it accepts any request under its own size limits, and the refusal is gostack's, for a process that would otherwise be killed by its container. |
| Idle body (`GOSTACK_REQUEST_BODY_IDLE_TIMEOUT`) | A body of any size, stated length or chunked, that stops arriving for 20 s while its service reads it whole (not the fields of an S3 browser `POST` form, an SNS `/phone-opt-outs` body, or the first 64 KiB S3 reads of a `POST ?delete` or browser `POST` body to route it) | S3: `400 RequestTimeout`, "Your socket connection to the server was not read from or written to within the timeout period. Idle connections will be closed." json and query: the answer each gives a body it cannot read. The answer is sent and the connection closed after it. |
| Unread body after an early answer (HTTP/1.x) | A request answered before its body was read to the end, such as a `PutObject` to a bucket that does not exist, a body that does not decode, or an xml document whose body states more or lacks its last HTTP chunk, whose client stops sending | The answer is sent 1 s after the client last sent a byte, with `Connection: close`, and the connection is closed 500 ms later. A client still sending keeps the connection and gets the answer when its body ends, up to 256 KiB of it and 5 s after the answer started; one still sending at 5 s gets the answer then, with `Connection: close`. An `Expect: 100-continue` body never asked for, and the body of a request sent with `Connection: close` or as HTTP/1.0 without keep-alive, are answered at once with `Connection: close`: the FIN comes within 1 s and the connection is closed 500 ms after it. With more than 256 KiB of a stated length left, none of it is read: the answer is sent at once with `Connection: close`, the connection is half-closed and closed 500 ms later. After the idle body timeout it closes at once. HTTP/2 connections are not closed. A body that stops partway through what is decoded is the idle body above. The CORS `403`, preflight `204`, shutdown `503` and net/http `417` answers, are not covered: see architecture.md, "Open". |
| Policy length, checked before the document is parsed: SQS `Policy` and `RedrivePolicy` 8,192 bytes (SQS policy quotas, "Bytes: 8,192"); an S3 bucket policy 20 KB, 20,480 bytes (S3 User Guide: "Bucket policies are limited to 20 KB in size"); an STS `SAMLAssertion` 100,000 characters (botocore's `max` for `SAMLAssertionType`) | `SetQueueAttributes` or `CreateQueue` with a longer `Policy` or `RedrivePolicy`, an `AddPermission` or `RemovePermission` that would write a longer `Policy`, `PutBucketPolicy` with a longer policy, `AssumeRoleWithSAML` with a longer assertion | SQS `Policy`: `400 InvalidAttributeValue`, "Invalid value for the parameter Policy.". `RedrivePolicy`: `400 InvalidParameterValue`, "Invalid value for the parameter RedrivePolicy.". `AddPermission` and `RemovePermission`: `400 OverLimit`, "The Policy attribute would be longer than 8192 bytes.", an error botocore's SQS model lists for `AddPermission`; it lists none naming a limit for `RemovePermission`, whose write is longer than the policy it read only by the escapes json must write (`\u2028`). The policy is left as it was. A policy is written back with `&`, `<` and `>` as they are. S3: `400 MalformedPolicy`, "Policy exceeds the maximum allowed document size.". SAML: `400 ValidationError`, "1 validation error detected: Value at 'sAMLAssertion' failed to satisfy constraint: Member must have length less than or equal to 100000". The SQS and S3 codes are not verified against AWS, and no AWS document or `aws.validated` snapshot names them. LocalStack checks neither length and stores the document, so each code is the one LocalStack already answers for a value of that kind it refuses: an SQS attribute, a `RedrivePolicy`, an S3 policy. The S3 message is MinIO's for the same 20 KB limit; MinIO answers it with the code `PolicyTooLarge`, which neither AWS's documents nor botocore's S3 model name. |
| Internal API bodies: `POST /_localstack/health` and `/_gostack/health`, `PUT /_localstack/health`, the config updates (`POST /_localstack/config`, `POST` and `PATCH /_gostack/config`) | A json body that, with 64 times its length charged for decoding, finds no room in the in-flight bound within its wait. A body of 16 KiB or less charges nothing for decoding. A body over 1 MiB is not read past the read that finds it | No room: `503`, `{"error": "the request bodies in flight are at their bound; retry the request"}`, for health and config alike. Over 1 MiB: the answer to an invalid body, as before. LocalStack decodes every body it is sent. |
| S3 POST fields before the file: 20 KiB, with 8 KiB read ahead | A browser POST whose parts before the file part, headers included, run past that. mime/multipart reads a part's header lines whole, up to 10 MiB, before they can be counted, so the read itself is cut there. | `400 MaxPostPreDataLengthExceeded`, "Your POST request fields preceding the upload file were too large.", the answer already given to form fields over 20 KiB |

The largest legal requests that still decode, pinned by `Test_Gateway_WideBodies`:
an SQS `SendMessageBatch` of ten 256 KiB messages (json and query), a lifecycle
configuration of 1,000 rules, a `DeleteObjects` of 1,000 keys and a
`CompleteMultipartUpload` of 10,000 parts carrying every checksum.

## S3 limits

What S3 does not do, or does in part, so a client's expectations can be set.

| Area | LocalStack | gostack |
|---|---|---|
| `SelectObjectContent` | `501 NotImplemented`: its S3 provider has no handler for it at `8b9a79f`, and S3 has no fallback | `501 NotImplemented`, as LocalStack. No test covers it. |
| KMS | Validates and creates keys | As LocalStack: an `aws:kms` write with no key id gets a key S3 has KMS make on first use, with `CreateKey` and the description "Default key that protects my S3 objects when no other key is defined", one per account and region, kept in S3's persisted state. It is not `alias/aws/s3`, which names another key in KMS. `aws:kms:dsse` gets no managed key. With `S3_SKIP_KMS_KEY_VALIDATION=0` the key a `PutObject`, `CopyObject` or `CreateMultipartUpload` names, and the key of the object a `GetObject` reads, are looked up with `DescribeKey`: a missing key answers `400 KMS.NotFoundException` with KMS's message, a disabled one `KMS.DisabledException`, one pending deletion `KMS.KMSInvalidStateException`; any other typed 4xx error KMS answers passes as `400 KMS.<type>`, as AWS S3 prefixes KMS errors, while a 5xx answer, typed or not, and an answer with no error type are `500 InternalError` (LocalStack answers 500 for every KMS error but `NotFoundException`, `aws/handlers/service.py`, which is copied for a 5xx and not for a refusal). Its usage and spec are not checked, and a POST upload, a bucket's default key and `HeadObject` are never checked, as in LocalStack. A key ARN in another region than the bucket answers `400 KMS.NotFoundException`, "Invalid arn `<region>`", for an `aws:kms` write with or without the check; `aws:kms:dsse` keeps it as sent without the check, as LocalStack calls `get_kms_key_arn` for `aws:kms` alone. A `CopyObject` resolves its target's encryption after its source has been read and checked, then the object lock and the ACL, as LocalStack does: a missing source answers `404 NoSuchKey` whatever the encryption headers, a bad `x-amz-acl` with another region's `aws:kms` key answers `400 KMS.NotFoundException`, and a copy whose source condition or SSE-C check fails makes no managed key. With `S3_SKIP_KMS_KEY_VALIDATION=0` the key the request names is checked before the source is read, as LocalStack does, so a missing source with a key KMS lacks answers `400`, not `404`. A copy that fails on `If-None-Match`, `If-Match` or the metadata size, which come after the encryption is resolved, still makes the managed key, as LocalStack does. A bucket's `aws:kms:dsse` default rule gives an object no key, so there is none for `GetObject` to check, as in LocalStack. The managed key is S3's own state: with `PERSIST_S3=1` and `PERSIST_KMS=0` the next process still holds the ARN of a key its KMS no longer has, so a `PutObject` answers 200 with that old ARN, as LocalStack does, and a `GetObject` answers `400 KMS.NotFoundException` once `S3_SKIP_KMS_KEY_VALIDATION=0`. An object written before the managed key was made by KMS carries the ARN gostack then derived from the account and region, which no KMS holds, so that `GetObject` answers the same under the check. A key id sent with `AES256`, or with no algorithm and no default encryption of the bucket to give one, is dropped: the object has no key, where LocalStack keeps it and, with the check on, looks it up on `GetObject`. Object bodies are not encrypted, and the encryption context is not stored. |
| Event notifications | Deliver to SQS, SNS, Lambda and EventBridge | Deliver to SQS, SNS and Lambda. EventBridge targets are accepted and stored, and nothing is sent. A function target gets an `Invoke` with `InvocationType` `Event` made in process, in the account and region of the function's ARN, with the record LocalStack sends as the payload; Lambda answers once the event is queued, and the calls for one function run in the order the events were raised. A function that does not exist costs a log line, "Unable to send notification for S3 bucket". Unless `SkipDestinationValidation` is set, `PutBucketNotificationConfiguration` checks the function exists (see "Lambda"). A topic target gets an SNS `Publish` made in process, as the bucket's owner in the region of the topic's ARN, with the record LocalStack sends as the message and the subject `Amazon S3 Notification`; the calls for one topic run in the order the events were raised, and SNS puts each on its subscribers' lanes before it takes the next, so one key's events reach a subscribed queue in order. Unless `SkipDestinationValidation` is set, `PutBucketNotificationConfiguration` asks SNS for the topic's attributes (`400 InvalidArgument`, "Unable to validate the following destination configurations", argument value "The destination topic does not exist") and publishes the `s3:TestEvent` document to it, answering "Permissions on the destination topic do not allow S3 to publish notifications from this bucket" when SNS refuses it, as it does for a FIFO topic, which needs a message group. The topic's access policy is not read. The request's `X-Amzn-Trace-Id` goes to a queue as its trace header and is not sent to a topic, as in LocalStack. An event is delivered after the request is answered and is never dropped because others wait: S3's delivery queue has no bound, as LocalStack's notifier executor has none, and each queue and each topic is a lane of its own, so one that is slow or stuck holds up no other destination (a function is a lane as well) and the PUTs behind it never wait. The cost is memory in proportion to the events not yet delivered: measured on darwin, each waiting event holds about 1.6 to 1.8 KB of heap (a queue target 1.6 KB, a topic target 1.8 KB) and 3.6 to 4.1 KB of resident memory, so 1,000,000 waiting events are about 3.4 to 3.9 GB. At shutdown the queued events get the budget of the hub's drain of in-process calls (`Calls`, inside `SHUTDOWN_TIMEOUT`); past it the rest are cut and the count is logged, "in-process calls cut at shutdown", as SNS logs the deliveries it drops. A topic that signs an envelope for its subscribers (the default; `RawMessageDelivery` off) is the slow destination to expect: SNS spends about a millisecond signing each, and its lane runs one at a time. |
| S3 event documents: the JSON of a queue's body and of a topic's `Message` | `json.dumps` with its default separators, `", "` and `": "`. The `s3:TestEvent` document has `Service` first, then `Event`, `Time`, `Bucket`, `RequestId`, `HostId` | Compact: no space after `,` or `:`. Every member of both documents is in LocalStack's order, for every event S3 sends, in a queue's body, in a topic's raw message and in the `Message` of an envelope: in a `Records` document `x-amz-request-id` comes before `x-amz-id-2`, and `glacierEventData` is last on a completed restore. Parsed, every document is the same as LocalStack's | A client that parses the body sees no difference; one that compares the text sees the separators. The separators are left as they are. Found by probing |

## S3 wire details

What a raw HTTP client sees. SDK clients do not notice any of it.

- Every response carries `Server: AmazonS3` and `x-amz-id-2`.
- The ETag header is spelled `ETag`, and every `x-amz-*` response header is
  lower case, as in the S3 model.
- Response bodies use the root element names, the namespace and the member order
  of LocalStack's S3 serializer, and body timestamps end in `.000Z`.
- A `PostObject` form's fields before the file are capped at 20 KiB (see the
  `PostObject` row above).
- `GetObject` and `HeadObject` with `partNumber` name a part by the number it
  was uploaded as, the way `GetObjectAttributes` lists them. An object completed
  from parts 1, 3 and 5 answers `partNumber=3` with its second part and
  `partNumber=2` with `416 InvalidPartNumber` (`ActualPartCount` 3). Probed on
  LocalStack 8b9a79f.
- `CopyObject` refuses an `x-amz-checksum-algorithm` that is not `CRC32`,
  `CRC32C`, `CRC64NVME`, `SHA1` or `SHA256` (the names are case-sensitive) with
  `400 InvalidRequest`, as `CreateMultipartUpload` does.
- A `PostObject` policy condition that fails is quoted in the `AccessDenied`
  message as Python's `str()` writes it: an object keeps the policy's key
  order, and a float is written as Python's `repr` does (`1000000.0`, `1e+16`).

## DynamoDB operations

LocalStack serves DynamoDB by forwarding to Amazon's DynamoDB Local, rewriting
some requests and answers in its provider (`services/dynamodb/provider.py` at
8b9a79f). gostack runs a native engine (`docs/architecture.md`, "DynamoDB").
[features.md](features.md#dynamodb) lists the operations it builds and the ones
that answer `501 InternalFailure`, "API action '`<operation>`' for service
'dynamodb' not yet implemented", and agrees with `/_gostack/services`.
`DescribeEndpoints` is one it builds that the LocalStack image does not answer
(the row under "Where gostack follows AWS").

The LocalStack image answers `400 UnknownOperationException`, "An unknown
operation was requested.", for the 11 of those operations probed (the backup,
export, import, resource policy, global table settings, replica auto scaling and
contributor insights calls); the
other 10 that answered 501 then are unprobed. No test of LocalStack's suite
calls any of them: a grep of
`tests/aws/services/dynamodb` and `tests/aws/services/dynamodbstreams` at
8b9a79f for their boto3 names (`create_backup` ... `update_contributor_insights`)
finds none.
`DescribeContributorInsights` is served: it echoes `TableName` and
`IndexName` with `ContributorInsightsStatus` `DISABLED`, without checking the
table, as the image does.

DynamoDB Streams builds all four of its operations (`/_gostack/services`: 4 of
4). LocalStack serves them from Kinesis; gostack keeps the records itself, one
shard per stream, with no Kinesis behind it ("DynamoDB Streams", below).

Parity: every row of `tests/aws/services/dynamodb` and
`tests/aws/services/dynamodbstreams` that LocalStack passes, passes, except
these, excluded with their reasons in `parity/exclusions/dynamodb.yaml` and
`dynamodbstreams.yaml`:

| Reason | Rows | Why |
|---|---|---|
| `depends-on:kinesis` | 5 | The test reads a Kinesis stream: a table's Kinesis streaming destination, or LocalStack's Kinesis-backed stream listed by `kinesis.list_streams`. gostack stores destinations and delivers nothing to them. |
| `depends-on:cloudformation` | 1 | `test_table_v2_stream` provisions its table through a CDK stack. |
| `hard-skipped` | 2 | Skipped by the suite itself: `test_dynamodb_stream_records_with_update_item` always ("Flaky in CI"), `test_enable_kinesis_streaming_destination` on every run not against AWS. |

What LocalStack adds over DynamoDB Local is kept: account and region
namespacing with region `local` read as `us-east-1`, the `CreateTable` extras
(`TableId`, `SSEDescription`, `WarmThroughput`, index backfill fields), stream
record synthesis where a put that changes nothing leaves no record, Kinesis
destinations stored but not delivered, global tables in the 2017 and 2019
forms with the 2019 replica forwarding, tags, and time to live removal only on
`DELETE /_aws/dynamodb/expired` or the hourly sweep under
`DYNAMODB_REMOVE_EXPIRED_ITEMS`. The settings gostack honours and the
DynamoDB Local ones it ignores are in "DynamoDB" under the environment
variables, above.

## DynamoDB and KMS

A `CreateTable` with `SSESpecification` enabled and no `KMSMasterKeyId` takes
an AWS managed KMS key, as in LocalStack (`SSEUtils.get_sse_kms_managed_key`):
DynamoDB calls `CreateKey` through the gateway as the table's account and
region, with the description "Default key that protects my DynamoDB data when no
other key is defined", has KMS mark it `KeyManager` `AWS`, and reports its ARN
as `KMSMasterKeyArn`. Every table of that account and region gets the same key.
A table given a `KMSMasterKeyId` reports it as an ARN in the caller's account
and region and makes no key. KMS reads the manager from an internal call alone
(the `X-Gostack-Key-Manager` header on a call from inside the process); the
same header from a client is ignored and the key is `CUSTOMER`. Where gostack
differs:

- LocalStack keeps the key in a module-level dictionary keyed by region alone,
  so a second account's tables report an ARN of the first account's key id in
  the second account, which no KMS holds. gostack keeps one key per account and
  region, and asks KMS for the one it kept before it reuses it: a key KMS no
  longer has (a reset of KMS alone, or of an account and region under
  `DYNAMODB_SHARE_DB`) or one that is not enabled (`ScheduleKeyDeletion`,
  `DisableKey`) is replaced by a new one for the next such table.
- The kept key is DynamoDB's own state and is not persisted, as in LocalStack. A
  restart, or `/_gostack/state/reset` of the account or region, forgets it; a
  table made before keeps the ARN it was given, which with `PERSIST_DYNAMODB=1`
  and `PERSIST_KMS=0` names a key the next process's KMS lacks.
- A gateway that serves no KMS leaves `KMSMasterKeyArn` out of the
  `SSEDescription`. A KMS that fails the call makes `CreateTable` or
  `UpdateTable` answer `500 InternalServerError` naming the KMS error.
- `UpdateTable` with `SSESpecification`: LocalStack's provider acts on the
  member only when DynamoDB Local, which it forwards the request to, answers
  "Nothing to update", which is when no other member of the request changes
  anything. Then `Enabled` false drops the stored description and answers the
  one the table had with `Status` `UPDATING`, and `Enabled` true does nothing.
  In any other request the member does nothing. gostack applies it in every
  request, as the `UpdateTable` API reference documents the member as a change
  to the table's server-side encryption, and that decides. `Enabled` true with
  no key gives the table the managed key, made for the table's owning region,
  which is not the region of a replica's call, once the rest of the request has
  passed its checks: a refused update makes no key unless a concurrent update
  changes the table between the check and the update, and the key it then
  leaves is the shared one every such table takes. A key the request names is
  reported in the caller's account and region, as for `CreateTable`. `Enabled`
  false answers the `SSEDescription` the table had with `Status` `UPDATING`,
  whatever else the request changed, and `DescribeTable` then has none. A table
  that had none answers none. A request without the member leaves the
  encryption as it was and answers it with `Status` `ENABLED`, as LocalStack
  does.

## DynamoDB expressions and reads

- A request with two or more malformed `ExpressionAttributeNames` or
  `ExpressionAttributeValues` keys: gostack names the first in sorted order,
  LocalStack the first in the request's JSON order. The decoded request map
  keeps no order. With one bad key the answers are the same.
- `Scan` reads a table or a local index in DynamoDB Local's order: by the
  SHA-1 of "LocalDdb" and the hash key's bytes, then by range key. A parallel
  `Scan` splits that digest into `TotalSegments` equal ranges, so a segment
  holds the items DynamoDB Local's does, and an `ExclusiveStartKey` outside
  its segment is refused with "Exclusive start key must lie within the
  segment". A global index is read in value order of its hash key, its
  segments still split by the table's digest. Items with equal hash keys in a
  global index with no range key are read in table key order, where the
  image's order is neither that nor the digest's; the parity-diff corpus has
  no case that shows it.
- Arithmetic in an update expression stores its result in canonical form:
  `1.5 + 1.5` is `3` and a result of zero is `0`, where DynamoDB Local in the
  LocalStack image writes `3.0` and `0.0`. AWS trims trailing zeroes from
  numbers (the data types page of the developer guide).
- `ReturnItemCollectionMetrics` is accepted and never answered, as the
  LocalStack image does on every write.
- A `Query` asking `Select` `ALL_ATTRIBUTES` on a global index whose projection
  is not `ALL`: LocalStack's message names the index `id-index` whatever it is
  called; gostack names the index of the request. No snapshot pins the text.
- The legacy `KeyConditions`, `QueryFilter`, `ScanFilter`, `Expected` and
  `ConditionalOperator` translate to the same key condition and condition
  evaluator as the expressions. `UpdateItem` with `AttributeUpdates` is served
  by the same update path as `UpdateExpression`; the deviations below are the
  ones its probes found.
- An `AttributeUpdates` entry with no `Action`: LocalStack leaves the item
  alone; gostack applies it as `PUT`, the default botocore documents for the
  member ("PUT (default)").
- An `AttributeUpdates` `PUT` value nested 33 levels deep: LocalStack stores it;
  gostack refuses it, as the 32 levels AWS documents for a nested attribute.
- Several `AttributeUpdates` entries refused in one request: LocalStack names
  the first in the request's JSON order; gostack names the first in
  attribute-name order, as the decoded map keeps no request order.
- An `AttributeUpdates` `ADD` or `DELETE` of a number set: gostack compares the
  members as numbers, so `1.0` equals `1`. LocalStack's `ADD` answers "Input
  collection contains duplicates" for them and its `DELETE` removes nothing.
- A global index read that names an attribute the index does not project
  (`ProjectionExpression`, `AttributesToGet`, a PartiQL `SELECT` list, and a
  `Query` filter) is refused with the image's messages, as the Query and Scan
  pages say ("you can only request attributes that are projected into the
  index. Global secondary index queries cannot fetch attributes from the
  parent table."). The attributes are listed in the image's order, which is
  that of the `HashSet` it lists them from: by bucket of the set. Where two
  names fall in one bucket the image lists them in the order the set was
  filled, which gostack sorts by text, so a list of any length can order two
  names differently (seen from five names, and at 15 and 18); the same names,
  the same status. A `Query` filter lists them by name.
- A filter on an attribute an index does not project, where the image does not
  refuse it: a `Scan` of a global index and a statement's `WHERE` on one, which
  the image evaluates against the table's item and gostack against the
  index's, as the Query and Scan pages say a global index cannot fetch from
  the table; a `Scan` or a statement's `WHERE` on a local index, which gostack
  evaluates against the index's item as well, where the image evaluates the
  table's; and a `Query` filter on a local index, which the image refuses
  ("Secondary index X does not project one or more filter attributes") and
  gostack answers.
- A SELECT of paths in one list at different elements, as in `l[1][0],
  l[2].z`: ExecuteStatement keys a path through an element past the first by
  that element, and answers the elements the SELECT names together. The image
  also drops a later such path from the answer (`l[1].p, l[2].q.r` answers
  `l[1]` alone), and keys a path whose element comes after one that moved
  back by its full path (`l[1][0], l[0]` answers `l[0]` and `l[1][0]`);
  gostack answers each element under its own key (`l[1]` and `l[0]`). Paths
  through the same index of different lists (`m.l[1].p, n.l[1].q`) take one
  key, `l[1]`, which holds one value in both. When the paths share a key the
  image keeps one path by an order gostack does not reproduce (no rule we
  know fits every statement probed), and gostack keeps the first in name order that the item holds, with what that
  path names and nothing of the others; either way the answer is a path the
  statement names, never a value of a path it does not. An attribute named by
  the key itself (`"l[1]"`) keeps it in both. A statement with one path, or
  with all its paths in the first element they name, answers as the image
  does.
- A statement in a batch or a transaction whose key is over 2,048 bytes (a hash
  key) or 1,024 bytes (a range key): the image answers a batch statement's
  `ValidationError` with no `TableName` and a transaction's with a
  `CancellationReasons` entry for it; gostack names the table in the batch's
  answer and answers the transaction with the message alone.
- Inside `ExecuteTransaction`, an `EXISTS(...)` around anything but a `SELECT`
  that is an expression answers "Unsupported operation in transaction." as the
  image does, and outside one "EXISTS can only be used in ExecuteTransaction
  write requests." Where gostack still differs (probes of 75 statements):
  `EXISTS(())` and `EXISTS(a b)` are not well formed in the image and are the
  EXISTS answers here; `NOT EXISTS(...)` and `EXISTS(...) AND EXISTS(...)` are
  the EXISTS answers in the image and not well formed here; `EXISTS((SELECT
  ...))` is run in a transaction by the image and refused here; an `EXISTS` of a
  `SELECT` of an index is refused by the image ("Operations on indices are not
  supported in transactions") and run here; an `EXISTS` of a `SELECT` with no
  second condition, or none at all, answers "EXISTS() must contain a single
  item read with additional condition" in the image before a key error, which
  gostack names first.
- A PartiQL statement's own expressions are named before its table and key for
  an `UPDATE` and a `DELETE` (a function, an operand, an operator count, an
  overlap), and for a `SELECT` its list's and its `WHERE`'s errors (a function,
  an alias, an empty path step, an overlap), as the image does, before a missing
  table, key or index, in a batch and a transaction too. Not yet: an `UPDATE`
  with no `WHERE` at all names a missing table here and the missing key
  condition in the image; a `WHERE` that is no condition (`x`, `TRUE`, `1`,
  `size(x)`) is refused as the image does, "WHERE clause must contain an
  expression that resolves to a boolean", before the table; one under an `AND`,
  `OR` or `NOT` (`id = 'a' AND x`, `NOT x`, `AND size(x)`) is refused here in
  other words than the image's ("The arguments to AND/OR must be Expressions",
  "The argument to NOT must be a Type or Expression", "Incorrect operand type
  for operator or function; operator or function: AND, operand type: N") only
  when the table and the key are there: gostack answers the syntax error of the
  expression the statement is rendered to, or its `size` message, and before
  that a missing table or key, which the image names after its own words;
  `x IN 5` is refused in other words by the parser (the image: "IN operator
  must have a left hand argument of type Variable Reference and right hand
  argument of type Seq"); a `DELETE` whose extra condition fails on an item that
  is not there answers `ConditionalCheckFailedException` here and `200` in the
  image; a transaction prefixes a projected function's "Unexpected path
  component" with the statement's index in the image and not here; an
  `INSERT ... RETURNING` in a transaction lacks the `TransactStatements[i]`
  prefix (as on main). A `SELECT`'s own alias, empty step or `WHERE`
  function (`UPDATE ... SET m[''] = ?` too) is read in the image before the
  count of its `?` parameters, and here after it; a function of its list is
  raised by the parser here as in the image, before the count. The image reserves
  `ALL`, `DISTINCT`, `AS`, `ASC`, `DESC`, `LIMIT`, `MODIFIED`, `OLD`, `NEW`,
  `ONLY`, `PIVOT` and `UNPIVOT` (gostack does too). Two clauses the image parses
  and refuses are not well formed here: `SELECT VALUE x ...` ("Select
  projection doesn't support value or pivot keywords") and a `LIMIT` ("Unsupported
  clause: LIMIT at 1:40:1"). Other keywords the image reserves were not probed.
- `RETURNING ALL NEW a` (no `*`): the image answers "Expected '*' after (
  MODIFIED | ALL ) ( NEW | OLD ) in RETURNING clause" after the statement's
  own expressions and the table and key; gostack answers "Statement wasn't well
  formed". A path step the image reads in another way than gostack: `['x']` at
  the start of a path ("Unexpected path component"), `m[?]`, `l[-1]` ("List
  index is not within the allowable range"). `ORDER BY` of a path (`m['x']`,
  `m.x`, `l[0]`) and a `WHERE` below a key attribute (`id['x']`, `id.x`) are
  refused as the image does, "Argument to ORDER BY must be of type
  VariableReference. Type: PATH" and "Key attributes must be scalars", where
  the table has the key. A `SELECT` also refuses a path below a key attribute
  of one of the table's indexes, in its `WHERE` and its list, with the image's
  "IndexKey: g". A single `DELETE` or `UPDATE` through `ExecuteStatement` or
  `BatchExecuteStatement` is refused the same way, by the check `DeleteItem`
  and `UpdateItem` make, so `DELETE ... WHERE id = 'a' AND g['x'] = 'a'` on a
  table with an index on `g` answers "IndexKey: g". In `ExecuteTransaction`
  that write runs: it compiles to `TransactWriteItems`, and DynamoDB Local's
  `TransactWriteItems` makes no check of paths below a key. No probe of the
  image covers that case. `ORDER BY x` on a non-key attribute answers `200` here,
  where the image answers "Variable reference x in ORDER BY clause must be part
  of the primary key"; an `ORDER BY` with a `WHERE` that pins no hash key
  answers "Must have at least one non-optional hash key condition in WHERE
  clause when using ORDER BY clause." in the image, and here the `ORDER BY`
  path message or `200`; and an `ORDER BY` of a missing index answers `500` in
  the image.
- Forms the image parses and gostack does not (`LIMIT`, `SELECT VALUE`, `x IN
  5`, `RETURNING ALL NEW a`, `m[?]`, `l[-1]`) are no kind for the check that
  refuses reads and writes together, where the image counts each as the kind it
  is: a batch of an `UPDATE` and one of them applies the `UPDATE` beside the
  statement answered "Statement wasn't well formed", where the image refuses the
  batch. That is as on main.
- `ExecuteTransaction` refuses a `SELECT` of an index with "Select statements
  within ExecuteTransaction must specify the primary key in the where clause.";
  the image answers "Reads on indices are not supported within transactions.".
  `BatchExecuteStatement` with an unknown `ReturnValuesOnConditionCheckFailure`
  answers a `500 InternalFailure` for a write in the image (a LocalStack
  crash), `200` with the statement answered for a read; gostack answers the
  statement's `ValidationError` for both.
- A legacy filter or `Expected` with two or more invalid conditions: gostack
  names the first in attribute-name order, the image the first in the request's
  JSON order, which the decoded map does not keep. With one invalid condition
  the answers are the same.
- `ConditionalOperator` of a value other than `AND` or `OR`: LocalStack
  answers `500 InternalFailure`; gostack answers the model's enum
  `ValidationException`, as botocore defines the shape. The same goes for a
  `KeyConditions` range key condition with `NE`: `500` there, `400` "Query key
  condition not supported" here, the message the hash key gets.
- A `Scan` or `Query` of a local secondary index that asks for an attribute the
  index does not project (`AttributesToGet`, `ProjectionExpression`, or
  `Select` `ALL_ATTRIBUTES`) with `ReturnConsumedCapacity` `INDEXES` reports
  the fetched table items' read units under `Table`, plus the index's own.
  Each fetched item is rounded up to 4 KB on its own, as the developer guide's
  local secondary indexes page ("The size of each matching item in the base
  table, with each item individually rounded up to the next 4 KB") and the
  image's `Query` both charge it: six fetched items cost 3 units. A `Scan` is
  charged the same way; no differential case covers its capacity.
- Two document paths that overlap or conflict in an `UpdateExpression` or
  `ProjectionExpression` with three or more paths: the error names, as its
  second path, the first entry of the image's `java.util.HashMap` at each
  level, which gostack models from the names' `String.hashCode`. When nine or
  more sibling names share one hash bucket (names crafted to collide), the
  image's table resizes or treeifies in a way gostack does not model, and the
  message may name a different second path. The request is rejected or
  accepted the same either way. A PartiQL `UPDATE` and `SELECT` add their paths
  first to last in the statement's order. A `SELECT` list is checked for overlap
  whatever its size, and a list that overlaps is answered with the overlap.
- A PartiQL statement's text is held to 8,192 bytes, and the expressions it
  compiles to to no size, as in the image; the 300 operators and 100 `IN`
  operands of any expression hold for it. A `WHERE` of 4,000 parentheses nested
  (an 8,055-byte statement) is answered `500 Internal Server Error` by the
  image, where it answered 3,000 deep: gostack's answer, the statement's, is
  kept, and the image's `500` is not copied.

## DynamoDB batches and transactions

The LocalStack column is what the LocalStack 8b9a79f image answered in a probe.

| Behavior | AWS | LocalStack | gostack |
|---|---|---|---|
| Consumed capacity of a transaction | The developer guide's rule for transactions: each action costs twice what it costs alone, two write units per 1 KB written and two read units per 4 KB checked | DynamoDB Local collapses equal per-action amounts, so several equal writes can report less than twice their units | Twice each action's own units, index units included, summed per table (`transactCapacity`) |
| `BatchWriteItem` with no `RequestItems`, `TransactWriteItems` or `TransactGetItems` with no `TransactItems` | `400 ValidationException`: the member is required | `500 InternalError` from a Python `NoneType` error (`BatchGetItem` with no `RequestItems` answers 400) | `400 ValidationException`: `BatchWriteItem cannot have a null or no requests set`, or `Value null at 'transactItems' failed to satisfy constraint: Member must not be null` |
| A `BatchWriteItem` request throttled by `DYNAMODB_*ERROR_PROBABILITY` | An item in `UnprocessedItems` was not written | Returned in `UnprocessedItems` and written anyway: the provider still forwards the whole batch | Returned in `UnprocessedItems` and not written |
| `{"N": "1"}` and `{"N": "1.0"}` as keys of one table | One number: the data types page trims leading and trailing zeroes, so they name one item | `BatchWriteItem` and `TransactGetItems` call them duplicates; `TransactWriteItems` and `BatchGetItem` treat them as two items and answer 200 | One key everywhere: each operation reports its duplicate error |
| A `ClientRequestToken` reused more than 10 minutes after its transaction | The `TransactWriteItems` reference: after 10 minutes the request runs as a new one | Answers 200 and writes nothing, for the same request or a different one | Runs as a new transaction and writes |
| A transaction that repeats an item | No recorded answer | Checks the values and expression syntax of every action first. Then, when a repeated action fails on its own (a condition, a key type, an update that cannot apply, an item too large), that failure, as `TransactionCanceledException` with reasons or a plain `ValidationException`; only when they pass, the duplicate error. A failing condition on another item still answers the duplicate error. | The duplicate error, checked action by action, so it also comes before a syntax error in a later action. Matching the image would need the duplicate check to wait for execution, which gostack does not do. |
| One batch naming a table by name and by ARN | No recorded answer | `BatchGetItem` returns the item once but reports capacity twice; `BatchWriteItem` reports one write's capacity for two puts | Both entries are one table: `BatchGetItem` returns the item once per entry, and capacity sums both |
| A reused `ClientRequestToken` on a different request that also fails validation | No recorded answer | Checks the values and expression syntax of every action, then the token (`IdempotentParameterMismatchException`), then table names, lookup, keys and duplicates | Checks each action in order, names, lookup and keys included, before the token, so a missing table or a bad key answers its own error first. Matching needs the validation split in two passes, which gostack does not do. |
| Order of `ConsumedCapacity` and of the first error across tables in a batch | No recorded answer | Java hash order of the table names; two names in one hash bucket keep the request's order | Java hash order; two names in one bucket go in sorted order, because `RequestItems` decodes into a Go map that keeps no request order |

## DynamoDB Streams

LocalStack backs streams with Kinesis; gostack keeps them natively, one shard
per stream (`internal/service/dynamodb/stream`). The LocalStack column is what the
8b9a79f image answered in a probe.

| Behavior | LocalStack | gostack | Source |
|---|---|---|---|
| A put that leaves the item's values unchanged but spells a number differently, `{"N": "1.0"}` over `{"N": "1"}` | A `MODIFY` record | No record: values are compared canonically | The data types page: leading and trailing zeroes are trimmed, so the item is unchanged |
| `SizeBytes` of a record | The size of DynamoDB Local's JSON record | The item size of `Keys` plus the images the view type includes | The aws.validated snapshots of `test_batch_write_items_streaming` and `test_transact_write_items_streaming`: 12, 16, 26, 38, 43, 46 |
| `UpdateTable` enabling a stream on a table whose stream was disabled | `500 InternalError`: the Kinesis stream already exists | A new `LatestStreamLabel` and a new shard; the old stream's records are no longer readable | The `StreamSpecification` reference: enabling assigns a new label |
| A bogus shard id, an unparsable iterator, `AT_SEQUENCE_NUMBER` without `SequenceNumber`, `Limit` 0 | `500 InternalError` from the Kinesis call behind it | `ResourceNotFoundException` for the shard; `ValidationException` for the rest, `Limit` with the model's constraint message | The DynamoDB Streams API reference's errors and the model's `min` |
| `DescribeStream` with no `StreamArn` | `400 ResourceNotFoundException` "Requested resource not found: Stream: None not found" | `400 ValidationException` "Value null at 'streamArn' failed to satisfy constraint: Member must not be null" | The model marks `StreamArn` required |
| `ListStreams` with `Limit` | Ignores it | Pages by it, with `LastEvaluatedStreamArn` | The `ListStreams` reference |
| `ListStreams` with no `TableName` in a region a table is replicated to | Leaves the replica's stream out | Lists it, with the caller's region in the ARN | AWS gives every replica its own stream |

## SNS topics, signing and parity

| Behavior | LocalStack | gostack | Source |
|---|---|---|---|
| FIFO topic deduplication | None at the topic: every publish is delivered, and each FIFO queue deduplicates on its own | The topic deduplicates, as AWS does. A message whose deduplication id (`MessageDeduplicationId`, or with `ContentBasedDeduplication` the SHA-256 of the message) the topic took in the last 5 minutes is accepted, answers the first message's `MessageId` and `SequenceNumber`, and is not delivered again. Under `PERSIST_SNS` the window survives a restart: a save writes the ids the window still holds, each as the time of the save less its age on the monotonic clock (so a wall clock that stepped since the id was taken does not change how old the saved id is), and a restored id is placed by how long ago its saved time was, on the monotonic clock, so a wall clock that steps back during the run does not stretch the window. No timer runs: an idle topic holds its window until its next publish or save. | `test_publish_to_fifo_topic_deduplication_on_topic_level` (`aws.validated`) |
| Protocols delivered to | SQS, HTTP, HTTPS, Lambda, Firehose, email (through SES), application endpoints and SMS | SQS, HTTP, HTTPS and email are delivered; `email` and `email-json` go through gostack's own SES (see the SNS `email` row below). Application endpoints and SMS are recorded and never sent (next section). A `lambda` or `firehose` subscription is accepted and stored, and nothing is delivered to it until gostack has the service. | Design decision: Lambda and Firehose are out of scope until their services exist |
| `PublishBatch` with no entries | `500 InternalError`: "exception while calling sns.PublishBatch: object of type 'NoneType' has no len()" | `400 EmptyBatchRequest`: "The batch request doesn't contain any entries." | The `PublishBatch` API reference lists `EmptyBatchRequest` among its errors; LocalStack takes `len()` of the missing list. Run against the image. |
| A `PublishBatch` entry with no `Message` member | `500 InternalError` ("object of type 'NoneType' has no len()") for the whole call, and no entry is published | `400 ValidationError` for the whole call, naming the first such entry: "1 validation error detected: Value null at 'publishBatchRequestEntries.2.member.message' failed to satisfy constraint: Member must not be null". It is checked before the topic is looked up, and no entry is published | The model marks `PublishBatchRequestEntry.Message` required, and AWS checks a required member before it runs the operation, as for every query protocol service; no AWS answer to this call is recorded, and LocalStack's crash is not copied. The differential harness pins it (`known/sns.yaml`, `sns/publish/batch#7`); `Test_Provider_PublishBatch_missing_message` pins it in the provider. |
| A `PublishBatch` entry with `Message` empty | `200`, the entry `Successful`. A subscriber without raw delivery is sent the envelope with `"Message": ""`. A raw SQS subscriber gets nothing: SQS refuses the empty body ("The request must contain the parameter MessageBody", in the container log). The same on a FIFO topic | The same. An empty `Message` is taken as any other text, as it is for one space; only the raw SQS delivery is refused | No AWS page or snapshot covers it, so LocalStack's answer stands (image cases std 1, std 2, fifo 1 and fifo 4). `Test_Provider_PublishBatch_empty_message` pins std 1 and std 2, `Test_Provider_PublishBatch_empty_message_fifo` fifo 1 and fifo 4. |
| A `PublishBatch` entry with `Message` empty and `MessageStructure` `json` | `400 InvalidParameter`: "Invalid parameter: Message Structure - JSON message body failed to parse" | The same, as for `Publish` | Image case std 4. `Test_Provider_PublishBatch_validation`, "empty message under json". |
| A `PublishBatch` of one entry of 262,144 bytes and an empty entry that carries an attribute | `400 BatchRequestTooLong`: the empty entry's attribute name, type and value count in the total. Without the attribute the batch is `200` | The same | Image cases std 8 and std 9. `Test_Provider_PublishBatch_validation`, "batch too long with an empty entry's attribute", pins std 8; `Test_Provider_PublishBatch_empty_entry_beside_a_full_one` pins std 9. |
| A `PublishBatch` entry to a FIFO topic with `MessageGroupId` empty | `200` with every entry `Successful`, and then nothing from that batch reaches a FIFO queue, the good entries included: the `SendMessageBatch` is refused ("The request must contain the parameter MessageGroupId", in the container log) | `400 InvalidParameter`: "Invalid parameter: The MessageGroupId parameter is required for FIFO topics", as for a missing group id | The `PublishBatchRequestEntry` API reference (`MessageGroupId`): "You must associate a non-empty MessageGroupId with a message. If you do not provide a MessageGroupId, the action fails." Image case fifo 3. |
| `TagResource` with no `Tags`, `UntagResource` with no `TagKeys`, `SetSMSAttributes` with no `attributes` | `500 InternalError`: "'NoneType' object is not iterable", or for `SetSMSAttributes` "'NoneType' object has no attribute 'items'" | `400 ValidationError`: "1 validation error detected: Value null at 'tags' failed to satisfy constraint: Member must not be null", naming `tagKeys` or `attributes` for the others, and nothing changes. An empty list or map is decoded as a missing one, so it is answered the same | The model marks each member required; no AWS answer is recorded, and a crash is not copied. Pinned in `known/sns.yaml` (`sns/topic/tags#13`, `#14`, `sns/sms/attributes#4`) and by `Test_Provider_tags` and `Test_Provider_SMS_attributes`. |
| Field order of the JSON envelope a subscriber is sent | Python dict order: `Type`, `MessageId`, `TopicArn`, `Message`, `Timestamp`, `UnsubscribeURL`, `Subject`, `MessageAttributes`, `SignatureVersion`, `Signature`, `SigningCertURL`. On a FIFO topic the members are `Type`, `MessageId`, `TopicArn`, `Message`, `Timestamp`, `UnsubscribeURL`, `Subject`, `MessageAttributes`, then `SequenceNumber` last, with no signature members (image case) | AWS's order: `Type`, `MessageId`, `SequenceNumber` (FIFO), `TopicArn`, `Subject`, `Message`, `Timestamp`, `SignatureVersion`, `Signature`, `SigningCertURL` (no signature fields on a FIFO topic), `UnsubscribeURL`, `MessageAttributes`, written sorted by name. The bytes within a member follow `json.dumps`. A JSON parser sees the same object | The SQS bodies of LocalStack's `aws.validated` snapshots and the AWS HTTP/HTTPS confirmation document; the snapshot comparison parses the JSON, so no row depends on the order. The signature covers the fixed canonical string, not the bytes of the envelope. |

**Signing.** gostack signs a delivered message with SignatureVersion 1
(SHA1withRSA) or 2 (SHA256withRSA), PKCS #1 v1.5, under its own RSA-2048 key and
a self-signed certificate (common name "gostack TEST SNS Root Certificate
Authority", valid one year). The pair is generated the first time the process
signs or serves the certificate, and is not persisted, so a restart changes the
key; a subscriber that cached the certificate fetches it again from
`SigningCertURL`. LocalStack does the same with its own issuer name:
`certificate.py` generates a pair each time the process starts and ships no
fixed key, so nothing of LocalStack's or AWS's is copied. The certificate is
served at `/_aws/sns/SimpleNotificationService-6c6f63616c737461636b69736e696365.pem`
whatever `GOSTACK_COMPAT_PATHS` says, and `SigningCertURL` names that path on
`SNS_CERT_URL_HOST` when it is set and on the external URL otherwise.

**What the parity suite does not run.** 17 of LocalStack's 208 SNS tests are
excluded in `parity/exclusions/sns.yaml`, each with its reason:

- 11 `requires_in_process`: each reads SNS's store through
  `SnsProvider.get_store`, which no container outside the server can reach.
  `test_email_sender` runs through the config bridge
  (`parity/bridgeable.yaml`).
- 5 skipped by LocalStack's own suite (`pytest.mark.skip`, or skipped unless run
  against AWS).
- 1 `depends-on:firehose`: a Firehose delivery stream that writes to S3.

Eleven more rows that LocalStack marks `requires_in_process` run, through
`parity/bridgeable.yaml`: eight rows of five tests that need only the runner's
`HTTPServer` as a subscription endpoint, both `test_cert_endpoint_host` cases,
which patch only `SNS_CERT_URL_HOST`, and
`test_opt_out_phone_number_via_endpoint`.

## SNS platform applications, endpoints and SMS

Where gostack's platform application, platform endpoint and SMS operations
differ from LocalStack. Each row has a recorded AWS answer or a reference page, or
it is a LocalStack crash or leaked state that is not copied.

| Behavior | LocalStack | gostack | Source |
|---|---|---|---|
| Credentials (`PlatformPrincipal`, `PlatformCredential`) of a platform application | `CreatePlatformApplication` drops them, `SetPlatformApplicationAttributes` stores them as attributes and `GetPlatformApplicationAttributes` returns them | Both calls drop them, and `GetPlatformApplicationAttributes` never returns them | `GetPlatformApplicationAttributes` API reference lists the attributes it returns, and neither credential is among them. The `test_get_platform_application_attributes` snapshot, taken after a create with both, holds only `Enabled`. |
| `CreatePlatformApplication` with attributes but neither credential | Crashes (`attributes.pop` raises `KeyError`) | Creates the application | A crash is not copied. |
| `CreatePlatformApplication` for a name and platform that exist | Replaces the application and leaves its endpoints in the store | Replaces the attributes and keeps the endpoints | Leaked state is not copied. |
| A new `Token` set through `SetEndpointAttributes`, then `DeleteEndpoint` | The application keeps finding the endpoint by its first token, and `DeleteEndpoint` removes the entry of the new one, so the first token stays registered to a deleted endpoint | The new token replaces the old as the key the application finds the endpoint by, and `DeleteEndpoint` removes it | Leaked state is not copied. |
| `MonthlySpendLimit` in `SetSMSAttributes` | `400 InvalidParameter`: "MonthlySpendLimit is not a valid attribute" | Accepted | `SetSMSAttributes` API reference lists it. |
| `DefaultSenderID` in `SetSMSAttributes` | Never checked: LocalStack reads the name `DefaultSendID`, which no call can set | 1 to 11 alphanumeric characters with at least one letter, else `400 InvalidParameter`: "DefaultSenderID is not a valid attribute" | `SetSMSAttributes` API reference: "The sender ID can be 1 - 11 alphanumeric characters, and it must contain at least one letter." The message follows LocalStack's form for the other attributes; no recorded AWS answer. |
| `GetSMSAttributes` in a region that set none | Stores `MonthlySpendLimit` `1` on the first read | Reports `1` and stores nothing, so a read does not mark the service dirty | `test_get_sms_attributes_from_unmodified_region` snapshot (`MonthlySpendLimit` `1`) |
| Two invalid attribute names in one `SetSMSAttributes`, `SetEndpointAttributes` or `CreatePlatformEndpoint` call | The error names the first in request order | The error names the first in sorted order: the generated decoder hands the handler a map, which keeps no order. One invalid name is reported the same in both. | No AWS answer recorded. |
| `POST /_aws/sns/phone-opt-outs` with a body that is not a JSON object | Crashes with a 500 | `400` with `{"error": ...}` | A crash is not copied. |
| `Publish` to a `GCM` endpoint with `LEGACY_SNS_GCM_PUBLISHING` | Posts to `fcm.googleapis.com` | Records the message, as for every platform. The setting has no effect. | gostack makes no outbound call to a real push provider. |

`CreateSMSSandboxPhoneNumber`, `DeleteSMSSandboxPhoneNumber`,
`GetSMSSandboxAccountStatus`, `ListSMSSandboxPhoneNumbers`,
`VerifySMSSandboxPhoneNumber` and `ListOriginationNumbers` answer `501`. LocalStack
has no handler for them either, and no test calls them.

Messages to platform endpoints and phone numbers are recorded and never sent. They
are listed at `/_gostack/services/sns/platform-endpoint-messages` and
`/_gostack/services/sns/sms-messages` (also under `/_aws/sns/`, unless
`GOSTACK_COMPAT_PATHS=0`), and `POST /_gostack/services/sns/phone-opt-outs` opts a
number out.

## SNS delivery

| Behavior | LocalStack | gostack | Source |
|---|---|---|---|
| Deliveries waiting to be sent | Queued without bound on its executor: a publish never waits, and memory grows while a destination is slow | The same bound, none: each destination (a queue, or a dead-letter queue) has a lane that holds any number of deliveries, a publish never waits for them, and none is dropped for lack of room while gostack runs. Memory grows with the deliveries waiting for a slow destination; each holds one body, and its dead-letter call is built only if the delivery fails. Those still waiting at the end of a shutdown's drain are cut and counted | Design decision of 2026-11-20, which replaced the bounded lanes. Model in `architecture.md`, "SNS delivery". |
| HTTP and HTTPS endpoints: who they can be | Whatever URL the subscriber gave: LocalStack posts to it, inside or outside the host | The same. gostack is a local emulator and makes no check on the address, so a subscription can make it post to any host its network reaches, a private one included | Design decision |
| HTTP and HTTPS: TLS and redirects | `requests.post(..., verify=False)`: certificates not verified, redirects followed (up to 30) | Certificates not verified; redirects followed, up to net/http's 10, a 301, 302 or 303 turning the POST into a GET as requests does | `publisher.py` HttpTopicPublisher._publish |
| HTTP and HTTPS: one delivery's time | No timeout: a hung endpoint holds one of the executor's ten threads for good | 10 s for the delivery, redirects and the answer included; past it the delivery fails | Design decision |
| HTTP and HTTPS: failure | An exception or an answer of 400 or more; no retry. The message goes to the subscription's dead-letter queue, as the body sent and no attributes, except an `UnsubscribeConfirmation`, which is never dead-lettered | The same; without a dead-letter queue the delivery is dropped and counted. A read of the answer that fails fails the delivery too, as requests' read raises: a 200 whose body the 10 s timeout cuts is dead-lettered, not counted as taken. Only the first 64 KiB of an answer's body is read, and an answer whose status line and headers pass 64 KiB fails the delivery | `publisher.py` HttpTopicPublisher._publish, `dead_letter_queue.py` |
| HTTP and HTTPS: `DeliveryPolicy` | Stored and returned; only `requestPolicy.headerContentType` (or the topic's `<protocol>.defaultRequestPolicy.headerContentType`) is applied. The retry policies are not | The same: the retry and throttle settings are not applied. A policy LocalStack cannot read fails the delivery there before it posts (it goes to the dead-letter queue): one that is not JSON, one that is not an object such as `[]`, or a `headerContentType` that is not a string. gostack posts it anyway, with the topic's content type or the default `text/plain; charset=UTF-8` | `publisher.py` HttpTopicPublisher._get_content_type |
| SQS: `DeliveryPolicy` | Stored and returned, never applied: SNS's retries are for HTTP and HTTPS only, and a delivery SQS refuses is not retried | The same | `publisher.py` SqsTopicPublisher; "Amazon SNS message delivery retries" lists the delivery policy for HTTP/S only |
| FIFO topic `ArchivePolicy` and a subscription's `ReplayPolicy` | `ArchivePolicy` is stored as any topic attribute and returned, and nothing is archived. `ReplayPolicy` is refused: `400 InvalidParameter`, "Invalid parameter: AttributeName", as it is not among `VALID_SUBSCRIPTION_ATTR_NAME` | The same: no archive, no replay, and no `BeginningArchiveTime` or `ArchivePolicy` subscription attribute | AWS archives and replays a FIFO topic's messages ("Amazon SNS message archiving and replay"); neither emulator builds it, so `ReplayPolicy` stays refused rather than accepted and ignored |
| `DataProtectionPolicy` | `PutDataProtectionPolicy` and `CreateTopic` store it and `GetDataProtectionPolicy` returns it; it is never applied, so nothing is audited, masked or denied | The same | `provider.py` put_data_protection_policy |
| Delivery status logging (`<protocol>SuccessFeedbackRoleArn`, `FailureFeedbackRoleArn`, `SuccessFeedbackSampleRate`) | Stored as topic attributes. With a role set and CloudWatch Logs enabled, each delivery to SQS, HTTP/S, Lambda, Firehose or an application endpoint, and every SMS, writes a log event, `SUCCESS` or `FAILURE`, to the log group `sns/<region>/<account>/<topic>`; the sample rate is not applied | Stored and returned; nothing is logged: SNS writes no delivery log to CloudWatch Logs | `publisher.py` store_delivery_log |
| HTTP and HTTPS: concurrency and order | Ten threads for every delivery of every protocol; no order between deliveries | Each endpoint URL has its own lane, apart from every queue's, so a slow endpoint holds up no queue: one delivery at a time per endpoint, in the order of the publishes, and at most 64 in flight across endpoints. A stuck endpoint's lane grows, and its deliveries leave it one per 10 s; a publish never waits for it. Each hung endpoint holds one of the 64 slots for up to 10 s, so 64 hung endpoints delay every HTTP delivery in the process, `SubscriptionConfirmation` included, until a timeout frees a slot; SQS deliveries are unaffected | Design decision |
| HTTP and HTTPS at shutdown | The executor is shut down without waiting | The shutdown's drain waits for the deliveries in the lanes; Close then cuts the ones in flight at once, without waiting, and counts them and the rest as cut, so a hung endpoint adds nothing to a stop beyond the drain | |
| HTTP and HTTPS: request headers | `Content-Type`, `Accept-Encoding`, `User-Agent` and the `x-amz-sns-*` headers, plus the `Accept: */*` and `Connection: keep-alive` that requests adds | The same without `Accept`: no `Accept: */*` is sent, which matches the AWS snapshot, where SNS sends none | `publisher.py` HttpTopicPublisher._publish; the `http-confirm-sub-headers` and `http-message-headers-raw` entries of the `aws.validated` snapshot `test_sns.snapshot.json` |

## Secrets Manager

| Behavior | LocalStack | gostack |
|---|---|---|
| Secret values on disk | Written in plaintext in the persisted state | The same: `PERSIST_SECRETSMANAGER=1` writes every version's `SecretString` and `SecretBinary` unencrypted, in both `PERSIST_FORMAT` values. Protect the data directory as you would the secrets. |
| A secret scheduled for deletion | Never removed when the recovery window ends | The same, so no timer runs. `DeletedDate` survives a restart. |
| `UpdateSecretVersionStage` moving `AWSCURRENT` off a version with no `MoveToVersionId` | The secret has no `AWSCURRENT`, so `GetSecretValue` finds nothing, and it forgets its current version: the next `PutSecretValue` takes `AWSPREVIOUS` off the old version, so `DescribeSecret` no longer shows it (`ListSecretVersionIds` with `IncludeDeprecated` still lists it), and an `UpdateSecret` whose token is the removed version's id answers its `VersionId` | `GetSecretValue` finds nothing, as on LocalStack. gostack remembers the version as the current one: the next `PutSecretValue` leaves it `AWSPREVIOUS`, and an `UpdateSecret` reusing its id as the token omits `VersionId`. |
| `UpdateSecretVersionStage` moving `AWSCURRENT` with no `RemoveFromVersionId` while no version holds it | Crashes on the empty list: `500` | `400 InvalidParameterException`: "The parameter RemoveFromVersionId can't be empty. Staging label AWSCURRENT is not attached to any version of this secret." The secret is still not stuck: a `PutSecretValue` makes a version current. |
| A stage listed twice in `PutSecretValue`'s `VersionStages`, or a `null` entry | Keeps a stage listed twice, so a version can hold `AWSCURRENT` twice and a later `UpdateSecretVersionStage` leaves two versions holding it. A `null` entry is left out of the answer and stays on the version as a stage nothing shows, so the version is not dropped by the next write. | Each stage once, in the order given, and no empty name, which is what a `null` entry reaches the handler as: a secret never has two `AWSCURRENT` versions, and a `null` entry is no stage. A version given only `null` entries has no stage and is dropped by the next write; an explicit `""` is dropped too, where LocalStack stores a stage named `""`. |
| `BatchGetSecretValue` over a secret with no version, or none holding `AWSCURRENT` | Fails the whole call: `404 ResourceNotFoundException`, "Secrets Manager can't find the specified secret value for VersionId: AWSCURRENT" | The same, the `404` included. Every other Secrets Manager error is a `400`. |
| `CreateSecret` with the `BYPASS_SECRET_ID_VALIDATION` tag | Skips the name check, and keeps the tag in `Tags` | The same, an empty name included. The secret, its tag and the empty name survive a restart. |
| `CreateSecret` named like an ARN of another service or place (`arn:aws:sqs:x:y:p`) | Stores the secret in the caller's account and region. A later call by that name goes to the account and region the ARN names, and for a region moto has no backend for (`x`) it crashes: `500` | The same, but such a call answers `400 ResourceNotFoundException`, a forced `DeleteSecret arn:aws:sqs:x:y:c5-r7` included: LocalStack answers `200` with an ARN holding `x` and `y`, gostack the `400`. |
| `RotateSecret` without `ClientRequestToken` on the wire | `400 InvalidRequestException` | `400 InvalidParameterException`, as the `aws.validated` snapshot of `test_no_client_request_token[RotateSecret]` records. The message is the same. |
| `RotateSecret` that passes its checks | Calls Lambda `GetFunction`, then invokes the function's four rotation steps | Answers `400 ResourceNotFoundException`, "Lambda does not exist or could not be accessed", and leaves the secret unchanged, whether or not the function exists: Secrets Manager does not call the function's rotation steps yet. Calling them makes the check a `GetFunction` call through the in-process client. |
| `RotateSecret` with `RotateImmediately=false` | Crashes on an unbound variable: 500 | Stores the configuration and returns the current version id |
| `RotateSecret` while a version holds `AWSPENDING` without `AWSCURRENT` | Stores the new configuration, then answers "Previous rotation request is still in progress." | Answers the same error and leaves the configuration as it was |
| A required member missing: `Name` from `CreateSecret`, `SecretId` from any built call that names a secret, `Tags` from `TagResource`, `TagKeys` from `UntagResource`, `ResourcePolicy` from `PutResourcePolicy`, `AddReplicaRegions` from `ReplicateSecretToRegions`, `RemoveReplicaRegions` from `RemoveRegionsFromReplication`, `VersionStage` from `UpdateSecretVersionStage`. `StopReplicationToReplica` answers `501` and is not checked. | A missing `SecretId` or `Name` crashes: `500 InternalError`, "expected string or bytes-like object, got 'NoneType'"; so does `TagResource` without `Tags`. `PutResourcePolicy` without `ResourcePolicy` answers `200` and stores no policy, and `ReplicateSecretToRegions` without `AddReplicaRegions` answers `200` with an empty `ReplicationStatus`. `UntagResource` without `TagKeys`, `RemoveRegionsFromReplication` without `RemoveReplicaRegions` and `UpdateSecretVersionStage` without `VersionStage` answer `200`; the last adds a stage named `None`, which nothing shows, to the version in `MoveToVersionId`, and answers `400`, "Version stage None not found in version …", for a `RemoveFromVersionId` that does not hold one. | `400 ValidationException`, "1 validation error detected: Value null at 'secretId' failed to satisfy constraint: Member must not be null", one failure per missing member in the model's order, checked before the secret is looked up; nothing changes. `RotateSecret` checks only that a `SecretId` is there before its `ClientRequestToken`, as LocalStack does, so `{"SecretId":"bad name"}` answers the missing token. An empty list is a member that is there. | The model marks these members required; Secrets Manager API reference, Common Errors, `ValidationException`. Found by the differential harness (`secretsmanager/secret/required`) |
| A replica secret | moto's `ReplicaSecret` reads through to the primary on `DescribeSecret`, `ListSecretVersionIds`, `GetResourcePolicy`, `ListSecrets` and `BatchGetSecretValue`, and `UpdateSecret`, `TagResource`, `UntagResource`, `PutResourcePolicy`, `DeleteResourcePolicy`, `RestoreSecret`, `CancelRotateSecret`, `ReplicateSecretToRegions`, `RemoveRegionsFromReplication` and `DeleteSecret` are refused with `400`. `GetSecretValue`, `PutSecretValue` and `RotateSecret` crash on it: `500`, "'ReplicaSecret' object has no attribute …" | `GetSecretValue` reads through to the primary too. `PutSecretValue` and `RotateSecret` are refused with `400 InvalidParameterException`, as the other writes are. `UpdateSecret` with a `Description` and no value on a replica is a `500` on LocalStack, and `400` on gostack; with a value both answer `400 InvalidRequestException`. No test pins replication (`grep -i -E 'replica\|Replicat'` over `tests/aws/services/secretsmanager` finds nothing); gostack follows moto's models. |
| A replica whose primary a forced overwrite replaced, or a reset of the primary's region emptied | Stays in its region, reading the primary it no longer belongs to | Not found, and its name is free for a new secret |
| A reset of one account and region that holds a replica | No such reset: LocalStack resets every region at once | The region's records are gone and their names free, and the primary keeps listing the region in `ReplicationStatus` as moto does, until `RemoveRegionsFromReplication`. A new `ReplicateSecretToRegions` lists the region twice, on gostack and on moto alike. After a reset of the replica's region, `RemoveRegionsFromReplication` for it answers `200` on gostack, where moto raises `KeyError` (`500`); gostack takes the `200`. The region's own state is what says a record exists, so a restart does not bring the record back. |
| `ReplicateSecretToRegions` with `ForceOverwriteReplicaSecret` where the region holds a replica of a secret of that name | A replica of another primary is overwritten: the entry is `InSync` and both primaries' `RemoveRegionsFromReplication` answer `200`. Only when the same primary replicates to the region twice with force is a second record stored under the replica's ARN, and a later `RemoveRegionsFromReplication` crashes (`500`). | Never overwrites a replica: the entry is `Failed`, as for any taken name. A primary secret of that name is replaced, as in moto. |
| The `Failed` entry's `StatusMessage` | "Replication failed: Secret name simple already exists in region …", the literal word `simple` | Names the secret |
| `CreateSecret` with the name of a replica in that region | Crashes reading the replica's deletion date: 500 | `400 ResourceExistsException`, as for any taken name |
| `AddReplicaRegions` entry without `Region` | Crashes on the missing key: 500 | `400 InvalidParameterException`, "Invalid replica region.", before anything is created |
| `UpdateSecretVersionStage` on a replica | Changes the primary's stages; moving `AWSCURRENT` crashes setting the replica's default version (500) | `400 InvalidParameterException`, "Operation not permitted on a replica secret. Call must be made in primary secret's region." |
| A replica looked up by its partial ARN | `DescribeSecret arn:aws:secretsmanager:eu-west-1:000000000000:secret:r2-n1` in eu-west-1 answers `400` | Answers `200`: the replica is found by its partial ARN, as it is by name. gostack takes the `200`. A forced `DeleteSecret` by a replica's partial ARN gets the replica refusal on gostack and `200` on LocalStack; gostack keeps the refusal. |
| `UpdateSecretVersionStage` with an invalid `MoveToVersionId` or `RemoveFromVersionId` | Changes stages, then refuses "Not a valid version" (47 of 500 seeds) | Refuses with no change. gostack takes the clean refusal. |
| `UpdateSecretVersionStage` onto a version that already holds the stage | Lists the stage twice | Lists it once. gostack takes the single entry. |
| A lookup by an ARN-shaped name that matches a stale record and a live replica | No such state: LocalStack cannot reset one region | With a stale record named `arn:aws:secretsmanager:n1` beside a live replica `n1`, `GetSecretValue arn:aws:secretsmanager:n1` answers the ARN-named secret before the primary-region reset and the plain one after it. Live and restarted state agree. This is gostack's own lookup order after a reset. |

## SSM Parameter Store

Parameter Store is moto behind LocalStack's provider, so most of these are moto's
answers. The LocalStack column is what LocalStack 8b9a79f answered to the same
request. An SSM operation gostack does not build answers
`501 InternalFailure` and is listed in `/_gostack/services`.

| Behavior | LocalStack | gostack | Why |
|---|---|---|---|
| `PutParameter` of a name that cleans to nothing: `/`, `//`, `""`, or an ARN that ends in `parameter/` | `200`, and a parameter named `""` is stored. `GetParameter /` and `GetParametersByPath /` then answer `500 InternalError`, "string index out of range". | `400 ValidationException` with the text a bad name gets: "Parameter name: can't be prefixed with "ssm" (case-insensitive). If formed as a path, it can consist of sub-paths divided by slash symbol; each sub-path can be formed as a mix of letters, numbers and the following 3 symbols .-_" | A crash and a stuck state are not copied. A parameter with no name cannot be restored, and the snapshot that held it was refused whole. |
| Older `Filters` form of `DescribeParameters` (`Name`, `Type`, `KeyId`) | A parameter is listed once for each filter it passes, so a row that fails another filter comes back, and one row can come back twice. Name `/q` with Type `SecureString` over `/q/sec` (SecureString) and `/q/list` (StringList) lists `[/q/sec, /q/sec, /q/list]`; Type `SecureString` and Type `StringList` together list `[/q/sec, /q/list]`. | A parameter must pass every filter and is listed once: `[/q/sec]` for the first request and `[]` for the second. A filter with any other key passes nothing, as in LocalStack. | LocalStack's answer comes from a loop that appends a parameter for each filter it passes. A parameter that fails a filter is not a match. An application sees the difference. |
| Entries of `DescribeParameters` | No `ARN` member | `ARN` is there | botocore `ParameterMetadata.ARN`. Seen only by a test that compares the key set. |
| `DeleteMaintenanceWindow` | `{}` | `{"WindowId":"mw-..."}` | botocore `DeleteMaintenanceWindowResult.WindowId` |
| `GetMaintenanceWindow` | Leaves out `CreatedDate`, `ModifiedDate` and `AllowUnassociatedTargets` | Returns them | botocore `GetMaintenanceWindowResult` |
| Maintenance window operations after `CreateMaintenanceWindow` | `RegisterTargetWithMaintenanceWindow`, `DescribeMaintenanceWindowTargets` and `DescribeMaintenanceWindowTasks` answer `200` | They answer `501 InternalFailure`, with every other operation on targets, tasks and executions. `CreateMaintenanceWindow`, `GetMaintenanceWindow`, `DescribeMaintenanceWindows`, `DeleteMaintenanceWindow` and the tag operations on a window are built. | Windows are here so `GetMaintenanceWindow` of an id that does not exist answers `DoesNotExistException`. A window with no targets or tasks is all gostack keeps of one. |
| The eleventh label on a version | `ParameterVersionLabelLimitExceeded`, "An error occurred (ParameterVersionLabelLimitExceeded) when calling the LabelParameterVersion operation: A parameter version can have maximum 10 labels.Move one or more labels to another version and try again." | The same code and status, and the text "A parameter version can have maximum 10 labels. Move one or more labels to another version and try again." | LocalStack's text is moto's own error wrapped in a second error text, with no space after `labels.`. Only a test that matches the text sees it. |
| `NextToken` that is not a number (`abc`) or is negative (`-1`) | `abc`: `500 InternalError`, "invalid literal for int() with base 10". `-1`: `200`, from a Python slice that counts from the end of the list. `GetParametersByPath` answers the last parameter on 3 parameters and an empty page on 12, and `GetParameterHistory` the last version; `DescribeParameters` slices `result[token:]`, so on 12 parameters `-1` answers the last one and `-5` the last five. | `400 InvalidNextToken`, "The specified token isn't valid." | A crash is not copied. AWS documents `InvalidNextToken` for a token that is not valid, and a negative offset is not one the service gave out (botocore `InvalidNextToken`). |
| The cost of a page when the store is written between pages | moto cuts every page from a list it builds for the call, so each page costs the store. | A page that ends full leaves a cursor, and the next page starts there. A `PutParameter` that is refused, and one that makes a parameter, keep the cursors: with 100,000 parameters and one of them before every page, a whole walk takes 0.23 s and 0.24 s for `GetParametersByPath`, against 0.20 s with no write. Every other write drops them: a page after an overwrite, a delete, a tag, a label or a window walks from the start, and a whole walk of 100,000 parameters with an overwrite before every page takes about 8 s for `GetParametersByPath` and 8 s for `DescribeParameters` (13.8 s and 6.0 s on a busier machine). The pages are the same ones; only the time differs. | A cursor counts the matches before its place. A new parameter takes the last place and moves none of them, and a refused put changes nothing; an overwrite can change what a filter matches, and a delete moves every place after it. |
| A `Tier` filter in `DescribeParameters` | Matches nothing, whatever the tier (moto compares `None`) | Matches the parameters whose tier is one of the values; `Standard`, `Advanced` and `Intelligent-Tiering` are the values, and `Equals` and `BeginsWith` the options | The documented filter. moto's answer is a defect. |
| `GetParameters` order | The found parameters come back in the order of a Python set. The order is fixed within one process, from its string hash, and is not the order of the request: three requests that named `/o/a`, `/o/b`, `/o/c` and `/o/d` in three different orders all got `[/o/d, /o/a, /o/b, /o/c]`. A new process can give another order. | The found parameters come back in the order of the request, once each | The echo of the spelling a request used, which `test_put_parameters` expects, needs an order a request can rely on. |
| `PolicyText` and `PolicyType` in `DescribeParameters` and `GetParameterHistory` | A JSON object: moto passes the parsed policy through | The policy as a JSON string | botocore's shape is a string and the generated types hold one. A client reading the member as an object sees the difference. |
| A tag with no `Key`, no `Value` or an empty `Key`, on `PutParameter`, `AddTagsToResource` and `CreateMaintenanceWindow`; an empty key in the `TagKeys` of `RemoveTagsFromResource` | No `Key`: `500 InternalError`, "exception while calling ssm.PutParameter: 'Key'". No `Value`: the same, with `'Value'`. An empty `Key`: `200`, and the tag is stored and listed as `{"Key":"","Value":"v"}`. | `400 ValidationException`, "1 validation error detected: Value null at 'tags.1.member.key' failed to satisfy constraint: Member must not be null" for a missing `Key`, the same for `value` when `Value` is missing, and "Value '' at 'tags.1.member.key' failed to satisfy constraint: Member must have length greater than or equal to 1" for an empty one, one failure for each, and nothing is changed. For an empty key in `TagKeys`: "Value '' at 'tagKeys.2.member' failed to satisfy constraint: Member must have length greater than or equal to 1", the number being its place in the list. | botocore `Tag` requires `Key` and `Value`, `TagKey` is at least 1 character, and `KeyList` is a list of `TagKey`, so AWS cannot hold a tag with no key. The member names and the list element rendering are gostack's own spelling of the constraint text (the STS row above uses the same); no AWS answer to these is recorded. |
| Public parameters under `/aws/service/` | `GetParameter` answers the AMI, region and service lists moto bundles | `ParameterNotFound` | No test reads one, and the lists are data gostack does not ship. |
| The `Parameter` of a secret reference | `Name`, `Type` (`SecureString`), `Value`, `SourceResult` and `LastModifiedDate` only | Also `Version` (0) and `ARN`, the secret's own (`arn:aws:secretsmanager:<region>:<account>:secret:<name>-<suffix>`). No `DataType`. | The AWS user guide's example of `get-parameter` on a reference shows `Version` 0 and the secret's ARN, and no `DataType`; no AWS source shows one on a reference, so none is returned. `SourceResult` and `LastModifiedDate` are LocalStack's: the answer as JSON with the first letter of each key lowered except `ARN`, and whole seconds. |
| A secret reference to a secret marked for deletion | `GetSecretValue` answers `InvalidRequestException`, which LocalStack's lookup does not catch, so the call does not become a `ParameterNotFound` (not run: read from `ssm/provider.py` at 8b9a79f) | `400 ParameterNotFound`, "An error occurred (ParameterNotFound) when referencing Secrets Manager: Secret <name> not found.", as for a secret that does not exist. `GetParameters` lists the requested name in `InvalidParameters`. | moto's error for a missing or deleted secret is the one returned. |
| A secret reference with a selector, `/aws/reference/secretsmanager/<id>:<selector>` | `500 InternalError`: the text after the prefix goes to `GetSecretValue` as the `SecretId`, so `s1:AWSCURRENT` is a name with a colon, which Secrets Manager refuses with a `ValidationException` the lookup does not catch (not run: read from `ssm/provider.py` at 8b9a79f) | The selector picks the version: `:AWSCURRENT`, `:AWSPREVIOUS`, a custom staging label, or a VersionId. A selector of 32 to 64 characters is sent as `VersionId` and, when Secrets Manager holds no version with that id (`ResourceNotFoundException`), as `VersionStage` with the same text, so a label of that length reads its version and a VersionId with underscores or periods (`ClientRequestToken` takes them) is read as an id. Any other length is sent as `VersionStage` only. When a label equals the id of another version, the id wins: the answer is that id's version. Only letters, numbers, `.`, `-` and `_` are read; a selector with any other symbol (`rc+1`, `a b`, `x/y`, `a@b`, `a=b`, `a,b`) is `ParameterNotFound` from `GetParameter` and listed in `InvalidParameters` by `GetParameters`, and Secrets Manager is not called. An ARN takes its selector after the seventh field; an id that starts with `arn:` and is not a whole ARN is a secret name, so `/aws/reference/secretsmanager/arn:AWSCURRENT` reads the current version of a secret named `arn`. A selector no version has is `ParameterNotFound` too. The `Parameter` answers `Name` without the selector and `Selector` as its suffix with the colon (`":AWSCURRENT"`); a reference with no selector has no `Selector`. | "Parameter Store honors Secrets Manager version stages" and its examples (AWS user guide): "If you reference a version stage, it uses letters, numbers, a period (.), a hyphen (-), or an underscore (_). All other symbols specified in the version stage cause the reference to fail." The examples show `Name` without the selector and `Selector` `":AWSCURRENT"`. The id-then-label order is gostack's reading of a selector the guide leaves ambiguous. A LocalStack 500 is not copied. |
| A secret reference that Secrets Manager refuses or will not read: an id with characters a name cannot have (`a b`, `a,b`, `a!b`), a secret of another account without key access, any other `GetSecretValue` client error | `500 InternalError` for a refused id, the `ValidationException` going uncaught (not run: read from `ssm/provider.py` at 8b9a79f) | `400 ParameterNotFound`, as for a secret that does not exist; `GetParameters` lists the name in `InvalidParameters`. Only a failure of the call itself is `500`. | A reference names a secret the caller can read or nothing. A LocalStack 500 is not copied. |
| `SecretBinary` in the `SourceResult` of a binary secret | Python's repr of the bytes, `"secretBinary": "b'\\x00\\x01'"` (not run: `json.dumps(..., default=str)` of a `bytes`, `ssm/provider.py` at 8b9a79f) | The base64 of the bytes, as Secrets Manager answers it: `"secretBinary": "AAE="` | The repr is a side effect of `default=str`; a client cannot decode it as the bytes. `Value` is absent in both. |
| The text of `SourceResult` | The keys in the order of the answer with `ARN` last, `", "` and `": "` as separators, and `createdDate` a float (`1700000000.0`) | The keys sorted, no spaces, and `createdDate` an integer (`1700000000`) | The two parse to equal JSON. A client that compares the string, not the parsed value, sees the difference. |
| `LastModifiedDate` of an ordinary parameter in a `GetParameters` that has a secret reference | Whole seconds, as the call reads each parameter through the SSM client and converts the date with `time.mktime` | The parameter's own `LastModifiedDate`, with its fraction | The same parameter is read with its fraction by `GetParameter` and by `GetParameters` without a reference; truncating it only here is an artifact of the lookup. |
| `GetParameters` with a secret reference among the names | The parameters of the call are read without the caller's `WithDecryption`, so a `SecureString` comes back as `kms:alias/aws/ssm:<value>`, and the call takes more than 10 names. A name whose fourth segment is `secretsmanager` (`/a/b/secretsmanager/c`) is read as a secret. | `WithDecryption` applies to the parameters too, more than 10 names is `400 ValidationException` as without a reference, and only `/aws/reference/secretsmanager/` makes a reference. A found secret is returned whatever `WithDecryption` says, as LocalStack does. | The documented `GetParameters` limit and `WithDecryption`; a parameter named `/a/b/secretsmanager/c` is a legal one. |
| `GetParameter` of a secret reference when no Secrets Manager is served (`SERVICES` leaves it out) | Not run: the lookup's client call gets the gateway's not-enabled answer, and the provider catches only `ResourceNotFoundException` (`ssm/provider.py` at 8b9a79f) | `400 ParameterNotFound`, as for a secret nothing holds | A service that is off holds no secrets. |
| A required member missing: `Value` from `PutParameter`, `Names` from `GetParameters` and `DeleteParameters`, `Labels` from `LabelParameterVersion` and `UnlabelParameterVersion`, `ParameterVersion` from `UnlabelParameterVersion`, `ResourceType`, `ResourceId`, `Tags` or `TagKeys` from the tag operations, `WindowId` from `GetMaintenanceWindow` and `DeleteMaintenanceWindow` | `500 InternalError` ("'NoneType' object is not iterable", or has no attribute `startswith`) for most; the window operations answer `DoesNotExistException`, "Maintenance window None does not exist". `PutParameter` without `Value` answers `400 ValidationException`, "1 validation error detected: Value '' at 'value' failed to satisfy constraint: Member must have length greater than or equal to 1.", `UnlabelParameterVersion` without `ParameterVersion` answers `400 ValidationException`, "Value 'null' at 'parameterVersion'", after the name is looked up, and a missing `ResourceType` answers `400 InvalidResourceType`. | `400 ValidationException`, "1 validation error detected: Value null at 'names' failed to satisfy constraint: Member must not be null", one failure per missing member in the model's order, before anything is looked up; nothing changes. It answered `200` with empty lists, `200` for the tag and label operations, and the not-found errors with an empty name. An empty list is not a missing member. | The model marks these members required; SSM API reference, Common Errors, `ValidationException`. Found by the differential harness (`ssm/param/required`) |
| `GetParameterHistory` of a name no parameter has | `200` with `{"Parameters": []}` | `400 ParameterNotFound`, "Parameter <name> not found." | The model lists `ParameterNotFound` for `GetParameterHistory`; the API reference: "The parameter couldn't be found. Verify the name and try again." |

## IAM

gostack serves roles, inline and attached role policies, customer managed
policies with their versions and tags, and users with their access keys
(`docs/features.md` lists the operations). Nothing is enforced, as in
LocalStack Community. LocalStack's IAM is moto's (`services/iam/provider.py` at
8b9a79f, over moto's `iam/models.py`), so where these rows name LocalStack they
mean that pair.

| Behavior | LocalStack | gostack | Source |
|---|---|---|---|
| Names, paths and bounded members out of the model's range | moto checks none of them: an empty `RoleName` or `UserName` is stored | `400 ValidationError` with AWS's "N validation error(s) detected" text, one violation per failed constraint, the pattern before the length. `RoleName` and `UserName` 1-64 characters and `PolicyName` 1-128, matching `[\w+=,.@-]+`; a `UserName` that names an existing user (`DeleteUser`, `CreateAccessKey`, `ListAccessKeys`, `DeleteAccessKey`) 1-128; `Path` 1-512 matching `(/)|(/[!-~]+/)`; a policy's `Path` `((/[A-Za-z0-9\.,\+@=_-]+)*)/`; `PathPrefix` starting with `/` (`ListRoles`), and in the policy path form, so also ending in `/` (`ListPolicies`, `ListAttachedRolePolicies`); `AccessKeyId` 16-128 matching `[\w]+`; `Description` at most 1000, and a role's also matching the class of `roleDescriptionType`, which refuses characters such as an em dash; `MaxItems` 1-1000; `MaxSessionDuration` 3600-43200. The message names the member and hides the value: "Value at 'roleName' failed to satisfy constraint: ...". A missing required member keeps the dispatcher's "The request must contain the parameter X." Held as LocalStack holds them rather than to the model: `PolicyArn` and `CreateRole`'s `PermissionsBoundary` to a policy ARN, `CreateUser`'s `PermissionsBoundary` not at all (stored as sent), and tags to moto's checks (50 tags, keys of at most 128 characters in its class, values of at most 256). A `Marker` is gostack's own page token and is refused when it is not one. Not checked: `VersionId`, the length of a policy document, and the `Scope` and `PolicyUsageFilter` enums. | botocore `iam` shapes `roleNameType`, `userNameType`, `existingUserNameType`, `policyNameType`, `pathType`, `policyPathType`, `pathPrefixType`, `accessKeyIdType`, `roleDescriptionType`, `policyDescriptionType`, `maxItemsType`, `roleMaxSessionDurationType`. The hidden value is the form LocalStack's own IAM provider writes for `serviceSpecificCredentialId` and `status` (`services/iam/provider.py`); AWS's answer for these members is unverified. |
| Policy documents of `CreatePolicy`, `CreatePolicyVersion` and `PutRolePolicy` | moto's `IAMPolicyDocumentValidator` | The same validator, ported, with the same `400 MalformedPolicyDocument` messages; `internal/service/iam/testdata/policy-documents.json` holds the 238 documents of moto's own tests with the message each gets. `CreateRole` checks only that its trust policy is json, as LocalStack's `create_role` does. Where the port can differ: Python's `json` takes `NaN` and `Infinity`, which gostack refuses as not json; Python's `int()` takes digits from other scripts in a version or date field, which gostack refuses; and Python's `lower()` and Go's case folding could differ on an `Effect` in an unusual script. | moto `iam/policy_validation.py` |
| AWS managed policies (`arn:aws:iam::aws:policy/...`) | Loads moto's set of AWS managed policies: `GetPolicy` answers one, `ListPolicies` `Scope=AWS` lists them | gostack holds none. `GetPolicy` of such an ARN answers `404 NoSuchEntity`, "Policy `<arn>` not found". `ListPolicies` with `Scope=AWS` answers an empty list, and `Scope=All` lists only the account's own. `AttachRolePolicy` and `DetachRolePolicy` take any ARN under `:iam::aws:policy/` without checking it names a real policy, and `ListAttachedRolePolicies` answers it with the name and path read from the ARN. | moto `iam/aws_managed_policies.py`. Loading that set is not built. |
| Listings and `MaxItems` | `ListRoles`, `ListRolePolicies`, `ListPolicyVersions`, `ListAccessKeys` and `ListUsers` answer every entry with `IsTruncated` false, whatever `MaxItems` says; `ListPolicies`, `ListAttachedRolePolicies`, `ListRoleTags` and `ListPolicyTags` page by `MaxItems`, 100 by default | Every listing gostack serves pages by `MaxItems`, 100 by default, with a `Marker` to the next page, so an account with more than 100 roles needs a second `ListRoles` call. SDK paginators follow the marker. | botocore `maxItemsType`, and each listing's `IsTruncated` and `Marker` members |
| One IAM per account | One backend per account and partition: a role created in `aws` is not seen from `aws-cn` | One state per account for every partition, kept under the region `global`. A role created through `us-east-1` is found through `cn-north-1`; each ARN takes its partition from the region of the call that made it. | moto `iam_backends` (`PARTITION_NAMES`) |
| What persists | localstack-persist pickles moto's backends, and moto keeps an assumed role's access key in IAM's `access_keys`, so both kinds of key are saved (read from the code, not run) | IAM's roles, policies, users and access keys persist under `PERSIST_IAM`, secrets included. STS persists nothing: after a restart a session's key no longer answers `GetCallerIdentity` as its role, and a URL it presigned is checked with `test`. | `architecture.md`, "IAM" |
| A deleted key, or a key whose session expired | S3 caches each key's secret the first time a presigned URL looks it up (`get_secret_access_key_from_access_key_id` is `@cache`d, by key and region), so after `DeleteAccessKey`, or after the session's `Expiration`, a URL signed with the secret still verifies. moto also never removes an expired session's key from IAM's `access_keys`. A key first checked before it existed stays on `test` until restart. | S3 looks the secret up on every check, so it goes with the key or the session: the URL is then checked with `test` and a URL signed with the real secret answers `403 SignatureDoesNotMatch`, and `GetCallerIdentity` answers as the account's root. | `DeleteAccessKey` API reference; `Credentials.Expiration` in the `AssumeRole` API reference |
| The `RoleId` in an assumed role's `AssumedRoleId` | moto reads the role from IAM each time `GetCallerIdentity` asks (`AssumedRole.user_id`), so a role created after `AssumeRole` changes the answer, and a missing role gets a new random ID on every call | Read from IAM once, at `AssumeRole`, and kept with the session: `GetCallerIdentity` answers the ID `AssumeRole` answered. | moto `sts/models.py` |
| `CreateAccessKey` and `ListAccessKeys` with no `UserName` | The signing user's keys, found by the access key of the call | The same; a call signed with a key no user owns answers `404 NoSuchEntity`, "The Access Key with id `<key>` cannot be found". | moto `iam/responses.py`, `get_access_key_last_used` |

## SES

SES v1 is moto behind LocalStack's provider; SES v2 is not served. An SES
operation gostack does not build answers `501 InternalFailure`.

| Behavior | LocalStack | gostack | Why |
|---|---|---|---|
| The mailbox at `/_aws/ses` across a restart | Kept in memory only (`EMAILS` is not in the persisted state) | The same: `PERSIST_SES=1` keeps identities, templates, configuration sets, receipt rule sets and the send counters, and no message | LocalStack's persistence leaves the mailbox out |
| An address nested more than 1,000 deep (groups, comments, quoted strings or domain literals) | Python's address parser recurses per level and raises `RecursionError`: `500` | Past 1,000 levels the parse finds no address. `SendRawEmail` from a verified sender answers `200` with that header's recipients dropped; `SendEmail` refuses the address as it refuses any it cannot parse (`400`, "Missing domain") | A crash is not copied; Go would grow the stack until the process ends |
| `DELETE /_aws/ses?id=` with an id no message has | `del EMAILS[id]` raises: `500` | `204`, nothing removed | A crash is not copied |
| SNS `email` and `email-json` subscriptions | Delivered through SES `SendEmail` as the default account in `us-east-1`, whatever the topic's account and region, after verifying the endpoint and the sender (`SNS_SES_SENDER_ADDRESS`, `admin@localstack.com` by default); delivered while the subscription is still pending; an `email-json` subscription with `RawMessageDelivery` gets the message alone, not the json envelope | The same, so the message shows up in the mailbox and the two addresses are verified identities of the default account in `us-east-1` | `publisher.py` EmailTopicPublisher and `create_sns_message_body` |
| Event destinations of a configuration set | moto keeps one destination per set; LocalStack publishes `Send` and `Delivery` events to its SNS topic | Every destination of the set is kept and published to, in the order made, and a second one with the name of the first is refused with `EventDestinationAlreadyExists`. Each destination gets `Send`, then `Delivery`, once each, for the types it matches, whatever their order or repeats in `MatchingEventTypes`, as LocalStack's `notify_event_destinations` does | SES developer guide, "Managing event destinations": "A configuration set can have multiple event destinations with multiple event types defined"; its Service quotas page allows 10 event destinations per configuration set |
| `TestRenderTemplate` past a size or nesting bound | No bound: moto's `template.py` renders whatever the data repeats, and each nested block it renders is a recursive `parse()` call, so deep enough nesting reaches Python's recursion limit (read from the code, not run) | `400 InvalidRenderingParameter` when the subject, text and HTML render to more than 10,485,760 bytes together, when `#each` and `#if` blocks nest more than 100 deep, in a branch that is skipped too, or when one part's render reads more than 104,857,600 bytes of template text, skipped branches and repeated `#each` bodies counted | 10 MB is the largest message SES v1 sends (Service quotas, "Maximum message size"). SES documents no nesting or reading limit, so 100 levels and 100 MiB are gostack's, bounds no real template reaches. `SendTemplatedEmail` keeps the template and data unrendered, as moto does, so neither bound applies to it |
| Identity notification topics (`SetIdentityNotificationTopic`) | Stored and returned; nothing is published to them | The same | No test or LocalStack code publishes bounce, complaint or delivery feedback |

## CloudWatch Logs

gostack builds log groups, log streams, their events, retention and tags: the
calls Lambda and Step Functions make and their tests read back. Every other
Logs operation answers `501 InternalFailure`; `docs/features.md` lists both
sets.

| Behavior | LocalStack | gostack | Why |
|---|---|---|---|
| `filterPattern` of `FilterLogEvents` | Every event matches, whatever the pattern: Community's `get_pattern_matcher` returns true (`logs/provider.py` at 8b9a79f) | The pattern is applied. Terms, bare or quoted, must all be in the message (case-sensitive substrings); a quoted term is text, so `"-1"` is the text -1, and a quoted blank such as `" "` asks nothing. `-term` must not be in it. `?term`: one of them must be, and `?` terms are ignored when the pattern has a term without `?`. `%regex%`, as the whole pattern or as a term, must match. A JSON pattern `{ ... }` takes selectors `$.a.b`, `$.a[0]`, `$.a[*]`, `$.*` and `$.['a.b']`; `=`, `!=`, `<`, `<=`, `>`, `>=` with a quoted or bare string, a string with `*` wildcards, a `%regex%` or a number (integer or decimal, sign and exponent allowed; `Inf`, `NaN` and `0x10` are strings); `IS NULL`, `IS TRUE`, `IS FALSE` and `NOT EXISTS`; `&&`, `\|\|` and parentheses. A selector that points to an object or an array never matches, whatever the operator. A space-delimited `[...]` pattern, and a pattern that does not parse, match every event, as in LocalStack. A regular expression is Go's RE2 syntax, which takes more than the AWS subset (parentheses, for one); a pattern whose regular expressions together compile to more than 500 instructions, such as one `{1000}` repeat of a group or several `{200}` ones, counts as a pattern that does not parse. A `FilterLogEvents` request whose client goes away stops scanning within 64 KiB of messages or 256 events, but one event's match is never interrupted. A `filterPattern` over 1,024 characters, botocore's bound, answers `400 InvalidParameterException`; LocalStack's answer to one was not checked. | The AWS filter-pattern syntax (CloudWatch Logs user guide, "Filter pattern syntax"). An application that filters for errors gets its errors, not every line. No Lambda or Step Functions test sends a pattern. |
| A `PutLogEvents` batch whose events, among those neither more than 14 days old nor more than 2 hours ahead, span more than 24 hours | Stored | `400 InvalidParameterException`, "The batch of log events in a single PutLogEvents request cannot span more than 24 hours.", and nothing is stored | The `PutLogEvents` API reference: "For valid events (within 14 days in the past to 2 hours in future), the time span in a single batch cannot exceed 24 hours." |
| `PutLogEvents` to a group with a retention policy | Stored; retention is never applied | An event older than the retention period is not stored and is reported in `expiredLogEventEndIndex`. An event already stored stays past its retention. | The `PutLogEvents` API reference: "Events older than 14 days or preceding the log group's retention period are rejected while processing remaining valid events." |
| `tooOldLogEventEndIndex` and `expiredLogEventEndIndex` | The index of the last such event (moto) | One past the index of the last such event | The API reference: `tooOldLogEventEndIndex` is "exclusive". `expiredLogEventEndIndex` follows it. |
| `tooNewLogEventStartIndex` when several events are too new | The index of the last too-new event (moto writes each in turn) | The index of the first | The API reference: "The index of the first log event that is too new. This field is inclusive." |
| `TagResource`, `UntagResource` and `ListTagsForResource` on the ARN of a group that does not exist | `200`, and nothing is stored: `_check_resource_arn_tagging` reads the service part of the ARN, never `log-group:`, so it never checks the group (`logs/provider.py` at 8b9a79f) | `400 ResourceNotFoundException` | The API reference lists `ResourceNotFoundException` for these operations. |
| `DescribeLogGroups` with more than 50 groups, or with `limit` or `nextToken` | Every group in one page; `limit` and `nextToken` are not read | 50 groups a page by default, `limit` from 1 to 50 (`400 InvalidParameterException` outside it) and a `nextToken` while more remain | The API reference: "If you don't specify a value, the default is up to 50 items", with `limit` bounded to 1..50 in botocore. |
| An empty group or stream name, name prefix, `logGroupIdentifier`, `resourceArn`, tag key, or element of `logStreamNames` or `logGroupIdentifiers` | Read as given (moto checks none of them): `CreateLogGroup` creates a group named `""`, a lookup answers `ResourceNotFoundException`, an empty prefix matches every name, and an empty tag key is stored | `400 InvalidParameterException`, "1 validation error detected: Value '' at '<member>' failed to satisfy constraint: Member must have length greater than or equal to 1", before any lookup. For a tag key or list element the message names the map or list; AWS's wording for those was not checked. | botocore gives each of these members a min length of 1. A group or stream with no name would also fail to restore from a snapshot. |
| `FilterLogEvents` `searchedLogStreams` | One entry for each stream searched, with `searchedCompletely` true (moto) | An empty list | The API reference: "As of May 15, 2020, this parameter is no longer supported. This parameter returns an empty list." |

## Lambda

gostack serves Lambda's control plane: functions, their code and
configuration, versions, aliases and tags, event source mappings, event
invoke configs, reserved and provisioned concurrency, resource policies,
function URLs, layers and their permissions, code signing configs, recursion and runtime
management configs, account settings, and `Invoke` (`docs/features.md` lists
the operations). A function URL answers at
`http://<url-id>.lambda-url.<region>.<LOCALSTACK_HOST>/`, as in LocalStack
(a row below has what a restart under another host does);
an `AWS_IAM` URL checks no signature. A URL's `Cors` is stored and answered
by the config operations; its call gets the gateway's CORS headers, as every
call does, and LocalStack's `urlrouter.py` applies the URL's own `Cors` no
more than gostack does. The operations it does not build
answer `501 InternalFailure`. `Invoke` runs a zip function as LocalStack
does: in a container of `public.ecr.aws/lambda/<runtime>` with LocalStack's
lambda-runtime-init, through the Docker socket mounted at
`/var/run/docker.sock`, with its output in `/aws/lambda/<name>`. An `Event`
invocation is retried, aged out and sent to its destinations (SQS, SNS or
another function) and its dead-letter queue or topic as LocalStack's event
manager does, and a mapping polls an SQS queue or a DynamoDB stream as
LocalStack's `EsmWorker` does, with its filter criteria matched by LocalStack's
event pattern rules.

| Behavior | LocalStack | gostack | Why |
|---|---|---|---|
| A function's `State` and `LastUpdateStatus` | `Pending` until the version is prepared, then `Active`: the zip is unpacked and the runtime's image pulled (`version_manager.py` `start`, `docker_runtime_executor.py` `prepare_version`); `Failed` when that fails, as it does with no Docker socket. An update is `InProgress` until the same preparation ends | `Pending`, then `Active` 100 ms later; an update is `InProgress`, then `Successful` 100 ms later. Nothing fails without Docker: the image is pulled at the first `Invoke`, which without a Docker socket answers `409 ResourceConflictException`, "The function is currently in the following state: Failed" | The states are the ones AWS reports, and a client that only manages functions needs no Docker |
| A function with `PackageType` `Image` | Stores it; `Invoke` fails, since Community runs no image function: "Container images are a Pro feature." (`docker_runtime_executor.py` `get_image`) | Stores the `ImageUri` and answers it in `Code`; no image is pulled. `Invoke` answers `500 ServiceException` with LocalStack's message, "... Caused by NotImplementedError: Container images are a Pro feature." | The same as LocalStack Community |
| `Code.Location` of `GetFunction` | A presigned URL to the package in LocalStack's internal S3 bucket | `http://<LOCALSTACK_HOST>/_gostack/services/lambda/code/<id>`, which serves the zip without a signature; `/_aws/lambda/code/<id>` serves it too unless `GOSTACK_COMPAT_PATHS=0` | gostack keeps packages as persistence assets, outside S3: an S3 bucket of its own would show in `ListBuckets` |
| A zip package in the request (`Code.ZipFile` of `CreateFunction`, `ZipFile` of `UpdateFunctionCode`) | `CreateFunction` takes a zip up to 52,428,800 bytes and a body up to 70,167,211 bytes; a larger zip answers `413 RequestEntityTooLargeException` "Zipped size must be smaller than 52428800 bytes". `UpdateFunctionCode` checks neither | The same, but either body is first held to `GOSTACK_MAX_REQUEST_BODY`, 16 MiB by default: base64 makes a zip over about 12 MiB a body over it, answered `413 RequestEntityTooLarge` naming the variable. `GOSTACK_MAX_REQUEST_BODY=0` lifts it, and a package uploaded to S3 and named by `S3Bucket` and `S3Key` has no such limit | The cap keeps a body from filling memory; it is one value for every service |
| File permissions of a zip package's files in the function's container | Every file is made `0755` when the package is unpacked | Each file keeps the mode its zip entry records, with read added for every user (`0444`). A file zipped without the execute bit stays non-executable, so a `bootstrap` or a script zipped that way fails to start, as on AWS. A zip made on Windows records no Unix mode, so its files are `0666` | AWS's Lambda developer guide, "Troubleshoot deployment issues in Lambda", lists `EACCES` and `Permission denied` on `/var/task` files as errors of the package's own modes, asks for `644` on files and `755` on directories and executables, and says Lambda sets only a directory's mode to `755` itself. AWS documentation that states a behavior wins over LocalStack (`docs/architecture.md`, "Behavior the suite does not pin"). gostack adds read for every user to each file, where AWS answers `Permission denied` on an unreadable one |
| A notification configuration of an S3 bucket that targets a function | Checks the function exists with `GetFunction`, then that S3 may call it with a `DryRun` `Invoke`; any error answer from `GetFunction` is "The destination Lambda does not exist" | Checks the function exists; a function that exists passes. A `5xx` from `GetFunction` answers `500 InternalError`, since the check could not be made | gostack stores resource policies and enforces none, so a `DryRun` `Invoke` could refuse nothing; LocalStack's answers `204` once the function resolves (`provider.py` `invoke`) |
| A function's layers in its container | Stored and answered in `Layers`; Community copies no layer into the container, so `/opt` holds none of their files (`docker_runtime_executor.py` only sets `/opt` to `0755`) | Each layer's zip is unpacked into `/opt` before the function's code goes to `/var/task`, in the order `Layers` names them, so a file in a later layer replaces the same path of an earlier one. `TestLayersMountAtOpt` pins the order | AWS's Lambda developer guide, "Managing Lambda dependencies with layers": layer content is extracted to `/opt` in the function's execution environment, in the order the layers are listed. AWS documentation that states a behavior wins over LocalStack |
| A layer of another account that does not exist, named in `Layers` | `NotImplementedError`, "Fetching shared layers from AWS is a pro feature." | `403 AccessDeniedException`, the message LocalStack writes when the layer exists and no policy grants it | Community cannot fetch a shared layer; the refusal is the one a client already handles |
| `PutRuntimeManagementConfig`, `GetRuntimeManagementConfig` | Not served in Community | Stored per function and qualifier and answered; `Auto` when none was put. The runtime image is the one the runtime names, whatever the config says | A client that sets the config gets it back; no runtime version exists to pin |
| Code signing configs | Stored and answered; nothing is checked against a package | The same: stored, answered, persisted, and no package signature is checked | LocalStack Community verifies no signature, and gostack follows it |
| Resource policies (`AddPermission`, `RemovePermission`, `GetPolicy`) | Stored per function and qualifier and answered by `GetPolicy`; no call is checked against them | The same: stored, answered, persisted, and never enforced | LocalStack Community enforces no IAM, and gostack follows it |
| Reserved concurrency (`PutFunctionConcurrency`) | Caps the function's concurrent executions at the reservation less what its versions provision: a synchronous invocation over it answers `429 TooManyRequestsException`, "Rate Exceeded.", `Reason` `ReservedFunctionConcurrentInvocationLimitExceeded` (`counting_service.py`); a throttled `Event` invocation is queued again 1 s later, each time it is throttled; an `Event` invocation of a function reserved `0` goes straight to its on-failure destination with the condition `ZeroReservedConcurrency` | The same, counted for synchronous, `Event`, function URL and event source mapping invocations alike, and held to the account's 1,000 executions with 100 left unreserved. A throttled `Event` try waits 1 s every time, never doubling (`TestThrottledEventRetriesEachSecond`). An `Event` invocation of a function reserved `0` goes to no dead-letter queue, as in LocalStack. How the region's count follows a reservation put or removed, or a function deleted, while invocations run is the next row | LocalStack's behavior. The 1 s wait is what LocalStack's AWS-validated `test_async_invoke_queue_upon_function_update` needs |
| The region's unreserved concurrency while invocations run, after their function is deleted, takes a reservation, or loses one | Counts at each lease by walking the account's functions as they are then (`counting_service.py` 204-215): each reservation, and the on-demand invocations running of each function with none. An invocation of a function deleted meanwhile is no longer counted; one of a function that has since taken a reservation counts only as part of that reservation; one started under a reservation since removed counts as unreserved | Counts each on-demand invocation where its lease put it until it ends (`leases.go`): one of a function with no reservation keeps counting against the region after its function is deleted, and after its function takes a reservation, beside that reservation; one started under a reservation that is then removed is not counted against the region. Example: F has no reservation and 100 invocations running, and `PutFunctionConcurrency` gives F 900; an invoke of G, which has none, finds 1000 − 900 − 100 = 0 free and answers 429, where LocalStack counts F's 900 alone and runs G. Each difference lasts only until the invocations running at the change end | A lease reads two numbers kept as each call changes them, where LocalStack's walk reads every function of the account at each invocation; moving a running invocation between counts at each change would need every lease to remember its function's reservation |
| `PutProvisionedConcurrencyConfig` while the version's config is `IN_PROGRESS` | `ServiceException`, "Updating provisioned concurrency configuration while IN_PROGRESS is not supported yet.", after the new config is stored | The new config replaces the one in progress and starts its own environments; the earlier start's outcome is dropped | LocalStack's test docstring records that AWS allows the update and overwrites the earlier config; AWS's behavior wins |
| `PutProvisionedConcurrencyConfig` on an alias whose version was deleted | `500`: `put_provisioned_concurrency_config` reads `resolved_version.id` of a version it did not find | `404 ResourceNotFoundException`, "Function not found: `<function ARN>:<version>`", the answer a put on the version itself gives, and nothing is stored | LocalStack's answer is a crash, not a behavior to copy; gostack answers the version lookup's own error |
| Two function URLs given the same id with the `_custom_id_` tag | Both are created; a call reaches the URL its router walks to last: accounts in the order the store first saw them, each one's functions in the order they were created, and their URLs (`urlrouter.py`, which keeps the last match) | The same, with accounts in the order of their ids; deleting the URL a call reached hands the id to the next | A store's first-use order is not kept across a restart, so gostack orders by a key every run agrees on |
| `FunctionUrl` of a URL config after a restart under another `LOCALSTACK_HOST` or gateway port, with `PERSIST_LAMBDA=1` | The URL built at `CreateFunctionUrlConfig` (`provider.py` stores it in the `FunctionUrlConfig`), which localstack-persist restores with the old host | Built at each answer from the URL's id, its region and the host and port the settings name then; the snapshot keeps no URL. `TestFunctionURLFollowsTheHost` pins it | A URL under the old host no longer reaches the restarted gateway |
| A provisioned concurrency config after a restart | Not covered: localstack-persist keeps the config, and the version manager that held its status is not restored | The config comes back `READY` with every requested execution allocated; its environments start, as provisioned ones, at the first invocations that need them | The environments were containers of the previous process; starting them again at load would start containers before anything invokes the function |
| The wait after an asynchronous invocation fails in Lambda itself (a container that does not start), before it is tried again | 1 s every time, until the event's maximum age: `exception_retries` in `event_manager.py` is never incremented | 1 s, then twice as long each time, up to 5 minutes, until the event's maximum age; `TestSystemRetryDelay` pins it. A try throttled by the function's reservation is not such a failure: the reserved concurrency row has its wait. Either way an event that ages out after such failures goes to no destination and no dead-letter queue, as LocalStack's `process_failure_destination` raises before its dead-letter step (`TestAsyncSystemErrorAgesOut`) | AWS's Lambda developer guide, "Error handling and automatic retries in Lambda": "The retry interval increases exponentially from 1 second after the first attempt to a maximum of 5 minutes." AWS documentation that states a behavior wins over LocalStack |
| Which event invoke config an asynchronous invocation through an alias follows | The config of the version the alias routed the event to, read at each try; a config put on the alias itself is not read | The same; the version is chosen once, at the first try, and every retry runs it (`TestAsyncInvokeConfigOfExecutedVersion`, `TestAsyncRetryKeepsWeightedVersion`) | AWS's documentation does not say which config applies, so gostack follows LocalStack |
| A DynamoDB stream mapping after a restart with `PERSIST_LAMBDA=1` | Restores the mapping and starts its poller over from its `StartingPosition`: the shard iterators live in the poller's memory (`stream_poller.py`) | The same: the mapping persists and its position does not. A `TRIM_HORIZON` mapping hands the function again every record the stream still holds, and a `LATEST` one never hands the function the records written before the restart that it had not handed on yet | Saving a position per shard would need a checkpoint on every batch |
| An event source mapping of a Kinesis stream | Polls the stream through Kinesis | Created, stored and reported `Enabled` without checking the stream; nothing polls it | gostack has no Kinesis |
| `GetFunctionConfiguration` with a `Qualifier`, or a qualified ARN, that names an alias | Looks the qualifier up as a version only: `404 ResourceNotFoundException` | Answers the configuration of the version the alias points at, with the alias's ARN as `FunctionArn`, as `GetFunction` does in both. `TestGetFunctionConfigurationResolvesAnAlias` pins it | The botocore model's `Qualifier` documentation: "Specify a version or alias to get details about a published version of the function." |
| `AdditionalVersionWeights` of `CreateAlias` and `UpdateAlias` with a weight of `1.0` | `400 ValidationException`: it refuses a weight of 1.0 or more | Takes it; a weight over `1.0` or under `0.0` answers LocalStack's `ValidationException`. `TestAliasTakesAWeightOfOne` pins it | The model's `Weight` shape has `max` 1.0, and the message itself says "less than or equal to 1.0" |
| `MaxItems` of `ListFunctions`, `ListVersionsByFunction`, `ListAliases`, `ListFunctionUrlConfigs`, `ListCodeSigningConfigs` and `ListFunctionsByCodeSigningConfig` outside 1 to 10000 | Not checked: the page is cut at the value as given | `400 ValidationException`, "1 validation error detected: Value '0' at 'maxItems' failed to satisfy constraint: Member must have value greater than or equal to 1" (or "less than or equal to 10000"). `TestListsRefuseMaxItemsOutsideItsBounds` pins it. Above 50, `ListFunctions` and `ListVersionsByFunction` still answer at most 50 items and a `NextMarker`, where LocalStack answers as many as asked (`TestListFunctionsAnswersAtMost50`, `TestListVersionsByFunctionAnswersAtMost50`) | The model's `MaxListItems` shape bounds it to 1..10000. A `MaxItems` of `0` would answer an empty page whose `NextMarker` names the first item, so a paginating client never ends |
| What persists | localstack-persist pickles the function store, and the packages in LocalStack's internal bucket | Functions, versions (with the layer versions each names), aliases and tags, event source mappings with their tags, event invoke configs, reserved concurrency, provisioned concurrency configs (the requested count; their status does not), resource policies, function URL configs, layers with their versions and permissions, code signing configs and the function's code signing config, and recursion and runtime management configs persist under `PERSIST_LAMBDA` (`snapshot.go`); each zip package and layer package is an asset of Lambda's state directory, never inside `store.json` or `store.bin`. A version caught `Pending` or `InProgress` by a save finishes its transition after the restart, and an enabled mapping's poller starts again. An `Event` invocation still queued or waiting for a retry, a stream mapping's position, and the containers a provisioned config started do not persist | `architecture.md`, Persistence, Assets |
## Step Functions

gostack builds state machine definitions: create, describe, list, update,
delete, versions, aliases, tags and `ValidateStateMachineDefinition`, and
runs JSONPath executions, distributed Map included, with `ListMapRuns` and
`DescribeMapRun`. Activities, `UpdateMapRun` and `TestState` answer `501
InternalFailure`; `docs/features.md` lists both sets.

| Behavior | LocalStack | gostack | Why |
|---|---|---|---|
| A definition with a field the language does not have, or a state no transition reaches | Not checked against LocalStack's parser | Accepted and stored. AWS refuses both with `SCHEMA_VALIDATION_FAILED`. | The validator checks structure, transitions, types, templates and resources (`architecture.md`, "Step Functions"); these two checks are not built yet. |
| The text of a structural fault (a field of the wrong JSON type, both or neither of `Next` and `End`) with no AWS snapshot in LocalStack's tests | Not checked against LocalStack's parser | AWS's code and location with gostack's own text | No recorded AWS text to match. |
| A Map `Label` holding a backslash escape such as `\n` written as two characters | Decodes the escape first, then refuses the character it makes | Refuses the backslash | The decoded form is a quirk of LocalStack's Python codec; every other label check gives LocalStack's `Error=ValueError` text. |
| A JSONata definition | Stored and run | Stored as written and checked for shape only; an execution of it fails at its start | The interpreter runs JSONPath only. |
| A Task state | Calls the integration its resource names | Calls none: the state fails with `States.Runtime`, which its Retry and Catch see | Integrations are not built yet. |
| `executionCounts.running` of a map run after an item fails | Stays counted as running | Decremented, as for an item that succeeds | The item counts decrement it; LocalStack's execution counts leave it, which reads as an execution still going. |
| `toleratedFailurePercentage` of `DescribeMapRun` when it is a whole number | Written as a float, `0.0` | Written as `0` | The json codec writes every whole float64 without a fraction, for every service. Both parse to the same number. |
| `GetExecutionHistory` with `maxResults` | Not checked against LocalStack | The whole history in one answer, with no `nextToken` | Paging is not built yet. |
| An execution running when the container stops | Not checked against LocalStack | Gone after a restart: executions, their histories and map runs are not written to `PERSIST_STEPFUNCTIONS`, only machines, versions, aliases and tags are. On shutdown every running execution is aborted, and a `StartSyncExecution` still waiting answers `500 InternalError`. | Persisting a run means persisting its continuation; nothing a test or an application reads after a restart needs it. |
| A distributed Map item failure past `ToleratedFailureCount` or `ToleratedFailurePercentage`, or any item failure when neither is set | The Map state succeeds and the failed item's result is `null` | The map run fails with `States.ExceedToleratedFailureThreshold`, "The specified tolerated failure threshold was exceeded", and so does the Map state, as AWS does it (AWS's `TestState` snapshot in LocalStack's tests) | An application that sets a threshold relies on it to stop a run. |
| An execution that reaches 25,000 history events | Runs on | Fails with `States.Runtime`, "The execution reached the maximum number of history events (25000).", for EXPRESS machines too; a distributed Map item that reaches it on its own fails as an item | AWS's quota of 25,000 events per execution; without it a loop of Pass states or a retry with no delay runs, and an EXPRESS one cannot be stopped. AWS's error name for it was not checked. |
| A Retry with `IntervalSeconds` or `MaxDelaySeconds` under 1, `MaxAttempts` under 0 or over 99,999,999, or `BackoffRate` under 1 | Refused, with a `ValueError` text | Refused, with the same `Error=ValueError` text | LocalStack builds a retrier with these bounds. |

## JSON null inside a list or a map

AWS SDKs never send a `null` in these places, so the rows are for a hand-written
json body. The answers were probed against gostack main with `curl` on the json
protocol (`X-Amz-Target`), on a table `tab1` (hash key `id`, type `S`) and a
queue `pq0`. Where LocalStack answers `500`, gostack does not copy it. Two inputs
answer alike and have no row: a `null` in an `NS` list
(`400 ValidationException`, "A value provided cannot be converted into a
number") and in `UntagQueue`'s `TagKeys` (`200`).

| Input | LocalStack | gostack |
|---|---|---|
| `PutItem` with `"ExpressionAttributeNames":{"#n":null}` and `ConditionExpression` `attribute_not_exists(#n)` | `400 ValidationException`, "ExpressionAttributeNames contains invalid value: null for key #n" | `400 ValidationException`, "ExpressionAttributeNames contains invalid value: Empty attribute name for key #n" |
| `PutItem` with `"ss":{"SS":[null]}` | `400 ValidationException`, "One or more parameter values were invalid: An string set may not have a null string as a member" | `200`, and the set is stored with one empty string: `GetItem` returns `"SS":[""]` |
| `PutItem` with `"Expected":{"x":{"ComparisonOperator":"IN","AttributeValueList":[null]}}` | `400 ValidationException`, "The supplied Item contains a null AttributeValue" | `400 ValidationException`, "Supplied AttributeValue is empty, must contain exactly one of the supported datatypes" |
| `CreateQueue` and `SetQueueAttributes` with `"VisibilityTimeout":null` in `Attributes` | `200` | `400 InvalidAttributeValue`, "Invalid value for the parameter VisibilityTimeout. Reason: Must be between 0 and 43200." |
| `GetQueueAttributes` with `"AttributeNames":[null]` | `500` | `400 InvalidAttributeName`, "Unknown Attribute ." |
| `ReceiveMessage` with `"AttributeNames":[null]` and `"MessageAttributeNames":[null]` | `500` | `200` |
| `TagQueue` with `"Tags":{"k":null}` | `200`, and `ListQueueTags` then answers `{"Tags":{}}` | `200`, and `ListQueueTags` answers `{"Tags":{"k":""}}` |

## Accepted LocalStack-only behavior

gostack copies these although AWS does not have them. Each is a LocalStack switch
or quirk that a test or a user relies on.

| Behavior | What gostack does | AWS |
|---|---|---|
| `MaxNumberOfMessages=-1` | Returns every visible message | Invalid: "Valid values: 1 to 10" |
| `ChangeMessageVisibility` on a message a fill poll holds (`X-Localstack-Sqs-Override-Wait-Time-Seconds`) | Does nothing, silently | No such state: the hold exists only under the override header |
| A negative override wait | `500 CommonServiceException` | The header does not exist. A negative `WaitTimeSeconds` is `400 InvalidParameterValue`, as LocalStack has it. |
| `SQS_ENABLE_MESSAGE_RETENTION_PERIOD`, `SQS_DELAY_RECENTLY_DELETED`, `SQS_DELAY_PURGE_RETRY` | Each rule is off unless the variable is set | Always enforced (`QueueDeletedRecently`: "must wait 60 seconds") |
| `X-Localstack-Sqs-Override-Message-Count`, and `X-Localstack-Sqs-Override-Wait-Time-Seconds` on `ReceiveMessage` | The count header sets the `ReceiveMessage` count and lifts the `DeleteMessageBatch` entry limit. The wait header makes the poll a fill poll that waits that long. | No such headers |
| Panic text, `FAIL_FAST`, and the not-enabled error | The panic message differs from LocalStack's, `FAIL_FAST` answers 501, the not-enabled XML has no namespace, and a signed `s3`, `apigateway` or `es` call with no other indicator is 404 | No equivalent |
| An unsigned query request with no `Version` | Routed by its `Action` | `403 MissingAuthenticationToken` |
| Query `Accept: application/json`, and the developer API | `Accept: application/json` on a query call returns JSON, a `/_aws/sqs/messages` call without an `Action` is 400 where LocalStack answers 500, and a `PUT` falls through | No equivalent |
| A path-style request shaped like an SQS queue URL (`/<account>/<queue>`) | Goes to SQS, as in LocalStack | S3 reads the first segment as a bucket and the rest as a key |
| STS and IAM user access keys | `LSIA` prefix for STS and `LKIA` for IAM users, `ASIA` and `AKIA` under `PARITY_AWS_ACCESS_KEY_ID`, as LocalStack's IAM patch does | `ASIA` for temporary keys, `AKIA` for user keys |
| STS `AssumeRoot`, `DecodeAuthorizationMessage`, `GetDelegatedAccessToken`, `GetWebIdentityToken` | Answer `501 InternalFailure`, as LocalStack does: no provider handles them and moto does not implement them | AWS implements them |
| `PERSIST_*` parsing | `nan` and `inf` in `PERSIST_FREQUENCY` are refused, hexadecimal floats such as `0x1p4` are refused, `PERSIST_COGNITO` keeps its hyphen quirk, and an absolute symlink under the base directory is refused | AWS has no persistence |
| A website `GET` of an SSE-C object, or of a `GLACIER` or `DEEP_ARCHIVE` object that is not restored | `500 InternalError`, which names the `GetObject` operation and the error (`writeSiteFailure`). Probed against LocalStack 8b9a79f. | AWS documents no answer for a website endpoint here. |

# Known client issues

| Client | Symptom | Cause and workaround |
|---|---|---|
| aws-sdk-go-v2 (smithy-go v1.28.9 and earlier) | A response over about 4 KiB fails now and then with `use of closed network connection`. On a FIFO queue the retry comes back empty and the message group stays locked for the visibility timeout. | The SDK closes the request body when the headers arrive, and smithy-go's `WriteTo` then returns `io.EOF`, so net/http drops the connection. It only shows against a server that answers within microseconds, which gostack does. Upstream: [aws/smithy-go#751](https://github.com/aws/smithy-go/issues/751). Wrap the HTTP transport so the request body has only `Read` and `Close`; `readOnlyBodies` in `bench/loadgen.go` does this. |
