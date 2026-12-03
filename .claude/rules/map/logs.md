---
paths:
  - "internal/service/logs/**"
  - "internal/logsink/**"
verified-at: 8d70e41abb08abd41e7c64539b4292cc89fff5c5
---
# CloudWatch Logs
Log groups, log streams and their events, as far as Lambda and Step Functions write and read them; the client other services write their output through.
- Entry points: `logs/provider.go` (`Registration`, the mutating set, ARN parsing), `state.go`, `put-log-events.go`, `get-log-events.go`, `filter-log-events.go`, `filter-pattern.go`, `snapshot.go`; `internal/logsink/logsink.go`.
- How it works:
  - 18 operations: groups, streams, events, retention and tags. The rest answer 501 through the generated `Unimplemented`.
  - A State per account and region holds groups by name. Each stream keeps its events in (timestamp, Seq) order. Seq is per group, and it is FilterLogEvents' eventId.
  - A put holds the State's lock for reading and the stream's for writing. A batch older than the stream's newest event is merged into a new slice, so a reader keeps the slice it took under the lock.
  - GetLogEvents tokens are `f/` or `b/` plus an index. FilterLogEvents merges the streams, and its token is the last event's timestamp and Seq. DescribeLogStreams' token is moto's `group@stream`.
  - `filter-pattern.go` holds the pattern subset: terms, quoted terms, `?` and `-` terms, and JSON comparisons. Any other pattern matches every event, as in LocalStack Community.
  - Retention is stored and never applied.
  - `logsink.Sink.Put` calls PutLogEvents through `internal/inproc`. When the group or stream is missing, it creates them and retries, as LocalStack's Lambda does. It imports no logs package.
- Touches: wire (`internal/api/logs`), state (`snapshot.go`, `{"v":1}` envelope), server (inproc, registration).
- Watch out:
  - PutLogEvents never creates a group or stream; only the sink does.
  - Logs' validation errors are `InvalidParameterException` (`codegen` `config.go`), and handlers call `Validate` themselves.
