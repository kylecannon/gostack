package gateway_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/require"
)

// readAnswer reads the request's body as the SQS service does, json whole or a
// query form as text, which arms its meter (protocol.ArmBody), and answers 200.
func readAnswer(w http.ResponseWriter, rc *request.Context) {
	var err error
	if strings.HasPrefix(rc.Request.Header.Get(headerType), "application/x-www-form-urlencoded") {
		_, err = protocol.ReadRequestText(rc.Request, protocol.FormDecode)
	} else {
		_, err = protocol.ReadRequest(rc.Request)
	}

	if err != nil {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	w.WriteHeader(http.StatusOK)
}

// BenchmarkGatewaySendMessage sends a SendMessage over a real connection with
// the in-flight bound on, as start-up sets it, to a handler that reads the body
// as the SQS service does: what the gateway costs a body it meters, which a
// body of protocol.FreeBody or less is only to time it. The 64 KiB cell is
// FreeBody itself, the largest body that is never charged.
//
//	BenchmarkGatewaySendMessage/proto=json/payload=256B
func BenchmarkGatewaySendMessage(b *testing.B) {
	protocol.SetInFlight(protocol.DefaultInFlight)
	b.Cleanup(func() { protocol.SetInFlight(0) })

	g, err := gateway.New(newSettings().get, []service.Registration{sqsRegistration(readAnswer)}, nil, nil)
	require.NoError(b, err)

	server := httptest.NewServer(g.Handler())
	b.Cleanup(server.Close)

	queue := "http://localhost:4566/000000000000/q"

	for _, query := range []bool{false, true} {
		for _, payload := range []struct {
			name  string
			bytes int
		}{{"256B", 256}, {"64KiB", 64 << 10}} {
			message := strings.Repeat("m", payload.bytes)

			header := http.Header{headerAuth: {signed("test", usEast1, nameSQS)}}
			body := `{"QueueUrl":"` + queue + `","MessageBody":"` + message + `"}`
			proto := "json"

			if query {
				proto = "query"
				header.Set(headerType, formType)
				body = "Action=SendMessage&Version=2012-11-05&QueueUrl=" + url.QueryEscape(queue) +
					"&MessageBody=" + message
			} else {
				header.Set(headerType, jsonType)
				header.Set(headerTarget, targetSendMessage)
			}

			b.Run("proto="+proto+"/payload="+payload.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(payload.bytes))

				for b.Loop() {
					sendOnce(b, server, header, body)
				}
			})
		}
	}
}

// sendOnce sends body with header to server and fails the benchmark on any
// answer but 200.
func sendOnce(b *testing.B, server *httptest.Server, header http.Header, body string) {
	b.Helper()

	r, err := http.NewRequestWithContext(b.Context(), http.MethodPost, server.URL+"/", strings.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}

	r.Header = header

	resp, err := server.Client().Do(r)
	if err != nil {
		b.Fatal(err)
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b.Fatalf("status %d", resp.StatusCode)
	}
}
