package protocol

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadlineWriter is a response writer whose connection's read deadline is set
// through set, as http.ResponseController finds it.
type deadlineWriter struct {
	http.ResponseWriter

	set func(time.Time) error
}

func (w deadlineWriter) SetReadDeadline(t time.Time) error { return w.set(t) }

// Test_Meters: a body over FreeBody or of unknown length is metered always; a
// shorter one that is not empty only while the in-flight bound and the idle
// timeout are both on; an empty one never.
func Test_Meters(t *testing.T) {
	t.Cleanup(func() {
		SetInFlight(0)
		SetBodyIdle(DefaultBodyIdle)
	})

	for _, tc := range []struct {
		name  string
		bound int64
		idle  time.Duration
		small bool
	}{
		{name: "bound and idle on", bound: DefaultInFlight, idle: DefaultBodyIdle, small: true},
		{name: "idle off", bound: DefaultInFlight, idle: 0},
		{name: "bound off", bound: 0, idle: DefaultBodyIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetInFlight(tc.bound)
			SetBodyIdle(tc.idle)

			assert.True(t, Meters(-1), "unknown length")
			assert.True(t, Meters(FreeBody+1), "over FreeBody")
			assert.False(t, Meters(0), "empty")
			assert.Equal(t, tc.small, Meters(1), "one byte")
			assert.Equal(t, tc.small, Meters(FreeBody), "FreeBody")
		})
	}
}

func withBound(t *testing.T, bound int64, wait time.Duration) {
	t.Helper()

	SetInFlight(bound)
	SetBodyWait(wait)
	t.Cleanup(func() {
		SetInFlight(0)
		SetBodyWait(DefaultBodyWait)
	})
}

// streamBody is a metered body of size bytes that states length (-1: none), on
// a request Charge, not armed: a stream.
func streamBody(t *testing.T, size int, length int64) (*BodyMeter, context.Context) {
	t.Helper()

	c := new(Charge)
	ctx := WithCharge(t.Context(), c)
	m := NewBodyMeter(ctx, io.NopCloser(bytes.NewReader(make([]byte, size))), length)
	require.NotNil(t, m)
	c.Meter(m)

	return m, ctx
}

// meteredBody is streamBody armed through its context, as ReadRequest and
// rest.CapBody arm it.
func meteredBody(t *testing.T, size int, length int64) (*BodyMeter, context.Context) {
	t.Helper()

	m, ctx := streamBody(t, size, length)
	ArmBody(ctx)

	return m, ctx
}

// Test_BodyMeter_ChargesOnlyWhenArmed: a body read without arming (a stream)
// holds nothing; one read by ReadBody holds about what it read until Release
// or ReleaseBody, and an empty pool after.
func Test_BodyMeter_ChargesOnlyWhenArmed(t *testing.T) {
	withBound(t, DefaultInFlight, time.Second)

	stream, _ := streamBody(t, 4<<20, -1)
	_, err := io.Copy(io.Discard, stream)
	require.NoError(t, err)

	_, held := InFlight()
	assert.Zero(t, held, "a stream is never charged")

	buffered, ctx := meteredBody(t, 4<<20, -1)
	body, err := ReadBody(buffered, -1)
	require.NoError(t, err)
	require.Len(t, body, 4<<20)

	_, held = InFlight()
	assert.Equal(t, int64(4<<20+8<<20), held,
		"what it read, and the decode room a body that states that length is admitted with")

	ReleaseBody(ctx)

	_, held = InFlight()
	assert.Zero(t, held, "ReleaseBody gives back what the body held")

	buffered.Release()

	_, held = InFlight()
	assert.Zero(t, held, "a second release gives back nothing")
}

