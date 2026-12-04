package lambda_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
)

// TestBodyOverLimit: a CreateFunction body over GOSTACK_MAX_REQUEST_BODY is
// answered 413 RequestEntityTooLarge, naming the variable, as a json
// service's is, never as a body that does not parse.
func TestBodyOverLimit(t *testing.T) {
	_, c := newProvider(t, time.Millisecond)

	old := protocol.MaxBody()
	protocol.SetMaxBody(1 << 10)
	t.Cleanup(func() { protocol.SetMaxBody(old) })

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPost, functionsPath,
		zipBody("big", make([]byte, 4<<10)), "RequestEntityTooLarge", protocol.BodyTooLarge().Message)
}
