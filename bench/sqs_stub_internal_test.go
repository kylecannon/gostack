package main

import (
	"bufio"
	"bytes"
	"context"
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

// fakeSQS answers the json and query protocol calls of the SQS workload for one
// message body, without keeping what it is sent: a send is read and dropped,
// and every receive gets the same reply, built once per protocol. The heap of a
// test against it is then the load generator's own.
type fakeSQS struct {
	sendMD5   string
	jsonReply []byte
	formReply []byte
	// receives counts the receives that came over each protocol.
	receives map[string]*atomic.Int64
}

func newFakeSQS(t *testing.T, body string) (*fakeSQS, client) {
	t.Helper()

	sum := md5.Sum([]byte(body))
	digest := hex.EncodeToString(sum[:])

	jsonReply, err := json.Marshal(map[string]any{"Messages": []map[string]string{{
		"MessageId": "m", "ReceiptHandle": "h", "MD5OfBody": digest, "Body": body,
	}}})
	require.NoError(t, err)

	var form bytes.Buffer

	form.WriteString("<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m</MessageId>" +
		"<ReceiptHandle>h</ReceiptHandle><MD5OfBody>" + digest + "</MD5OfBody><Body>")
	form.WriteString(xmlEscape(body))
	form.WriteString("</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>")

	f := &fakeSQS{
		sendMD5: digest, jsonReply: jsonReply, formReply: form.Bytes(),
		receives: map[string]*atomic.Int64{protoJSON: {}, protoQuery: {}},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return f, client{endpoint: srv.URL}
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func (f *fakeSQS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), formType) {
		f.serveForm(w, r)

		return
	}

	_, _ = io.Copy(io.Discard, r.Body)

	w.Header().Set("Content-Type", "application/x-amz-json-1.0")

	switch strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.") {
	case "CreateQueue":
		_, _ = fmt.Fprintf(w, `{"QueueUrl":"http://%s/000000000000/q"}`, r.Host)
	case "SendMessage":
		_, _ = fmt.Fprintf(w, `{"MessageId":"m","MD5OfMessageBody":%q}`, f.sendMD5)
	case "ReceiveMessage":
		f.receives[protoJSON].Add(1)
		_, _ = w.Write(f.jsonReply)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

// serveForm reads the Action, which formDriver writes first, and drops the
// rest of the body unread into memory.
func (f *fakeSQS) serveForm(w http.ResponseWriter, r *http.Request) {
	br := bufio.NewReader(r.Body)
	head, _ := br.Peek(len("Action=ReceiveMessage"))
	_, _ = io.Copy(io.Discard, br)

	w.Header().Set("Content-Type", "text/xml")

	if string(head) == "Action=ReceiveMessage" {
		f.receives[protoQuery].Add(1)
		_, _ = w.Write(f.formReply)

		return
	}

	_, _ = io.WriteString(w, "<Response></Response>")
}

// scriptedDriver is one worker's own driver: its receives return a message
// while gets says so, and its receive number stopAt cancels the worker's
// context, so the cycle it is in finishes and the loop runs no other. A test
// then decides each worker's cycles exactly, with no clock and no count shared
// across workers.
type scriptedDriver struct {
	receives int
	stopAt   int
	cancel   context.CancelFunc
	gets     func(receive int) bool
}

func (*scriptedDriver) send(context.Context, string, []message) error { return nil }

func (d *scriptedDriver) receive(context.Context, string, int, int) ([]string, error) {
	d.receives++
	if d.receives == d.stopAt {
		d.cancel()
	}

	if d.gets(d.receives) {
		return []string{"h"}, nil
	}

	return nil, nil
}

func (*scriptedDriver) remove(context.Context, string, []string) error { return nil }