// Test_BodyMeter_WaitsThenThrottles: a body that finds no room waits for one
// that holds it, and fails with ErrBusy when none comes within the wait.
func Test_BodyMeter_WaitsThenThrottles(t *testing.T) {
	SetMaxBody(DefaultMaxBody)
	withBound(t, 1, 200*time.Millisecond) // raised to two bodies at the cap

	bound, _ := InFlight()
	require.Equal(t, 2*(DefaultMaxBody+1), bound, "the bound has room for a body and its decoding")

	// A body at the cap of unknown length holds the bound with its decode
	// room.
	first, firstCtx := meteredBody(t, int(DefaultMaxBody), -1)
	_, err := ReadBody(first, -1)
	require.NoError(t, err)

	second, _ := meteredBody(t, 1<<20, -1)
	_, err = ReadBody(second, -1)
	require.ErrorIs(t, err, ErrBusy, "no room within the wait")

	waiting, waitingCtx := meteredBody(t, 1<<20, -1)
	done := make(chan error, 1)

	go func() {
		_, readErr := ReadBody(waiting, -1)
		done <- readErr
	}()

	time.Sleep(20 * time.Millisecond)
	ReleaseBody(firstCtx)

	require.NoError(t, <-done, "room that comes within the wait admits the body")
	ReleaseBody(waitingCtx)

	_, held := InFlight()
	assert.Zero(t, held)
}

// Test_BodyMeter_StatedLengthAtOnce: a body that states its length is charged
// all of it the first time it reads past FreeBody, with the room its decoding
// is planned to hold, and holds nothing before: one that waits for room holds
// nothing while it waits, and decoding an ordinary body takes nothing more, so
// bodies admitted never wait on each other to grow or to decode.
func Test_BodyMeter_StatedLengthAtOnce(t *testing.T) {
	SetMaxBody(DefaultMaxBody)
	withBound(t, 1, 100*time.Millisecond)

	const (
		size = 4 << 20
		// room is TextDecode times the body, and FreeBody for its structure,
		// past FreeDecode, in whole steps.
		room = 8 << 20
	)

	m, ctx := meteredBody(t, size, size)
	buf := make([]byte, FreeBody)

	_, err := io.ReadFull(m, buf)
	require.NoError(t, err)

	_, held := InFlight()
	assert.Zero(t, held, "nothing is charged up to FreeBody")

	_, err = io.ReadFull(m, buf[:1])
	require.NoError(t, err)

	_, held = InFlight()
	assert.Equal(t, int64(size+room), held, "the stated length and the decode room are charged at once")

	_, err = io.Copy(io.Discard, m)
	require.NoError(t, err)

	covered, err := ChargeOf(ctx).HoldDecode(TextDecode * size)
	require.NoError(t, err)
	assert.Equal(t, int64(FreeDecode+room), covered, "decoding what was planned is covered")

	_, held = InFlight()
	assert.Equal(t, int64(size+room), held, "and never grows")

	ChargeOf(ctx).ReleaseDecode()

	_, held = InFlight()
	assert.Equal(t, int64(size), held, "the decode room is given back with the decoding")

	// The rest of the bound is taken, so the next body waits holding nothing
	// and gives up holding nothing.
	bound, held := InFlight()
	pool := inFlight.Load()
	require.NoError(t, pool.acquire(t.Context(), bound-held-int64(size), &pool.starting))

	defer pool.release(bound - held - int64(size))

	bound, held = InFlight()
	late, _ := meteredBody(t, int(bound-held)+1, bound-held+1)
	_, err = ReadBody(late, -1)
	require.ErrorIs(t, err, ErrBusy)

	_, after := InFlight()
	assert.Equal(t, held, after, "a body refused all at once held nothing")

	m.Release()
}

