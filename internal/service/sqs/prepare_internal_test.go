package sqs

import (
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/request"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A send does the work its body needs before the queue's lock is taken, and the
// checks and the message under the lock use that work instead of redoing it.
func Test_sendRequest_prepare(t *testing.T) {
	t.Run("a body is checked and hashed once", func(t *testing.T) {
		req := &sendRequest{body: new("hello")}
		req.prepare()

		require.True(t, req.prepared)
		assert.Nil(t, req.contentErr)
		assert.Equal(t, md5Hex("hello"), req.md5)

		req.md5 = "prepared"

		m := newMessage(&request.Context{}, req, time.Now())

		assert.Equal(t, "prepared", m.bodyMD5, "the message takes the prepared MD5")
	})

	t.Run("a body with a character XML refuses keeps its error", func(t *testing.T) {
		req := &sendRequest{body: new("a\x01b")}
		req.prepare()

		require.True(t, req.prepared)
		require.NotNil(t, req.contentErr)
		assert.Equal(t, req.contentErr, validateSend(req, 1<<20))
	})

	t.Run("the size is still checked before the contents", func(t *testing.T) {
		req := &sendRequest{body: new("a\x01b")}
		req.prepare()

		err := validateSend(req, 2)
		require.NotNil(t, err)
		assert.Contains(t, err.Message, "shorter than 2 bytes")
	})

	t.Run("an empty body and one no queue takes are left to the checks under the lock", func(t *testing.T) {
		for _, body := range []string{"", strings.Repeat("a", maxBatchBytes+1)} {
			req := &sendRequest{body: &body}
			req.prepare()

			assert.False(t, req.prepared)
		}
	})
}
