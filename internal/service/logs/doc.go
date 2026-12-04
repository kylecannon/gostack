// Package logs implements the part of CloudWatch Logs that Lambda and Step
// Functions write to and their tests read back: log groups with their
// retention and tags, log streams, and the events in them, appended with
// PutLogEvents and read with GetLogEvents and FilterLogEvents. Every other
// operation answers 501 through the generated Unimplemented.
//
// Another service of the process appends its output by calling PutLogEvents
// through internal/inproc, as an outside client would; internal/logsink does
// that and creates the group and stream on the first write.
//
// Retention is stored and reported but never applied: nothing runs while the
// process is idle to expire events. FilterLogEvents matches the filter-pattern
// subset in filter-pattern.go; a pattern outside it matches every event, as
// LocalStack Community matches every event whatever the pattern.
package logs
