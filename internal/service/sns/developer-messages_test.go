package sns_test

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SQ-549: a GET of the developer message lists that states a body and never
// sends it holds its answer while the gateway reads for the body. The list is
// built under the state's lock, which must be given up before the answer is
// written, or a Publish in the same account and region waits on that client.
func TestAWithheldBodyDoesNotHoldPublish(t *testing.T) {
	for _, path := range []string{pathAWS + "/sns/sms-messages", pathAWS + "/sns/platform-endpoint-messages"} {
		t.Run(path, func(t *testing.T) {
			s := newStack(t, nil)
			s.publish(paramPhone, number, paramMessage, "first")

			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.server.Listener.Addr().String())
			require.NoError(t, err)

			t.Cleanup(func() { _ = conn.Close() })

			_, err = conn.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: localhost\r\nContent-Length: 262144\r\n\r\n"))
			require.NoError(t, err)

			// Give the GET time to reach its answer, where the gateway reads
			// for the body that never comes.
			time.Sleep(200 * time.Millisecond)

			start := time.Now()

			s.publish(paramPhone, number, paramMessage, "second")
			assert.Less(t, time.Since(start), 250*time.Millisecond, "Publish does not wait on the GET")
		})
	}
}