// Test_BodyMeter_DecodeRoomByReader: the room a body is admitted with follows
// the reader that arms it, and a lone body at the cap fits the least bound with
// its room; a body that stops arriving gives its room back with its bytes.
func Test_BodyMeter_DecodeRoomByReader(t *testing.T) {
	SetMaxBody(DefaultMaxBody)
	withBound(t, 1, 100*time.Millisecond)

	bound, _ := InFlight()

	whole, ctx := meteredBody(t, int(DefaultMaxBody), DefaultMaxBody)
	_, err := ReadBody(whole, DefaultMaxBody)
	require.NoError(t, err, "a lone body at the cap fits with its decode room")

	_, held := InFlight()
	assert.Equal(t, DefaultMaxBody+bound-(DefaultMaxBody+1), held,
		"its room stops at the bound less one body's share")

	ReleaseBody(ctx)

	const size = 4 << 20

	form, formCtx := streamBody(t, size, size)
	armBodyFor(formCtx, FormDecode)
	_, err = ReadBody(form, size)
	require.NoError(t, err)

	_, held = InFlight()
	assert.Equal(t, int64(size), held, "a form plans no decode room")

	ReleaseBody(formCtx)

	SetBodyIdle(time.Minute)
	t.Cleanup(func() { SetBodyIdle(DefaultBodyIdle) })

	stalled, stalledCtx := streamBody(t, 0, size)
	stalled.body = io.NopCloser(io.MultiReader(bytes.NewReader(make([]byte, 2*FreeBody)),
		iotest.ErrReader(os.ErrDeadlineExceeded)))
	stalled.IdleBy(deadlineWriter{set: func(time.Time) error { return nil }})
	ArmBody(stalledCtx)

	_, err = ReadBody(stalled, size)
	require.ErrorIs(t, err, ErrBodyIdle)

	_, held = InFlight()
	assert.Zero(t, held, "a body that stopped arriving gives back its bytes and its decode room")
}

// Test_BodyMeter_UnknownLengthKeepsWhatItRead: a body of unknown length a few
// bytes past a doubling step is charged twice what it read while it is read,
// as ReadBody's buffers are, and only what it read once it ends.
func Test_BodyMeter_UnknownLengthKeepsWhatItRead(t *testing.T) {
	SetMaxBody(DefaultMaxBody)
	withBound(t, 1, 100*time.Millisecond)

	const size = 1<<20 + 72

	m, ctx := meteredBody(t, size, -1)
	body, err := ReadBody(m, -1)
	require.NoError(t, err)
	require.Len(t, body, size)

	_, held := InFlight()
	assert.Equal(t, int64(size+2<<20), held,
		"the body holds what it read and the decode room planned for that, not the share it was admitted with")

	ReleaseBody(ctx)

	_, held = InFlight()
	assert.Zero(t, held)
}

// Test_BodyMeter_IdleDeadlineStaysPast: a body whose client stopped sending
// fails with ErrBodyIdle, and its meter leaves the passed read deadline in
// place, so the server's read of what is left of the body fails at once and
// the answer is sent; a body read to its end clears its deadline.
func Test_BodyMeter_IdleDeadlineStaysPast(t *testing.T) {
	withBound(t, DefaultInFlight, time.Second)
	SetBodyIdle(time.Minute)
	t.Cleanup(func() { SetBodyIdle(DefaultBodyIdle) })

	var cleared int

	set := func(d time.Time) error {
		if d.IsZero() {
			cleared++
		}

		return nil
	}

	c := new(Charge)
	ctx := WithCharge(t.Context(), c)
	stalled := NewBodyMeter(ctx, io.NopCloser(iotest.ErrReader(os.ErrDeadlineExceeded)), 1<<20)
	c.Meter(stalled)
	stalled.IdleBy(deadlineWriter{set: set})
	ArmBody(ctx)

	_, err := stalled.Read(make([]byte, 16))
	require.ErrorIs(t, err, ErrBodyIdle)

	c.Release()
	assert.Zero(t, cleared, "the passed deadline is left in place")

	whole, wholeCtx := streamBody(t, 1<<20, 1<<20)
	whole.IdleBy(deadlineWriter{set: set})
	ArmBody(wholeCtx)

	_, err = ReadBody(whole, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, 1, cleared, "a body read to its end clears its deadline")

	whole.Release()
}

