---
paths:
  - "internal/service/logs/**"
  - "internal/logsink/**"
verified-at: 480f0ededd422802dd6f6489128609687f741423
---
# CloudWatch Logs
Log groups, log streams and their events, as far as Lambda and Step Functions write and read them; the client other services write their output through.
- Entry points: `logs/provider.go` (`Registration`, the mutating set, ARN parsing), `state.go`, `put-log-events.go`, `get-log-events.go`, `filter-log-events.go`, `filter-pattern.go`, `json-pattern.go`, `snapshot.go`; `internal/logsink/logsink.go`.
- How it works:
  - 18 operations: groups, streams, events, retention and tags. The rest answer 501 through the generated `Unimplemented`.
  - A State per account and region holds groups by name. Each stream keeps its events in (timestamp, Seq) order. Seq is per group, and it is FilterLogEvents' eventId.
  - A put holds the State's lock for reading and the stream's for writing. A batch older than the stream's newest event is merged into a new slice, so a reader keeps the slice it took under the lock.
  - GetLogEvents tokens are `f/` or `b/` plus an index. FilterLogEvents merges the streams through a binary heap, and its token is the last event's timestamp and Seq. DescribeLogStreams' token is moto's `group@stream`.
  - `filter-pattern.go` reads term and `%regex%` patterns; `json-pattern.go` parses `{ ... }` patterns. A `[...]` pattern, or one that does not parse, matches every event, as in LocalStack Community.
  - Retention applies at put: an event older than it is left out and reported in `expiredLogEventEndIndex`. Stored events never expire.
  - `logsink.Sink.Put` calls PutLogEvents through `internal/inproc`. When the group or stream is missing, it creates them and retries, as LocalStack's Lambda does. It imports no logs package.
- Touches: wire (`internal/api/logs`), state (`snapshot.go`, `{"v":1}` envelope), server (inproc, registration).
- Watch out:
  - PutLogEvents never creates a group or stream; only the sink does.
  - Every handler with a checked member calls `Validate`, whose generated min checks refuse an empty name, prefix, identifier or ARN; `refuseEmpty` refuses an empty tag key or list element. Restore refuses a nameless group or stream.
  - Logs' validation errors are `InvalidParameterException` (`codegen` `config.go`), and handlers call `Validate` themselves.
