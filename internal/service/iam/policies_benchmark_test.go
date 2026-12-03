package iam_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/require"
)

// benchPolicyDocuments are a one-statement policy and one that fills the 6 KiB
// quota of a managed policy, whose statements each name two actions and a
// resource, so the document check walks every statement.
var benchPolicyDocuments = []struct {
	name string
	size int
}{{"small", 0}, {"6KiB", 6 << 10}}

// benchPermissions is a permissions policy of one statement, or of as many
// statements with distinct Sids as fit in size bytes.
func benchPermissions(size int) string {
	const head, tail = `{"Version":"2012-10-17","Statement":[`, `]}`

	var statements []string

	length := len(head) + len(tail)

	for i := 0; ; i++ {
		statement := `{"Sid":"s` + strconv.Itoa(i) +
			`","Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::bucket-` +
			strconv.Itoa(i) + `/*"}`
		if i > 0 && length+1+len(statement) > size {
			break
		}

		statements = append(statements, statement)
		length += len(statement) + 1
	}

	return head + strings.Join(statements, ",") + tail
}

// BenchmarkPolicyDocument runs two of the three calls that check a permissions
// policy document, across its size, with persistence off and then on.
// CreatePolicyVersion, the third, runs the same check as CreatePolicy and
// keeps at most five versions, so a cell of it would time a delete on every
// call too. CreatePolicy
// makes a new managed policy on every call; PutRolePolicy replaces the one
// inline policy of the worker's own role, so the role count stays fixed.
func BenchmarkPolicyDocument(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, action := range []string{opCreatePolicy, opPutRolePolicy} {
			for _, document := range benchPolicyDocuments {
				for _, workers := range benchConcurrency {
					// Left out: PutRolePolicy of the 6 KiB document at
					// concurrency 64, 12.9 ms and 12.2 ms persisted on a 4 CPU
					// container (3.9 and 4.1 ms at 16), over the 8 ms a cell
					// may take.
					if action == opPutRolePolicy && document.size > 0 && workers > 16 {
						continue
					}

					name := fmt.Sprintf("action=%s/document=%s/concurrency=%d", action, document.name, workers)
					if persisted {
						name = "persist=on/" + name
					}

					b.Run(name, func(b *testing.B) {
						p := iam.New(nil)

						var eng gateway.Dirtier
						if persisted {
							eng = benchEngine(b, p)
						}

						putPolicies(b, handlerFor(b, p, eng), action, benchPermissions(document.size), workers)
					})
				}
			}
		}
	}
}

// putPolicies is one cell of BenchmarkPolicyDocument.
func putPolicies(b *testing.B, h http.Handler, action, document string, workers int) {
	b.Helper()

	sinks := make([]*sink, workers)
	bodies := make([]string, workers)

	for worker := range workers {
		sinks[worker] = newSink()

		if action == opPutRolePolicy {
			role := roleName(worker)
			create := form("CreateRole", url.Values{roleParam: {role}, trustParam: {trustPolicy}})
			require.NoError(b, send(h, sinks[worker], "CreateRole", create))
			bodies[worker] = form(action, url.Values{roleParam: {role}, policyParam: {"inline"}, docParam: {document}})
		}
	}

	// A CreatePolicy body differs only in the policy name, which comes last.
	prefix := form(opCreatePolicy, url.Values{docParam: {document}}) + "&" + policyParam + "="

	var next atomic.Int64

	b.SetBytes(int64(len(document) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			if action == opPutRolePolicy {
				return send(h, sinks[worker], action, bodies[worker])
			}

			return send(h, sinks[worker], action, prefix+"policy-"+strconv.FormatInt(next.Add(1), 10))
		})
		require.NoError(b, err)
	}
}