// Test_BodyMeter_YieldDeadlineClearsItsOwn is SQ-549: a meter that gives up the
// read deadline while its body is still being read clears the deadline it set,
// which is still ahead, rather than leave it for a later read to meet; a
// deadline it left in the past stays past.
func Test_BodyMeter_YieldDeadlineClearsItsOwn(t *testing.T) {
	withBound(t, DefaultInFlight, time.Second)
	SetBodyIdle(time.Minute)
	t.Cleanup(func() { SetBodyIdle(DefaultBodyIdle) })

	var last time.Time

	set := func(d time.Time) error {
		last = d

		return nil
	}

	reading, ctx := streamBody(t, 1<<20, 1<<20)
	reading.IdleBy(deadlineWriter{set: set})
	ArmBody(ctx)

	_, err := reading.Read(make([]byte, 16))
	require.NoError(t, err)
	require.False(t, last.IsZero(), "the read sets a deadline ahead")

	reading.YieldDeadline()
	assert.True(t, last.IsZero(), "the deadline ahead is cleared")

	reading.Release()

	c := new(Charge)
	stalledCtx := WithCharge(t.Context(), c)
	stalled := NewBodyMeter(stalledCtx, io.NopCloser(iotest.ErrReader(os.ErrDeadlineExceeded)), 1<<20)
	c.Meter(stalled)
	stalled.IdleBy(deadlineWriter{set: set})
	ArmBody(stalledCtx)

	_, err = stalled.Read(make([]byte, 16))
	require.ErrorIs(t, err, ErrBodyIdle)

	stalled.YieldDeadline()
	assert.False(t, last.IsZero(), "the passed deadline is left in place")

	c.Release()
}

// Test_BodyPool_GrowingFirst: a body that already holds part of the pool is let
// in before one that holds none, so bodies part way through finish.
func Test_BodyPool_GrowingFirst(t *testing.T) {
	SetBodyWait(time.Second)
	t.Cleanup(func() { SetBodyWait(DefaultBodyWait) })

	pool := &bodyPool{capacity: 10}
	require.NoError(t, pool.acquire(t.Context(), 10, &pool.starting))

	order := make(chan string, 2)

	go func() {
		assert.NoError(t, pool.acquire(context.Background(), 5, &pool.starting))
		order <- "starting"
	}()

	for !queued(pool, &pool.starting) {
		runtime.Gosched()
	}

	go func() {
		assert.NoError(t, pool.acquire(context.Background(), 5, &pool.growing))
		order <- "growing"
	}()

	for !queued(pool, &pool.growing) {
		runtime.Gosched()
	}

	pool.release(5)
	assert.Equal(t, "growing", <-order)

	pool.release(5)
	assert.Equal(t, "starting", <-order)
}

func queued(pool *bodyPool, queue *[]*bodyWaiter) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()

	return len(*queue) > 0
}

// Test_ReadBody_StatedLengthIsOneBuffer: a body that states a length under
// wholeBody is read into one buffer of its length and one byte, never copied at
// its end; one that states wholeBody is read by arrival and copied once.
func Test_ReadBody_StatedLengthIsOneBuffer(t *testing.T) {
	for _, tt := range []struct {
		size    int
		wantCap int
	}{
		{size: FreeBody + 1500, wantCap: FreeBody + 1500 + endRoom},
		{size: wholeBody - 1, wantCap: wholeBody},
		{size: wholeBody, wantCap: wholeBody},
	} {
		want := bytes.Repeat([]byte("y"), tt.size)

		body, err := ReadBody(bytes.NewReader(want), int64(tt.size))
		require.NoError(t, err)
		assert.Equal(t, want, body)
		assert.Equal(t, tt.wantCap, cap(body), "size %d", tt.size)
	}
}

