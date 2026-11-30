// Command diff is the differential parity harness: it runs the same SDK calls
// against two endpoints, gostack and the LocalStack image, and reports where
// the answers differ.
//
// A case is a named sequence of calls for one service, with setup and
// teardown (case.go). A run executes every case on both sides at once and
// compares the calls in order: success or error, the error code, message and
// HTTP status, and the response after normalization (normalize.go). Every
// normalization rule is listed there with its reason; a normalized field is
// not checked.
//
// Besides hand-written cases, a seeded generator per DynamoDB expression
// language and for PartiQL produces valid and invalid inputs over a small
// fixed table (gen*.go). A seed reproduces a case exactly: -case selects the
// language and -seed the seed.
//
// Each difference is matched against the committed known differences,
// known/<service>.yaml. A difference that is not listed fails the run, and so
// does a listed one that no longer differs, so the list cannot rot. The report
// groups the differences by operation and ranks them by signature.
//
//	go run ./parity/diff -services dynamodb -a-image gostack:dev -b-image gostack-parity-localstack:8b9a79f
//	go run ./parity/diff -a-endpoint http://localhost:4566 -b-endpoint http://localhost:4567 -case 'gen/update' -seed 42
//
// make parity-diff wraps the first form. It needs Docker and is not part of
// the pull-request gate; docs/standards.md, "Gates", says when it runs.
package main
