package ses_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/stretchr/testify/require"
)

// The SES send matrix (docs/standards.md, "Benchmarks"): SendEmail and
// SendRawEmail through the real gateway handler, with no network between.
// Sub-benchmark names carry the axes, for example
//
//	BenchmarkSendEmail/persist=on/payload=64KiB/concurrency=16
//
// At concurrency 16 one iteration is 16 simultaneous sends, so ns/op is per
// sixteen. A send counts in the quota and so marks SES dirty: the persist=on
// rows count what that adds. Each send also keeps its message in the mailbox,
// which the benchmark empties every clearEvery iterations, outside the timer,
// so a cell measures a send and not a mailbox that grows with b.N.

const (
	benchEndpoint = "http://localhost:4566/"
	benchAuth     = "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/ses/aws4_request, " +
		"SignedHeaders=host, Signature=x"
	clearEvery = 256
	sesName    = "ses"
)

var (
	benchConcurrency = []int{1, 16, 64}
	// benchPayloads are a small body, 64 KiB, and the largest message SES
	// takes: 10 MB after base64, which is 7 MiB of raw message.
	benchPayloads = []struct {
		name string
		size int
	}{{"256B", 256}, {"64KiB", 64 << 10}, {"max", 7 << 20}}
)

// tooSlowToGate is true for the cells that do not reach the 50 iterations in
// the benchmark job's 500 ms that a cell needs to be gated on: a 7 MiB send at
// one worker took 8.9 to 9.7 ms (SendEmail) and 31 to 34 ms (SendRawEmail) on
// darwin/arm64, and 30 to 505 ms at 16 and 64 workers, so the max payload is
// left out at every concurrency. The payload axis is covered by 64 KiB, whose
// slowest cell, SendRawEmail at 64 workers, took 3.3 to 3.8 ms.
func tooSlowToGate(payload int) bool {
	return payload > 64<<10
}

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// send serves one query call and fails on any answer but 200.
func send(h http.Handler, w *sink, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	req.Header = http.Header{
		"Authorization": {benchAuth},
		"Content-Type":  {"application/x-www-form-urlencoded"},
	}
	w.status = http.StatusOK
	clear(w.header)
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		return fmt.Errorf("answered %d", w.status)
	}

	return nil
}

func form(params ...string) []byte {
	v := url.Values{"Version": {"2010-12-01"}}
	for i := 0; i+1 < len(params); i += 2 {
		v.Set(params[i], params[i+1])
	}

	return []byte(v.Encode())
}

// fanOut runs fn once on each of workers goroutines and returns the first error.
func fanOut(workers int, fn func(worker int) error) error {
	errs := make([]error, workers)

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() { errs[worker] = fn(worker) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// sendMatrix runs the call body makes at every payload, concurrency and
// persistence, from a verified sender.
func sendMatrix(b *testing.B, body func(payload string) []byte) {
	b.Helper()

	for _, persisted := range []bool{false, true} {
		for _, payload := range benchPayloads {
			for _, workers := range benchConcurrency {
				if tooSlowToGate(payload.size) {
					continue
				}

				name := fmt.Sprintf("payload=%s/concurrency=%d", payload.name, workers)
				if persisted {
					name = "persist=on/" + name
				}

				var engine func(*testing.B, *ses.Provider) *persist.Engine
				if persisted {
					engine = persistedEngine
				}

				b.Run(name, func(b *testing.B) {
					sendCell(b, engine, payload.size, workers, body)
				})
			}
		}
	}
}

// persistedEngine is a real engine for p whose save is an hour away, so a
// persisted row measures what a send adds by marking SES dirty, not the save
// itself.
func persistedEngine(b *testing.B, p *ses.Provider) *persist.Engine {
	b.Helper()

	engine := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: b.TempDir(), Frequency: time.Hour,
		MountDetector: func(string) bool { return false },
	})
	engine.Register(sesName, p.Registration().Persist)
	b.Cleanup(func() { require.NoError(b, engine.Close(context.Background())) })

	return engine
}

// sendCell runs one cell of sendMatrix, with SES persisted through what
// engine makes, or not persisted when engine is nil.
func sendCell(
	b *testing.B, engine func(*testing.B, *ses.Provider) *persist.Engine, size, workers int,
	body func(payload string) []byte,
) {
	b.Helper()

	p := ses.New()

	var eng gateway.Dirtier
	if engine != nil {
		eng = engine(b, p)
	}

	g, err := gateway.New(func() gateway.Settings { return gateway.Settings{Listen: []string{listenAny}} },
		[]service.Registration{p.Registration()}, nil, eng)
	require.NoError(b, err)

	h := g.Handler()
	require.NoError(b, send(h, newSink(), form("Action", "VerifyEmailIdentity", "EmailAddress", sender)))

	call := body(strings.Repeat("x", size))
	sinks := make([]*sink, workers)

	for worker := range workers {
		sinks[worker] = newSink()
	}

	b.SetBytes(int64(size * workers))
	b.ReportAllocs()

	i := 0

	for b.Loop() {
		err := fanOut(workers, func(worker int) error { return send(h, sinks[worker], call) })
		require.NoError(b, err)

		if i++; i%clearEvery == 0 {
			b.StopTimer()
			p.ClearMailbox()
			b.StartTimer()
		}
	}

	p.ClearMailbox()
}

func BenchmarkSendEmail(b *testing.B) {
	sendMatrix(b, func(payload string) []byte {
		return form("Action", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
			"Message.Subject.Data", "bench", "Message.Body.Text.Data", payload)
	})
}

func BenchmarkSendRawEmail(b *testing.B) {
	sendMatrix(b, func(payload string) []byte {
		raw := "From: " + sender + "\r\nTo: " + recipient + "\r\nSubject: bench\r\n\r\n" + payload

		return form("Action", "SendRawEmail", "RawMessage.Data", base64.StdEncoding.EncodeToString([]byte(raw)))
	})
}