// Test_ReadBody_HoldsWholeBodyForAStatedLengthItNeverGets: a client that
// states the largest length read into one buffer and sends nothing holds
// wholeBody, and one that states wholeBody holds FreeBody.
func Test_ReadBody_HoldsWholeBodyForAStatedLengthItNeverGets(t *testing.T) {
	for _, tt := range []struct {
		stated int64
		most   uint64
	}{
		{stated: wholeBody - 1, most: wholeBody + 1024},
		{stated: wholeBody, most: FreeBody + 1024},
	} {
		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		body, err := ReadBody(bytes.NewReader(nil), tt.stated)

		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		assert.Empty(t, body)
		assert.LessOrEqual(t, after.TotalAlloc-before.TotalAlloc, tt.most, "stated %d", tt.stated)
	}
}

// Test_ReadBody_TheLargestStatedLengthWithNoCap: with no cap a stated length
// is not turned to -1, and the largest int64 reads by arrival without
// wrapping.
func Test_ReadBody_TheLargestStatedLengthWithNoCap(t *testing.T) {
	SetMaxBody(0)
	t.Cleanup(func() { SetMaxBody(DefaultMaxBody) })

	body, err := ReadBody(bytes.NewReader([]byte("{}")), math.MaxInt64)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(body))
}

// Test_ReadBody_SizesByArrival: a body that states the cap and sends one byte
// allocates its first buffer, not the cap.
func Test_ReadBody_SizesByArrival(t *testing.T) {
	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	body, err := ReadBody(bytes.NewReader([]byte("{")), DefaultMaxBody)

	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	assert.Equal(t, "{", string(body))
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2*FreeBody))
}

// Test_ReadBody_ReadsEveryShape: a body of any size arrives whole, whatever
// length it states and however its reader hands it over, a body over the cap
// reads one byte past it, and an honest body allocates about twice its length.
func Test_ReadBody_ReadsEveryShape(t *testing.T) {
	SetMaxBody(4 << 20)
	t.Cleanup(func() { SetMaxBody(DefaultMaxBody) })

	sizes := []int{0, 1, FreeBody - 1, FreeBody, FreeBody + 1, 3*FreeBody + 7, 1 << 20, 4 << 20, 4<<20 + 1, 5 << 20}
	stated := map[string]func(n int) int64{
		"honest":      func(n int) int64 { return int64(n) },
		"unstated":    func(int) int64 { return -1 },
		"states less": func(n int) int64 { return int64(n / 2) },
		"states more": func(n int) int64 { return int64(2*n + 1) },
	}
	readers := map[string]func(io.Reader) io.Reader{
		"whole":    func(r io.Reader) io.Reader { return r },
		"one byte": iotest.OneByteReader,
		"half":     iotest.HalfReader,
	}

	for _, size := range sizes {
		want := make([]byte, size)
		for i := range want {
			want[i] = byte(i * 7)
		}

		for sname, length := range stated {
			for rname, wrap := range readers {
				if rname == "one byte" && size > 1<<20 {
					continue // the same paths as at 1 MiB, much slower
				}

				t.Run(fmt.Sprintf("%d/%s/%s", size, sname, rname), func(t *testing.T) {
					got, err := ReadBody(wrap(bytes.NewReader(want)), length(size))
					require.NoError(t, err)

					text, err := ReadBodyText(wrap(bytes.NewReader(want)), length(size))
					require.NoError(t, err)
					assert.Equal(t, string(got), text, "ReadBodyText reads what ReadBody does")

					if OverBody(size) {
						assert.Len(t, got, 4<<20+1, "a body over the cap reads one byte past it")
						assert.True(t, OverBody(len(got)))

						return
					}

					assert.Equal(t, want, got)
				})
			}
		}
	}

	t.Run("an honest body allocates about twice its length", func(t *testing.T) {
		body := make([]byte, 3<<20)

		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		got, err := ReadBody(bytes.NewReader(body), int64(len(body)))

		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		require.Len(t, got, len(body))
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2*len(body)+2*FreeBody))
	})

	t.Run("the text of an honest body costs no copy past ReadBody's", func(t *testing.T) {
		body := make([]byte, 3<<20)

		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		got, err := ReadBodyText(bytes.NewReader(body), int64(len(body)))

		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		require.Len(t, got, len(body))
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2*len(body)+2*FreeBody))
	})
}
