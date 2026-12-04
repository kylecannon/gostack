---
paths:
  - "internal/service/lambda/**"
verified-at: 5ef40e72c0721bf1bebe740c631ffc24f2054405
---
# Lambda
Lambda's control plane: functions from a zip in the request, a zip in S3 or an image URI; code and configuration updates; versions; aliases; tags. No invocation.
- Entry points: `lambda/provider.go` (`Registration`, the mutating set, Reset), `functions.go`, `update.go`, `versions.go`, `aliases.go`, `tags.go`, `code.go`, `transition.go`, `validate.go`, `output.go`, `state.go`, `snapshot.go`.
- How it works:
  - 17 operations (`Test_implemented`). Invoke and the rest answer 501 through the generated `Unimplemented`.
  - A State per account and region holds functions by name; each function holds `$LATEST`, its published versions and its aliases.
  - A zip is checked, hashed and stored as a blob (`code.go`). A package from S3 is read with GetObject through `internal/inproc`. An image stores its URI only.
  - `Code.Location` points at `/_gostack/services/lambda/code/{id}` (`codePath`; `/_aws/lambda/code/{id}` serves too), mounted by `DeveloperMount`, which streams the blob unsigned.
  - A version is Pending after create and InProgress after an update until a timer per version settles it (`transition.go`); a change while it is in transition answers `ResourceConflictException`. Tests end transitions with `SettleAll`, never the clock.
  - The snapshot (`{"v":1}`, `testdata/snapshot-v1.json` frozen) names blobs by id; `References` hands them to the engine's assets. Restore re-arms the transitions it caught.
- Touches: wire (`internal/api/lambda`), state (assets via `UseBlobs`, `cmd/gostack/services.go` `assetUsers`), s3 (GetObject), parity (`DEPENDS_ON` lambda -> s3; LocalStack's api package is `lambda_`).
- Watch out:
  - `UseBlobs` comes after Load, as for S3; before it packages live in an ephemeral store.
  - A replaced or deleted package is removed only when no version still names it (`codeUsed`).
  - Settings come from `cmd/gostack/settings-lambda.go`; `Host` is LOCALSTACK_HOST for `Code.Location`.
