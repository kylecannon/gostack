package sts_test

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/kylecannon/gostack/internal/service/sts"
)

// sink is the ResponseWriter of a benchmark. It keeps the status and the size,
// so the measurement is the server's work and not a recorder's.
type sink struct {
	header http.Header
	status int
	size   int
}

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
}

func (s *sink) Write(p []byte) (int, error) {
	s.WriteHeader(http.StatusOK)
	s.size += len(p)

	return len(p), nil
}

// BenchmarkGetCallerIdentity calls GetCallerIdentity through the real gateway.
// STS speaks one wire protocol, query. A caller that sends "Accept:
// application/json" gets the answer as json, which is a second path through the
// service, so both are cells. A call signed with an IAM user's key asks IAM for
// the user, the lookup cmd/gostack wires, so it is a third:
//
//	BenchmarkGetCallerIdentity/proto=query/accept=xml/key=user
//
// STS has no payload or queue axis, and it keeps no state, so it has no
// persistence cell.
func BenchmarkGetCallerIdentity(b *testing.B) {
	stsProvider, iamProvider := sts.New(nil), iam.New(nil)
	stsProvider.UseUsers(iamProvider.UserOfAccessKey)

	g, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddress}} },
		[]service.Registration{stsProvider.Registration(), iamProvider.Registration()}, nil, nil,
	)
	if err != nil {
		b.Fatal(err)
	}

	userKey := createUserKey(b, g.Handler())

	form := "Action=GetCallerIdentity&Version=2011-06-15"

	for _, cell := range []struct{ name, accept, key string }{
		{"proto=query/accept=xml", "", "test"},
		{"proto=query/accept=json", "application/json", "test"},
		{"proto=query/accept=xml/key=user", "", userKey},
	} {
		b.Run(cell.name, func(b *testing.B) {
			header := http.Header{
				"Content-Type": {"application/x-www-form-urlencoded; charset=utf-8"},
				"Authorization": {"AWS4-HMAC-SHA256 Credential=" + cell.key + "/20130524/" + region +
					"/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc"},
			}

			if cell.accept != "" {
				header.Set("Accept", cell.accept)
			}

			w := &sink{header: http.Header{}}

			b.ReportAllocs()

			for b.Loop() {
				clear(w.header)
				w.status, w.size = 0, 0

				req, err := http.NewRequestWithContext(
					b.Context(), http.MethodPost, "http://localhost:4566/", strings.NewReader(form),
				)
				if err != nil {
					b.Fatal(err)
				}

				req.Header = header

				g.Handler().ServeHTTP(w, req)

				if w.status != http.StatusOK {
					b.Fatalf("status %d", w.status)
				}
			}
		})
	}
}

// benchUser is the IAM user createUserKey makes.
const benchUser = "bench-user"

// createUserKey creates an IAM user through h and returns the ID of an access
// key issued to it.
func createUserKey(b *testing.B, h http.Handler) string {
	b.Helper()

	benchCall(b, h, "iam", url.Values{
		paramAction: {"CreateUser"}, paramVersion: {iamAPIVersion}, paramUserName: {benchUser},
	}.Encode())

	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "http://localhost:4566/",
		strings.NewReader(url.Values{
			paramAction: {"CreateAccessKey"}, paramVersion: {iamAPIVersion}, paramUserName: {benchUser},
		}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20130524/"+region+
		"/iam/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	var created struct {
		ID string `xml:"CreateAccessKeyResult>AccessKey>AccessKeyId"`
	}
	if w.Code != http.StatusOK || xml.Unmarshal(w.Body.Bytes(), &created) != nil || created.ID == "" {
		b.Fatalf("CreateAccessKey: %d %s", w.Code, w.Body.String())
	}

	// The key's calls answer as the user, so the cell measures the lookup.
	req = httptest.NewRequestWithContext(b.Context(), http.MethodPost, "http://localhost:4566/",
		strings.NewReader("Action=GetCallerIdentity&Version=2011-06-15"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+created.ID+"/20130524/"+region+
		"/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if !strings.Contains(w.Body.String(), ":user/"+benchUser+"</Arn>") {
		b.Fatalf("GetCallerIdentity with the user's key: %s", w.Body.String())
	}

	return created.ID
}
