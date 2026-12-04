---
paths:
  - "cmd/gostack/**"
  - "internal/gateway/**"
  - "internal/route/**"
  - "internal/request/**"
  - "internal/account/**"
  - "internal/sigv4/**"
  - "internal/awserr/**"
  - "internal/inproc/**"
  - "internal/internalapi/**"
  - "internal/lifecycle/**"
  - "internal/config/**"
  - "internal/tlscert/**"
  - "internal/service/*.go"
  - "api/openapi/**"
verified-at: fe04d7760eed99c6dcf1de893dfc11b25c700b21
---
# Server
The gostack binary, startup to shutdown: the HTTP gateway, service detection, the request context, credential and account parsing, AWS errors, the in-process cross-service client, and the `/_gostack` internal API.
- Entry points: `cmd/gostack/main.go`, `start.go` (`start`, `loadState`, `serve`), `services.go` (`registrations()`: 14 services; `wire()` hands STS and S3 the key lookups); `internal/gateway/gateway.go` and `dispatch.go`; `internal/route/route.go` (`Table.Detect`); `internal/service/service.go` (`Registration`).
- How it works:
  - Startup (`start.go`):
    1. providers;
    2. request limits;
    3. `persist.New`, `Register`, then `Lock`;
    4. `loadState`;
    5. the inproc hub and `bind`;
    6. `gw.Listen`;
    7. `serve`: start and ready hooks, then `Ready.`.

    State loads before the listeners bind.
  - Middleware order (`gateway.go`): markInternal, shutdownGuard, claimService, preprocess, CORS, decodeContent, responseHeaders, recoverPanic.
  - Detect order (`route.go`): the owner mark (`service.OwnerOf`), signing name, X-Amz-Target, host, form Action, then each Fallback in registration order.
  - A successful call marks its service dirty when `Registration.Mutating` says so. Every service but S3 sets its own rule; S3 uses `defaultMutating` (`gateway/dispatch.go`).
  - Shutdown deadlines come from `lifecycle.PlanShutdown`.
  - `/_gostack` is canonical. The `/_localstack` aliases (`internalapi/mount.go`) and `/_aws` aliases (`gateway.go` `developerPrefixes`) are off with `GOSTACK_COMPAT_PATHS=0`.
- Touches:
  - wire (the generated dispatchers);
  - every service, through `Registration` and through inproc calls back into the gateway handler;
  - state (MarkDirty, Load, the `/_gostack/state` routes).
- Watch out:
  - As PID 1, `lifecycle.Supervisor` re-runs gostack as a child process with `SUPERVISOR_PID` set, so debug the child path.
  - `cmd/gostack/status.go` is the image HEALTHCHECK and runs before config loads.
  - `api/openapi/gostack.yaml` is embedded and checked by `internalapi/gostack_test.go`.
  - A request claimed by host runs only its claimant's Preprocess.
