// Command diff is the differential parity harness: it runs the same SDK calls
// against two endpoints, gostack and the LocalStack image, and reports where
// the answers differ.
//
// A case is a named sequence of calls for one service, with setup and
// teardown (case.go). A run executes every case on both sides at once and
// compares the calls in order, decoded and on the wire, after normalization
// (normalize.go). The generated DynamoDB cases are in dynamodb-gen*.go, the
// hand-written ones in dynamodb-cases*.go, and the known differences in
// known/<service>.yaml.
//
// docs/architecture.md, "Differential parity", describes the harness, and
// docs/standards.md, "Gates", says when it runs and when it fails. make
// parity-diff runs it against two images; -a-endpoint and -b-endpoint run it
// against servers already up:
//
//	go run ./parity/diff -a-endpoint http://localhost:4566 -b-endpoint http://localhost:4567 -case 'gen/update' -seed 42
package main
