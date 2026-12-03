package ses_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/stretchr/testify/require"
)

// The SES send matrix (docs/standards.md, "Benchmarks"): SendEmail,
// SendRawEmail and SendTemplatedEmail through the real gateway handler, with no
// network between, and a send whose configuration set publishes its events to
// SNS. Sub-benchmark names carry the axes, for example
//
//	BenchmarkSendEmail/persist=on/payload=64KiB/concurrency=16
//
// At concurrency 16 one iteration is 16 simultaneous sends, so ns/op is per
// sixteen. A send counts in the quota and so marks SES dirty: the persist=on
// rows count what that adds. Each send also keeps its message in the mailbox,
// which the benchmark empties outside the timer once it holds clearBytes of
// payload or clearEvery iterations, so a cell measures a send and not a mailbox
// that grows with b.N.

const (
	benchEndpoint = "http://localhost:4566/"
	sesName       = "ses"
	snsName       = "sns"

	// clearBytes and clearEvery bound what the mailbox holds between clears:
	// it is emptied once it holds clearBytes of payload or after clearEvery
	// iterations, whichever comes first.
	clearBytes = 64 << 20
	clearEvery = 256
)

// authFor is the SigV4 header of a call signed for service, which the gateway
// routes on and nobody checks.
func authFor(svc string) string {
	return "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/" + svc + "/aws4_request, " +
		"SignedHeaders=host, Signature=x"
}

type payloadCell struct {
	name string
	size int
}

