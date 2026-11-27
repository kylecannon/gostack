package restxml_test

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kylecannon/gostack/internal/protocol/restxml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// endReader records whether its reader was read to EOF.
type endReader struct {
	r     io.Reader
	ended bool
}

func (e *endReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.ended = true
	}

	return n, err
}

// decodeRoot reads the root element and its children, as a generated reader
// does, and returns the decoder.
func decodeRoot(t *testing.T, r io.Reader) *restxml.Decoder {
	t.Helper()

	d := restxml.NewDecoder(r)

	_, ok := d.Root()
	require.True(t, ok, "the body has a root: %v", d.Err())

	for _, ok := d.Next(); ok; _, ok = d.Next() {
		d.Skip()
	}

	return d
}

// TestDecoderReadsItsBodyToTheEnd is SQ-549: once the root element closes the
// decoder reads the rest of its body, so the gateway sees a body read to its
// end and keeps the connection. The body is read one byte at a time, so the
// bytes after the end tag are not in a buffer the end tag came in.
func TestDecoderReadsItsBodyToTheEnd(t *testing.T) {
	body := &endReader{r: iotest.OneByteReader(strings.NewReader("<Delete><Object><Key>k</Key></Object></Delete>\n  \n"))}

	d := decodeRoot(t, body)

	require.NoError(t, d.Err())
	assert.True(t, body.ended, "the body is read to its end")
}

// TestDecoderDrainsNoMoreThan256KiB: what follows the root element is read up
// to net/http's own bound, 256 KiB, and no further, without failing the
// element that was read whole.
func TestDecoderDrainsNoMoreThan256KiB(t *testing.T) {
	const drainLimit = 256 << 10

	tail := strings.NewReader(strings.Repeat(" ", 2*drainLimit))
	d := decodeRoot(t, io.MultiReader(strings.NewReader("<Delete><Quiet>true</Quiet></Delete>"), tail))

	require.NoError(t, d.Err())
	assert.Positive(t, tail.Len(), "the drain stops")
	assert.LessOrEqual(t, int(tail.Size())-tail.Len(), drainLimit+4<<10, "within a buffer of the bound")
}

// TestDecoderDrainErrorIsNotTheDecoders: a body that fails after its root
// element was read whole is not an xml error.
func TestDecoderDrainErrorIsNotTheDecoders(t *testing.T) {
	broken := errors.New("the connection failed")
	d := decodeRoot(t, io.MultiReader(strings.NewReader("<Delete></Delete>"), iotest.ErrReader(broken)))

	assert.NoError(t, d.Err())
}
