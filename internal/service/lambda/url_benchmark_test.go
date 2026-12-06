package lambda_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The axes' values of BenchmarkFunctionURL.
const (
	size1KiB     = "1KiB"
	size64KiB    = "64KiB"
	resultEcho   = "echo"
	resultObject = "object"
	resultNoURL  = "no-url"
	// refusedURL is LocalStack's answer to a call whose id no URL has.
	refusedURL = `{"Message":null}`
)

// BenchmarkFunctionURL is a call to a function URL through the gateway, over
// loopback HTTP, of a function whose containers are the in-process fake of
// lambda-runtime-init: the host's claim, the search for the URL, the event
// gostack builds of the call and the response it reads of the result. Every
// container is warm. Sub-benchmark names carry the axes, for example
//
//	BenchmarkFunctionURL/payload=1KiB/concurrency=16/result=echo
//
// result=echo answers the event the function was given, whose body is the
// call's, so the answer is the payload; result=object answers a fixed
// {"statusCode", "headers", "body"} object, so the payload is read only on
// the way in. result=no-url, at 1 KiB, calls a host whose id no URL has,
// which the search finds nothing for and answers 403 without reading the
// body. 64 KiB at 16 callers is left out, as BenchmarkInvoke leaves out
// RequestResponse there, by the 8 ms limit of docs/standards.md.
func BenchmarkFunctionURL(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{size1KiB, 1 << 10}, {size64KiB, 64 << 10}} {
		for _, workers := range []int{1, 16} {
			if size.n > 1<<10 && workers > 1 {
				continue
			}

			for _, result := range []string{resultEcho, resultObject, resultNoURL} {
				if result == resultNoURL && size.n > 1<<10 {
					continue
				}

				name := fmt.Sprintf("payload=%s/concurrency=%d/result=%s", size.name, workers, result)
				b.Run(name, func(b *testing.B) { benchFunctionURL(b, size.n, workers, result) })
			}
		}
	}
}

func benchFunctionURL(b *testing.B, size, workers int, result string) {
	fake := newFakeEngine()
	if result == resultObject {
		fake.response = []byte(`{"statusCode": 201, "headers": {"X-A": "b"}, "body": "done"}`)
	}

	_, c := newInvoker(b, fake, time.Hour)

	c.create("bench", zipOf(b, "x"), nil)
	c.active("bench")
	created := c.ok(http.StatusCreated, http.MethodPost, urlPath+"bench/url", obj{fieldAuthType: authNone})
	fnURL, _ := created["FunctionUrl"].(string)

	u, err := url.Parse(fnURL)
	if err != nil {
		b.Fatal(err)
	}

	payload := `{"pad":"` + strings.Repeat("x", size) + `"}`
	want := map[string]string{resultEcho: payload, resultObject: "done", resultNoURL: refusedURL}[result]
	host := u.Host

	if result == resultNoURL {
		// The URL's host and region, with an id no URL has.
		_, rest, _ := strings.Cut(u.Host, ".")
		host = "nourl." + rest
	}

	call := func(int) error { return callURLOnce(c.url+"/path?q=1", host, payload, want) }

	// The first round starts the containers.
	err = fanOut(workers, call)
	if err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(payload) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, call)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// callURLOnce posts payload to target with the URL's host, and fails on any
// answer but want: a success, or the 403 of refusedURL.
func callURLOnce(target, host, payload, want string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build the call: %w", err)
	}

	req.Host = host
	req.Header.Set("Content-Type", "application/json")

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("call: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}

	statusOK := resp.StatusCode < http.StatusMultipleChoices
	if want == refusedURL {
		statusOK = resp.StatusCode == http.StatusForbidden
	}

	if !statusOK || string(body) != want {
		return fmt.Errorf("the URL answered %d: %.200s", resp.StatusCode, body)
	}

	return nil
}
