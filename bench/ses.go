package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// This file is the SES workload. It speaks SES v1's query protocol as a form
// post built here, with a SigV4 header the services route on and nobody
// checks, as the SNS workload does, so the repository takes no dependency on
// the SDK's ses module.
//
//	ses/send  SendEmail of one message from a verified sender, then DELETE of
//	          that message from the developer mailbox at /_aws/ses?id=
//
// SES keeps every message it accepts in memory, in gostack's mailbox as in
// LocalStack's, so a cycle that only sent would hold a message for every send
// of the run, and a 64 KiB cell at concurrency 64 would grow to gigabytes in a
// run of seconds. Each cycle removes what it sent, so the mailbox holds at most
// one message for each concurrent caller. A send counts in the sending quota,
// so the persistence-on cells save after it.

const (
	serviceSES    = "ses"
	persistEnvSES = "PERSIST_SES"

	workloadSESSend = "send"

	opSendEmail   = "send-email"
	opDeleteEmail = "delete-email"

	sesPayloadSmall = 256
	// sesPayloadMedium is the payload axis's 64 KiB. The 10 MB maximum is
	// covered by the micro benchmarks (internal/service/ses), where a cell's
	// memory is the process's own.
	sesPayloadMedium = 64 * bytesPerKiB
	// sesPayloadLimit is the largest SES v1 message: 10 MB after base64.
	sesPayloadLimit = 10 << 20

	sesVersion = "2010-12-01"
	sesAuth    = "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/ses/aws4_request, " +
		"SignedHeaders=host;x-amz-date, Signature=abc"
	// sesMailbox is LocalStack's developer path of the mailbox, which gostack
	// serves too.
	sesMailbox = "/_aws/ses"

	sesSender    = "bench-sender@example.com"
	sesRecipient = "bench-recipient@example.com"
)

// sesPersistence are the persistence settings of the SES cells, "" being off.
var sesPersistence = []string{"", persistEnvSES}

var errSES = errors.New("ses")

// sesClient sends SES query requests and mailbox calls to one endpoint.
type sesClient struct {
	http     *http.Client
	endpoint string
}

// do sends req and returns the answer, failing on any status but want.
func (c sesClient) do(req *http.Request, name string, want int) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: read the answer: %w", name, err)
	}

	if resp.StatusCode != want {
		return nil, fmt.Errorf("%w: %s: status %d: %.*s", errSES, name, resp.StatusCode, formErrorHead, body)
	}

	return body, nil
}

// call posts one action with form and returns the answer.
func (c sesClient) call(ctx context.Context, action string, form url.Values) ([]byte, error) {
	form.Set("Action", action)
	form.Set("Version", sesVersion)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", action, err)
	}

	req.Header.Set("Content-Type", formType)
	req.Header.Set("Authorization", sesAuth)
	req.Header.Set("X-Amz-Date", s3Date)

	return c.do(req, action, http.StatusOK)
}

// sendEmail sends body from the verified sender and returns its message id.
func (c sesClient) sendEmail(ctx context.Context, body string) (string, error) {
	answer, err := c.call(ctx, "SendEmail", url.Values{
		"Source":                           {sesSender},
		"Destination.ToAddresses.member.1": {sesRecipient},
		"Message.Subject.Data":             {"bench"},
		"Message.Body.Text.Data":           {body},
	})
	if err != nil {
		return "", err
	}

	id := between(answer, "<MessageId>", "</MessageId>")
	if id == "" {
		return "", fmt.Errorf("%w: SendEmail answered no MessageId: %.*s", errSES, formErrorHead, answer)
	}

	return id, nil
}

// deleteEmail removes the message id from the mailbox.
func (c sesClient) deleteEmail(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		c.endpoint+sesMailbox+"?id="+url.QueryEscape(id), http.NoBody)
	if err != nil {
		return fmt.Errorf("build the mailbox delete: %w", err)
	}

	_, err = c.do(req, "mailbox delete", http.StatusNoContent)

	return err
}

func sesCell(payload int, persistEnv string, concurrency int) cellSpec {
	return cellSpec{
		Service: serviceSES, Workload: workloadSESSend, Payload: payload,
		PersistEnv: persistEnv, Concurrency: concurrency,
	}
}

// sesSendWorkload is SendEmail of one message, then its removal from the
// mailbox.
type sesSendWorkload struct{}

func (sesSendWorkload) Service() string { return serviceSES }
func (sesSendWorkload) Name() string    { return workloadSESSend }
func (sesSendWorkload) Ops() []string   { return []string{opSendEmail, opDeleteEmail} }

func (sesSendWorkload) Run(ctx context.Context, c client, cell cellSpec, duration time.Duration) (runResult, error) {
	err := checkLevels(cell)
	if err != nil {
		return runResult{}, err
	}

	err = checkPayload(cell, sesPayloadLimit)
	if err != nil {
		return runResult{}, err
	}

	sc := sesClient{http: &http.Client{Transport: newTransport(cell.Concurrency)}, endpoint: c.endpoint}
	body := payloadBody(cell.Payload)

	_, err = sc.call(ctx, "VerifyEmailIdentity", url.Values{"EmailAddress": {sesSender}})
	if err != nil {
		return runResult{}, err
	}

	l := loop{workers: cell.Concurrency, duration: duration, ops: sesSendWorkload{}.Ops()}

	return l.run(ctx, func(ctx context.Context, _ int, rec *recorder) {
		var id string

		if !rec.measure(opSendEmail, func() (err error) {
			id, err = sc.sendEmail(ctx, body)

			return err
		}) {
			return
		}

		if rec.measure(opDeleteEmail, func() error { return sc.deleteEmail(ctx, id) }) {
			rec.cycles++
		}
	})
}

// Cells is each payload at every concurrency, persistence off and on. The quick
// profile is both payloads at concurrency 16 and the small one with persistence
// on.
func (sesSendWorkload) Cells(profile string) []cellSpec {
	if profile == profileQuick {
		return []cellSpec{
			sesCell(sesPayloadSmall, "", levelMid),
			sesCell(sesPayloadMedium, "", levelMid),
			sesCell(sesPayloadSmall, persistEnvSES, levelMid),
		}
	}

	var cells []cellSpec

	for _, persistEnv := range sesPersistence {
		for _, payload := range []int{sesPayloadSmall, sesPayloadMedium} {
			for _, level := range []int{levelLow, levelMid, levelHigh} {
				cells = append(cells, sesCell(payload, persistEnv, level))
			}
		}
	}

	return cells
}
