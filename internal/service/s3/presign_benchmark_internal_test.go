package s3

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/kylecannon/gostack/internal/service/sts"
	"github.com/stretchr/testify/require"
)

// BenchmarkCheckPresigned measures the presign check of a GET, by signature
// version and with S3_SKIP_SIGNATURE_VALIDATION off and on:
//
//	BenchmarkCheckPresigned/sig=v4/validate=on
//
// validate=off reads the parameters and moves the query's headers; on also
// computes the signature and checks the expiry. Those cells sign with the
// "test" key, which no lookup holds. The key= cells sign with a key STS's
// AssumeRole issued, found by the first lookup, and one IAM's
// CreateAccessKey issued, found by the second after STS misses:
//
//	BenchmarkCheckPresigned/sig=v4/validate=on/key=iam
func BenchmarkCheckPresigned(b *testing.B) {
	now := time.Now()
	queries := []struct {
		name  string
		query string
	}{
		{"v2", presignV2(now.Add(time.Hour))},
		{"v4", presignV4(goldenHost, now, 3600)},
	}

	for _, q := range queries {
		for _, validate := range []bool{false, true} {
			name := "sig=" + q.name + "/validate=off"
			if validate {
				name = "sig=" + q.name + "/validate=on"
			}

			b.Run(name, func(b *testing.B) {
				p := New(func() Settings { return Settings{ValidateSignatures: validate, GatewayPort: 4566} }, nil)
				benchPresigned(b, p, q.query)
			})
		}
	}

	stsKeys, iamKeys := sts.New(nil), iam.New(nil)
	issued := issueKeys(b, stsKeys, iamKeys)

	for _, key := range []string{"sts", "iam"} {
		b.Run("sig=v4/validate=on/key="+key, func(b *testing.B) {
			p := New(func() Settings { return Settings{ValidateSignatures: true, GatewayPort: 4566} }, nil)
			p.UseSecrets(stsKeys.SecretOf, iamKeys.SecretOf)
			benchPresigned(b, p, presignV4With(goldenHost, now, 3600, issued[key].id, issued[key].secret))
		})
	}
}

func benchPresigned(b *testing.B, p *Provider, query string) {
	b.Helper()

	r := presignedRequest(query)
	require.Nil(b, p.checkPresigned(r))

	b.ReportAllocs()

	for b.Loop() {
		_ = p.checkPresigned(r)
	}
}

// actionParam names the operation of a query call.
const (
	actionParam  = "Action"
	versionParam = "Version"
)

// issuedKey is an access key and its secret.
type issuedKey struct{ id, secret string }

// issueKeys has STS issue a key with AssumeRole and IAM one with
// CreateAccessKey, through a gateway that serves both.
func issueKeys(b *testing.B, stsKeys *sts.Provider, iamKeys *iam.Provider) map[string]issuedKey {
	b.Helper()

	g, err := gateway.New(func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} },
		[]service.Registration{stsKeys.Registration(), iamKeys.Registration()}, nil, nil)
	require.NoError(b, err)

	call := func(svc string, form url.Values) []byte {
		req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "http://localhost:4566/",
			strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+svc+
			"/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, req)
		require.Equal(b, http.StatusOK, w.Code, w.Body.String())

		return w.Body.Bytes()
	}

	var assumed struct {
		ID     string `xml:"AssumeRoleResult>Credentials>AccessKeyId"`
		Secret string `xml:"AssumeRoleResult>Credentials>SecretAccessKey"`
	}
	require.NoError(b, xml.Unmarshal(call("sts", url.Values{
		actionParam: {"AssumeRole"}, versionParam: {"2011-06-15"},
		"RoleArn": {"arn:aws:iam::000000000000:role/r"}, "RoleSessionName": {"bench"},
	}), &assumed))

	call("iam", url.Values{actionParam: {"CreateUser"}, versionParam: {"2010-05-08"}, "UserName": {"u"}})

	var created struct {
		ID     string `xml:"CreateAccessKeyResult>AccessKey>AccessKeyId"`
		Secret string `xml:"CreateAccessKeyResult>AccessKey>SecretAccessKey"`
	}
	require.NoError(b, xml.Unmarshal(call("iam", url.Values{
		actionParam: {"CreateAccessKey"}, versionParam: {"2010-05-08"}, "UserName": {"u"},
	}), &created))

	return map[string]issuedKey{
		"sts": {id: assumed.ID, secret: assumed.Secret},
		"iam": {id: created.ID, secret: created.Secret},
	}
}
