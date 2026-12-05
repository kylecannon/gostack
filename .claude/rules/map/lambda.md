---
paths:
  - "internal/service/lambda/**"
  - "internal/container/**"
verified-at: 8a143a203731d6819a4645543860b2c864624ae3
---
# Lambda
Lambda's control plane: functions from a zip in the request, a zip in S3 or an image URI; code and configuration updates; versions; aliases; tags; Invoke in Docker.
- Entry points: `lambda/provider.go` (`Registration`, the mutating set, Reset), `functions.go`, `update.go`, `versions.go`, `aliases.go`, `tags.go`, `code.go`, `transition.go`, `validate.go`, `output.go`, `state.go`, `snapshot.go`; Invoke: `invoke.go`, `runtime.go` (container pool), `start.go`, `callbacks.go`, `docker-flags.go`; `internal/container/docker.go`, `spec.go`.
- How it works:
  - 18 operations (`Test_implemented`). The rest answer 501 through the generated `Unimplemented`.
  - Invoke runs `public.ecr.aws/lambda/<runtime>` via the moby client with lambda-runtime-init copied in; the init posts to `/_localstack_lambda/` (`mount`). Output goes to `/aws/lambda/<name>` via `internal/logsink`. Idle containers wait on a timer; lock order is in `runtime.go`.
  - A State per account and region holds functions by name; each function holds `$LATEST`, its published versions and its aliases.
  - A zip is checked, hashed and stored as a blob (`code.go`). A package from S3 is read with GetObject through `internal/inproc`. An image stores its URI only.
  - `Code.Location` points at `/_gostack/services/lambda/code/{id}` (`codePath`; `/_aws/lambda/code/{id}` serves too), mounted by `DeveloperMount`, which streams the blob unsigned.
  - A version is Pending after create and InProgress after an update until a timer per version settles it (`transition.go`); a change while it is in transition answers `ResourceConflictException`. Tests end transitions with `SettleAll`, never the clock.
  - The snapshot (`{"v":1}`, `testdata/snapshot-v1.json` frozen) names blobs by id; `References` hands them to the engine's assets. Restore re-arms the transitions it caught.
- Touches: wire (`internal/api/lambda`), state (assets via `UseBlobs`, `cmd/gostack/services.go` `assetUsers`), s3 (GetObject), parity (`DEPENDS_ON` lambda -> logs, s3, sts; LocalStack's api package is `lambda_`).
- Watch out:
  - `UseBlobs` comes after Load, as for S3; before it packages live in an ephemeral store.
  - A replaced or deleted package is removed only when no version still names it (`codeUsed`).
  - Settings come from `cmd/gostack/settings-lambda.go`; `Host` is LOCALSTACK_HOST for `Code.Location`.
