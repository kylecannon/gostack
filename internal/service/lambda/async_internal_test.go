package lambda

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSystemRetryDelay: a try after Lambda itself failed waits 1 s, twice as
// long after each such try in a row, up to five minutes however many there
// were, as AWS documents the interval.
func TestSystemRetryDelay(t *testing.T) {
	for n, want := range map[int]time.Duration{
		0: time.Second, 1: 2 * time.Second, 2: 4 * time.Second, 8: 256 * time.Second,
		9: 5 * time.Minute, 40: 5 * time.Minute, 1000: 5 * time.Minute,
	} {
		assert.Equal(t, want, systemRetryDelay(n), "after %d", n)
	}
}

// TestDeadLetterMessage: the ErrorMessage of a dead-letter message is the
// response's errorMessage, "hi" when the response is not JSON or has none,
// and no message at all where LocalStack's reading of it raises.
func TestDeadLetterMessage(t *testing.T) {
	for response, want := range map[string]string{
		`{"errorMessage": "boom", "errorType": "ValueError"}`: "boom",
		`{"errorType": "ValueError"}`:                         "hi",
		`not json`:                                            "hi",
	} {
		got, err := deadLetterMessage([]byte(response))
		require.NoError(t, err, response)
		assert.Equal(t, want, got, response)
	}

	for _, response := range []string{`"boom"`, `null`, `[1]`, `{"errorMessage": 1}`} {
		_, err := deadLetterMessage([]byte(response))
		require.ErrorIs(t, err, errNoErrorMessage, response)
	}
}
