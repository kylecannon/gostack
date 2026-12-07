package protocol_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol"
)

// BenchmarkReadRequestRaised reads a body past MaxBody (256 KiB here) whose
// cap is raised (RaiseBody), as Lambda's CreateFunction and UpdateFunctionCode
// do, on a metered request: each call reserves its claim on the heap, is
// charged to the raised bound, and gives both back. The body states its
// length or states none (gzip), at 1 MiB and 4 MiB under a 4 MiB raised cap.
// On an M1 Max at load average 6, the slowest of three runs at
// -benchtime=500ms took 0.22 ms at 1 MiB stated, 0.23 ms unstated, and 0.49 ms
// at 4 MiB either way, so no cell is left out; the gate's runners decide.
func BenchmarkReadRequestRaised(b *testing.B) {
	const maxBody, raised = 256 << 10, 4 << 20

	protocol.SetMaxBody(maxBody)
	protocol.SetRaisedBody(raised)
	protocol.SetInFlight(protocol.DefaultInFlight)
	b.Cleanup(func() {
		protocol.SetInFlight(0)
		protocol.SetRaisedBody(0)
		protocol.SetMaxBody(protocol.DefaultMaxBody)
	})

	for _, size := range []int{1 << 20, 4 << 20} {
		body := bytes.Repeat([]byte("x"), size)

		for _, stated := range []bool{true, false} {
			name := "payload=" + payloadName(size) + "/length=unstated"
			if stated {
				name = "payload=" + payloadName(size) + "/length=stated"
			}

			b.Run(name, func(b *testing.B) {
				b.SetBytes(int64(size))
				b.ReportAllocs()

				length := int64(-1)
				if stated {
					length = int64(size)
				}

				for b.Loop() {
					readRaised(b, body, length, raised)
				}
			})
		}
	}
}

// readRaised reads body, which states length (-1: none), as one metered
// request raised to limit, and releases what it holds.
func readRaised(b *testing.B, body []byte, length, limit int64) {
	b.Helper()

	c := new(protocol.Charge)
	ctx := protocol.WithCharge(context.Background(), c)
	m := protocol.NewBodyMeter(ctx, io.NopCloser(bytes.NewReader(body)), length)
	c.Meter(m)

	defer c.Release()

	err := protocol.RaiseBody(ctx, limit)
	if err != nil {
		b.Fatal(err)
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", http.NoBody)
	if err != nil {
		b.Fatal(err)
	}

	r.Body, r.ContentLength = m, length

	got, err := protocol.ReadRequest(r)
	if err != nil || len(got) != len(body) {
		b.Fatal("short read", len(got), err)
	}
}
