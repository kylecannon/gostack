package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeSQS answers the JSON protocol calls of the SQS workload for one message
// body, without keeping what it is sent: a send is read and dropped, and every
// receive gets the same reply, built once. The heap of a test against it is then
// the load generator's own. A receive after the first emptyAfter answers empty
// when emptyAfter is set.
type fakeSQS struct {
	sendMD5    string
	reply      []byte
	emptyAfter int64
	receives   atomic.Int64
}

func newFakeSQS(t *testing.T, body string) (*fakeSQS, client) {
	t.Helper()

	sum := md5.Sum([]byte(body))
	digest := hex.EncodeToString(sum[:])

	reply, err := json.Marshal(map[string]any{"Messages": []map[string]string{{
		"MessageId": "m", "ReceiptHandle": "h", "MD5OfBody": digest, "Body": body,
	}}})
	require.NoError(t, err)

	f := &fakeSQS{sendMD5: digest, reply: reply}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return f, client{endpoint: srv.URL}
}

func (f *fakeSQS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)

	w.Header().Set("Content-Type", "application/x-amz-json-1.0")

	switch strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.") {
	case "CreateQueue":
		_, _ = fmt.Fprintf(w, `{"QueueUrl":"http://%s/000000000000/q"}`, r.Host)
	case "SendMessage":
		_, _ = fmt.Fprintf(w, `{"MessageId":"m","MD5OfMessageBody":%q}`, f.sendMD5)
	case "ReceiveMessage":
		if n := f.receives.Add(1); f.emptyAfter > 0 && n > f.emptyAfter {
			_, _ = io.WriteString(w, `{}`)

			return
		}

		_, _ = w.Write(f.reply)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}