var (
	benchConcurrency = []int{1, 16, 64}
	// benchPayloads are a small body, 64 KiB, and the largest message SES
	// takes: 10 MB after base64, which is 7 MiB of raw message.
	benchPayloads = []payloadCell{{"256B", 256}, {"64KiB", 64 << 10}, {"max", 7 << 20}}
	// templatePayloads are the TemplateData of a templated send: small, 64
	// KiB, and its largest, 262,144 bytes (botocore's TemplateData max).
	templatePayloads = []payloadCell{{"256B", 256}, {"64KiB", 64 << 10}, {"max", 262144}}
	// eventPayloads are the bodies of a send with an event destination. The
	// events carry the message's headers, not its body, so the body's size is
	// the plain send's axis and one payload stands for it here.
	eventPayloads = benchPayloads[:1]
)

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// send serves one SES query call and fails on any answer but 200.
func send(h http.Handler, w *sink, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	req.Header = http.Header{
		"Authorization": {authFor(sesName)},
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

// setup makes one query call of svc before the clock starts and returns
// its answer.
func setup(b *testing.B, h http.Handler, svc string, body []byte) string {
	b.Helper()

	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	req.Header.Set("Authorization", authFor(svc))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(b, http.StatusOK, w.Code, w.Body.String())

	return w.Body.String()
}

func form(params ...string) []byte {
	v := url.Values{paramVersion: {"2010-12-01"}}
	for i := 0; i+1 < len(params); i += 2 {
		v.Set(params[i], params[i+1])
	}

	return []byte(v.Encode())
}

// fanOut runs fn once on each of clients goroutines and returns the first error.
func fanOut(clients int, fn func(client int) error) error {
	errs := make([]error, clients)

	var wg sync.WaitGroup

	for client := range clients {
		wg.Go(func() { errs[client] = fn(client) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// benchStack is SES behind the real gateway, with SNS beside it when a cell
// publishes events.
type benchStack struct {
	handler http.Handler
	ses     *ses.Provider
}

// stackOpts says what a benchStack holds beside SES.
type stackOpts struct {
	// persisted wires SES to an engine whose save is an hour away, so a
	// persisted row measures what a call adds by marking SES dirty and not
	// the save itself.
	persisted bool
	// withSNS serves SNS beside SES, bound through the gateway.
	withSNS bool
}

// newBenchStack builds SES with what opts holds. The sender is verified.
func newBenchStack(b *testing.B, opts stackOpts) *benchStack {
	b.Helper()

	p := ses.New()
	regs := []service.Registration{p.Registration()}

	var (
		eng    gateway.Dirtier
		topics *sns.Provider
		mount  func(chi.Router)
	)

	if opts.persisted {
		eng = persistedEngine(b, p)
	}

	if opts.withSNS {
		topics = sns.New(nil, nil)
		regs = append(regs, topics.Registration())
		mount = topics.MountProtocol

		b.Cleanup(func() { topics.Close(context.WithoutCancel(b.Context())) })
	}

	g, err := gateway.New(func() gateway.Settings { return gateway.Settings{Listen: []string{listenAny}} },
		regs, mount, eng)
	require.NoError(b, err)

	p.Registration().Bind(g.InternalHandler())

	if topics != nil {
		topics.Bind(g.InternalHandler())
	}

	s := &benchStack{handler: g.Handler(), ses: p}
	setup(b, s.handler, sesName, form("Action", "VerifyEmailIdentity", "EmailAddress", sender))

	return s
}

// persistedEngine is a real engine for p whose save is an hour away.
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

// sendBench is one send benchmark: its payloads, whether it needs SNS, what it
// makes before the clock, and the call it times.
type sendBench struct {
	payloads []payloadCell
	// tooSlow names the cells left out of the matrix because one operation is
	// over the 8 ms budget (docs/standards.md); nil keeps every cell.
	tooSlow func(size, clients int) bool
	withSNS bool
	prepare func(b *testing.B, s *benchStack)
	body    func(payload string) []byte
}

// run runs the call at every payload, concurrency and persistence.
func (sb sendBench) run(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, payload := range sb.payloads {
			for _, clients := range benchConcurrency {
				if sb.tooSlow != nil && sb.tooSlow(payload.size, clients) {
					continue
				}

				name := fmt.Sprintf("payload=%s/concurrency=%d", payload.name, clients)
				if persisted {
					name = "persist=on/" + name
				}

				b.Run(name, func(b *testing.B) {
					sb.cell(b, stackOpts{persisted: persisted, withSNS: sb.withSNS}, payload.size, clients)
				})
			}
		}
	}
}

// cell runs one cell of run.
func (sb sendBench) cell(b *testing.B, opts stackOpts, size, clients int) {
	s := newBenchStack(b, opts)
	if sb.prepare != nil {
		sb.prepare(b, s)
	}

	call := sb.body(strings.Repeat("x", size))
	sinks := make([]*sink, clients)

	for client := range clients {
		sinks[client] = newSink()
	}

	b.SetBytes(int64(size * clients))
	b.ReportAllocs()

	held, iterations := 0, 0

	for b.Loop() {
		err := fanOut(clients, func(client int) error { return send(s.handler, sinks[client], call) })
		require.NoError(b, err)

		held += size * clients
		if iterations++; held >= clearBytes || iterations%clearEvery == 0 {
			b.StopTimer()
			s.ses.ClearMailbox()
			b.StartTimer()

			held = 0
		}
	}

	s.ses.ClearMailbox()
}

// maxPayloadTooSlow leaves the 7 MiB message out at every concurrency. In a
// 4-CPU Linux container (docs/standards.md's pre-check) its slowest of three
// runs at 500 ms was 10.4 to 10.7 ms for SendEmail at concurrency 1, 49 to 195
// ms at 16 and 64, and 33 to 583 ms for SendRawEmail. 64 KiB covers the
// payload axis.
func maxPayloadTooSlow(size, _ int) bool { return size > 64<<10 }

func BenchmarkSendEmail(b *testing.B) {
	sendBench{payloads: benchPayloads, tooSlow: maxPayloadTooSlow, body: func(payload string) []byte {
		return form("Action", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
			"Message.Subject.Data", "bench", "Message.Body.Text.Data", payload)
	}}.run(b)
}

// BenchmarkSendRawEmail leaves out the 7 MiB message (maxPayloadTooSlow) and
// 64 KiB at concurrency 64, whose slowest run in the same container was 7.96
// ms persisted and 9.66 ms not: 64 KiB at concurrency 16 (2.0 ms) covers it.
func BenchmarkSendRawEmail(b *testing.B) {
	tooSlow := func(size, clients int) bool { return maxPayloadTooSlow(size, clients) || clients > 16 && size > 256 }

	sendBench{payloads: benchPayloads, tooSlow: tooSlow, body: func(payload string) []byte {
		raw := "From: " + sender + "\r\nTo: " + recipient + "\r\nSubject: bench\r\n\r\n" + payload

		return form("Action", "SendRawEmail", "RawMessage.Data", base64.StdEncoding.EncodeToString([]byte(raw)))
	}}.run(b)
}

// BenchmarkSendTemplatedEmail sends a template with TemplateData of the
// payload's size, which SES keeps unrendered, as moto does. The largest
// TemplateData at concurrency 64 is left out: its slowest run in the 4-CPU
// container was 23.4 to 25.9 ms; at concurrency 16 it was 5.2 ms.
func BenchmarkSendTemplatedEmail(b *testing.B) {
	sendBench{
		payloads: templatePayloads,
		tooSlow:  func(size, clients int) bool { return clients > 16 && size > 64<<10 },
		prepare: func(b *testing.B, s *benchStack) {
			b.Helper()
			setup(b, s.handler, sesName, form("Action", "CreateTemplate", "Template.TemplateName", "bench",
				"Template.SubjectPart", "Hi {{v}}", "Template.TextPart", "{{v}}"))
		},
		body: func(payload string) []byte {
			// The data is a json object of exactly the payload's size.
			data := `{"v":"` + payload[:len(payload)-len(`{"v":""}`)] + `"}`

			return form("Action", "SendTemplatedEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
				"Template", "bench", "TemplateData", data)
		},
	}.run(b)
}

// BenchmarkSendEmailEventDestination sends through a configuration set whose
// event destination matches send and delivery, so each send publishes two
// events to an SNS topic through the gateway before it answers. The topic has
// no subscriber: SNS's delivery is its own benchmarks'.
func BenchmarkSendEmailEventDestination(b *testing.B) {
	sendBench{
		payloads: eventPayloads,
		withSNS:  true,
		prepare: func(b *testing.B, s *benchStack) {
			b.Helper()

			created := setup(b, s.handler, snsName, []byte(url.Values{
				"Action": {"CreateTopic"}, paramVersion: {"2010-03-31"}, "Name": {"bench-events"},
			}.Encode()))
			_, rest, _ := strings.Cut(created, "<TopicArn>")
			topic, _, _ := strings.Cut(rest, "</TopicArn>")
			require.NotEmpty(b, topic, created)

			setup(b, s.handler, sesName, form("Action", "CreateConfigurationSet", "ConfigurationSet.Name", "bench"))
			setup(b, s.handler, sesName, form("Action", "CreateConfigurationSetEventDestination",
				"ConfigurationSetName", "bench", "EventDestination.Name", "d", "EventDestination.Enabled", "true",
				"EventDestination.MatchingEventTypes.member.1", "send",
				"EventDestination.MatchingEventTypes.member.2", "delivery",
				"EventDestination.SNSDestination.TopicARN", topic))
		},
		body: func(payload string) []byte {
			return form("Action", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
				"Message.Subject.Data", "bench", "Message.Body.Text.Data", payload, "ConfigurationSetName", "bench")
		},
	}.run(b)
}

// mailboxSizes are the messages a mailbox listing runs at.
var mailboxSizes = []int{10, 1_000}

// BenchmarkMailboxList is a GET of /_aws/ses, the whole mailbox, holding
// messages=N SendEmail messages of 256 B. It changes nothing, so it has no
// persistence row. Its concurrency ladder stops at 16, as the other read
// matrices do, and 1,000 messages at 16 is left out: that cell's slowest run
// in the 4-CPU container was 30.7 ms, where 1,000 at concurrency 1 was 1.5 ms
// and 10 at 16 was 0.35 ms.
//
//	BenchmarkMailboxList/messages=1000/concurrency=1
func BenchmarkMailboxList(b *testing.B) {
	for _, messages := range mailboxSizes {
		for _, clients := range benchConcurrency[:2] {
			if messages > 10 && clients > 1 {
				continue
			}

			b.Run(fmt.Sprintf("messages=%d/concurrency=%d", messages, clients), func(b *testing.B) {
				s := newBenchStack(b, stackOpts{})
				call := form("Action", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
					"Message.Subject.Data", "bench", "Message.Body.Text.Data", strings.Repeat("x", 256))

				for range messages {
					setup(b, s.handler, sesName, call)
				}

				b.ReportAllocs()

				for b.Loop() {
					err := fanOut(clients, func(int) error { return listMailbox(b.Context(), s.handler) })
					require.NoError(b, err)
				}
			})
		}
	}
}

// listMailbox serves one GET of the mailbox and fails on any answer but 200.
func listMailbox(ctx context.Context, h http.Handler) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, benchEndpoint+"_aws/ses", http.NoBody)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	w := newSink()
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		return fmt.Errorf("answered %d", w.status)
	}

	return nil
}

// snapshotKinds are the kinds a snapshot and a restore run over: each fills a
// region with count of one kind.
var snapshotKinds = []struct {
	name string
	call func(i int) []byte
}{
	{"identities", func(i int) []byte {
		return form("Action", "VerifyEmailIdentity", "EmailAddress", "bench-"+strconv.Itoa(i)+"@example.com")
	}},
	{"templates", func(i int) []byte {
		return form("Action", "CreateTemplate", "Template.TemplateName", "bench-"+strconv.Itoa(i),
			"Template.SubjectPart", "Hi {{name}}", "Template.TextPart", strings.Repeat("t", 64),
			"Template.HtmlPart", "<p>"+strings.Repeat("h", 64)+"</p>")
	}},
	{"configsets", func(i int) []byte {
		return form("Action", "CreateConfigurationSet", "ConfigurationSet.Name", "bench-"+strconv.Itoa(i))
	}},
}

// snapshotSizes are the counts of each kind a snapshot and a restore run at.
var snapshotSizes = []int{10, 1_000}

// filled is a provider holding count of the kind's call, made through the
// gateway.
func filled(b *testing.B, call func(i int) []byte, count int) *ses.Provider {
	b.Helper()

	s := newBenchStack(b, stackOpts{})
	for i := range count {
		setup(b, s.handler, sesName, call(i))
	}

	return s.ses
}

// BenchmarkSnapshot writes a region holding count identities, templates or
// configuration sets.
//
//	BenchmarkSnapshot/kind=templates/count=1000
func BenchmarkSnapshot(b *testing.B) {
	for _, kind := range snapshotKinds {
		for _, count := range snapshotSizes {
			b.Run("kind="+kind.name+"/count="+strconv.Itoa(count), func(b *testing.B) {
				p := filled(b, kind.call, count)

				var size bytes.Buffer
				require.NoError(b, p.Snapshot(&size))
				b.SetBytes(int64(size.Len()))
				b.ReportAllocs()

				for b.Loop() {
					var out bytes.Buffer
					require.NoError(b, p.Snapshot(&out))
				}
			})
		}
	}
}

// BenchmarkRestore reads back what BenchmarkSnapshot writes.
func BenchmarkRestore(b *testing.B) {
	for _, kind := range snapshotKinds {
		for _, count := range snapshotSizes {
			b.Run("kind="+kind.name+"/count="+strconv.Itoa(count), func(b *testing.B) {
				var saved bytes.Buffer
				require.NoError(b, filled(b, kind.call, count).Snapshot(&saved))

				p := ses.New()

				b.SetBytes(int64(saved.Len()))
				b.ReportAllocs()

				for b.Loop() {
					require.NoError(b, p.Restore(bytes.NewReader(saved.Bytes())))
				}
			})
		}
	}
}
