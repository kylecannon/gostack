package sts_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/kylecannon/gostack/internal/service/sts"
)

// BenchmarkAssumeRole calls AssumeRole through the real gateway, which asks
// IAM for the role's RoleId with an in-process GetRole. The cells are an IAM
// that holds the role, one that does not, and no IAM bound, which skips the
// call. A caller that sends "Accept: application/json" gets the credentials as
// json, a second path through the service:
//
//	BenchmarkAssumeRole/iam=bound/role=held/accept=json
//
// STS persists nothing, so there is no persistence cell, and the role ARN is
// its only input.
func BenchmarkAssumeRole(b *testing.B) {
	const roleArn = "arn:aws:iam::000000000000:role/bench"

	for _, cell := range []struct {
		name       string
		bound, has bool
		accept     string
	}{
		{name: "iam=bound/role=held", bound: true, has: true},
		{name: "iam=bound/role=held/accept=json", bound: true, has: true, accept: "application/json"},
		{name: "iam=bound/role=absent", bound: true},
		{name: "iam=unbound"},
	} {
		b.Run(cell.name, func(b *testing.B) {
			regs := []service.Registration{sts.New(nil).Registration(), iam.New(nil).Registration()}

			g, err := gateway.New(
				func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddress}} }, regs, nil, nil,
			)
			if err != nil {
				b.Fatal(err)
			}

			if cell.bound {
				regs[0].Bind(g.InternalHandler())
			}

			if cell.has {
				benchCall(b, g.Handler(), "iam", url.Values{
					paramAction: {"CreateRole"}, paramVersion: {iamAPIVersion}, "RoleName": {"bench"},
					"AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":[]}`},
				}.Encode())
			}

			form := url.Values{
				paramAction: {opAssumeRole}, paramVersion: {"2011-06-15"}, paramRoleArn: {roleArn},
				paramSession: {session1},
			}.Encode()

			b.ReportAllocs()

			for b.Loop() {
				benchCallAccept(b, g.Handler(), "sts", form, cell.accept)
			}
		})
	}
}

// benchCall sends one query call for svc through h and fails on any
// answer but 200.
func benchCall(b *testing.B, h http.Handler, svc, form string) {
	b.Helper()

	benchCallAccept(b, h, svc, form, "")
}

// benchCallAccept is benchCall with an Accept header, when accept is not "".
func benchCallAccept(b *testing.B, h http.Handler, svc, form, accept string) {
	b.Helper()

	req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "http://localhost:4566/",
		strings.NewReader(form))
	if err != nil {
		b.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20130524/"+region+"/"+svc+
		"/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

	if accept != "" {
		req.Header.Set("Accept", accept)
	}

	w := &sink{header: http.Header{}}
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		b.Fatalf("%s: status %d", svc, w.status)
	}
}
