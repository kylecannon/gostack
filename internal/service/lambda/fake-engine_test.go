package lambda_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/kylecannon/gostack/internal/container"
)

// fakeEngine stands in for Docker: each container it starts is an
// in-process lambda-runtime-init, an HTTP server that takes /invoke and
// reports to the endpoint the container's environment names, as the real
// init does. A payload holding "fail" ends in a handler error.
type fakeEngine struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	created    int
	// pulls counts the pulls EnsureImage made and repulls those Repull made,
	// under mu.
	pulls, repulls int
	// hold, when set, keeps every new container from reporting ready until
	// it is closed.
	hold chan struct{}
	// started receives the name of each container once it is started.
	started chan string
	// failRemoves is how many of the next removals fail, leaving their
	// container.
	failRemoves int
	// failCreates is how many of the next creates fail, as with the daemon
	// gone.
	failCreates int
	// response, when set, is every invocation's result in place of its
	// payload.
	response []byte
	// finished counts the invocations whose result was reported, and
	// records the event records they carried, for the delivery benchmarks.
	finished, records atomic.Int64
	// recordCopies, when set, keeps in copies every file a Copy puts in a
	// container, under mu.
	recordCopies bool
	copies       []fakeCopy
	// answerInit, when set, makes every invocation answer its container's
	// AWS_LAMBDA_INITIALIZATION_TYPE, as LocalStack's invocation-type test
	// function does.
	answerInit bool
	// answerFunction, when set, makes every invocation answer its
	// container's AWS_LAMBDA_FUNCTION_NAME.
	answerFunction bool
	// failProvisioned, when set, fails the start of every container of
	// provisioned concurrency.
	failProvisioned bool
	// blocked, when set, holds the result of every invocation whose payload
	// holds "block" until it is closed.
	blocked chan struct{}
	// images are the configurations of the images the daemon has, for
	// Image functions, under mu.
	images map[string]container.ImageConfig
	// registry holds the images a pull brings that the daemon lacks, under
	// mu. A runtime image is always pulled; any other image in neither images
	// nor registry fails to pull.
	registry map[string]container.ImageConfig
	// pulled are the images and platforms a pull brought, which EnsureImage
	// then answers from without looking, as Docker remembers a finished pull,
	// under mu.
	pulled map[string]bool
	// ensured are the images and platforms EnsureImage was asked for, in
	// order, under mu.
	ensured []string
}

// loopback is the client of the fake's callbacks and of the invoke
// benchmark. It keeps enough idle connections for 16 callers, where
// http.DefaultClient keeps 2 a host and a benchmark at 16 callers runs out of
// loopback ports.
var loopback = &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 64}}

type fakeContainer struct {
	name string
	env  map[string]string
	spec container.Spec
	// traces is the trace-id of each invocation, in order, under the
	// engine's mu.
	traces  []string
	engine  *fakeEngine
	server  *httptest.Server
	posting sync.WaitGroup
	stop    chan struct{}
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{containers: map[string]*fakeContainer{}, started: make(chan string, 64)}
}

// EnsureImage pulls image unless a pull of it for platform finished before.
func (f *fakeEngine) EnsureImage(_ context.Context, image string, platform container.Platform) error {
	key := image + "|" + platform.String()

	f.mu.Lock()
	defer f.mu.Unlock()

	f.ensured = append(f.ensured, key)
	if f.pulled[key] {
		return nil
	}

	f.pulls++

	err := f.fetch(image)
	if err != nil {
		return err
	}

	if f.pulled == nil {
		f.pulled = map[string]bool{}
	}

	f.pulled[key] = true

	return nil
}

// Repull pulls image whatever an earlier pull left.
func (f *fakeEngine) Repull(_ context.Context, image string, _ container.Platform) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.repulls++

	return f.fetch(image)
}

// ImageConfig answers what images holds for image, and ErrNoImage for an
// image the daemon lacks.
func (f *fakeEngine) ImageConfig(_ context.Context, image string) (container.ImageConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ic, ok := f.images[image]
	if !ok {
		return container.ImageConfig{}, fmt.Errorf("inspect %s: %w", image, container.ErrNoImage)
	}

	return ic, nil
}

func (f *fakeEngine) Create(_ context.Context, spec container.Spec) (string, error) {
	f.mu.Lock()
	if f.failCreates > 0 {
		f.failCreates--
		f.mu.Unlock()

		return "", errors.New("cannot connect to the Docker daemon")
	}
	f.mu.Unlock()

	env := map[string]string{}

	for _, kv := range spec.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if _, taken := f.containers[spec.Name]; taken {
		return "", errors.New("name in use")
	}

	f.created++
	f.containers[spec.Name] = &fakeContainer{
		name: spec.Name, env: env, spec: spec, engine: f, stop: make(chan struct{}),
	}

	return spec.Name, nil
}

func (f *fakeEngine) Copy(_ context.Context, _, dir string, content io.Reader) error {
	f.mu.Lock()
	record := f.recordCopies
	f.mu.Unlock()

	if !record {
		_, err := io.Copy(io.Discard, content)

		return err //nolint:wrapcheck // a test double
	}

	tr := tar.NewReader(content)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err //nolint:wrapcheck // a test double
		}

		body, err := io.ReadAll(tr)
		if err != nil {
			return err //nolint:wrapcheck // a test double
		}

		f.mu.Lock()
		f.copies = append(f.copies, fakeCopy{path: strings.TrimSuffix(dir, "/") + "/" + h.Name, body: string(body)})
		f.mu.Unlock()
	}
}

// fakeCopy is a file a Copy put in a container.
type fakeCopy struct {
	path, body string
}

func (f *fakeEngine) Start(ctx context.Context, id string) error {
	detached := context.WithoutCancel(ctx)

	c := f.container(id)
	if c == nil {
		return errors.New("no such container")
	}

	c.server = httptest.NewServer(http.HandlerFunc(c.serveInvoke))

	f.mu.Lock()
	hold := f.hold
	status, body := "ready", []byte(nil)

	if f.failProvisioned && c.env["AWS_LAMBDA_INITIALIZATION_TYPE"] == "provisioned-concurrency" {
		status, body = "error", []byte(`{"errorMessage": "init failed", "errorType": "Exception"}`)
	}
	f.mu.Unlock()

	c.posting.Go(func() {
		if hold != nil {
			select {
			case <-hold:
			case <-c.stop:
				return
			}
		}

		c.post(detached, "/status/"+c.env["LOCALSTACK_RUNTIME_ID"]+"/"+status, body)
	})

	// A benchmark starts more containers than the buffer holds and reads
	// none of them, so a full buffer drops the name.
	select {
	case f.started <- id:
	default:
	}

	return nil
}

func (f *fakeEngine) Inspect(_ context.Context, idOrName, _ string) (container.Endpoint, error) {
	c := f.container(idOrName)
	if c == nil || c.server == nil {
		return container.Endpoint{}, errors.New("no such container")
	}

	_, port, _ := net.SplitHostPort(c.server.Listener.Addr().String())
	n, _ := strconv.Atoi(port)

	return container.Endpoint{Name: c.name, IP: "127.0.0.1", Port: n}, nil
}

func (f *fakeEngine) Remove(_ context.Context, idOrName string) error {
	f.mu.Lock()

	if f.failRemoves > 0 {
		f.failRemoves--
		f.mu.Unlock()

		return errors.New("the daemon refused the removal")
	}

	c := f.containers[idOrName]
	delete(f.containers, idOrName)
	f.mu.Unlock()

	if c == nil {
		return nil
	}

	close(c.stop)

	if c.server != nil {
		c.server.Close()
	}

	c.posting.Wait()

	return nil
}

// runtimeImages is the repository of the runtime images, which every pull
// brings.
const runtimeImages = "public.ecr.aws/lambda/"

// fetch brings image to the daemon: one it has or a runtime image as it is,
// one in registry by copying it into images. Any other has no repository.
// The caller holds mu.
func (f *fakeEngine) fetch(image string) error {
	if _, ok := f.images[image]; ok || strings.HasPrefix(image, runtimeImages) {
		return nil
	}

	ic, ok := f.registry[image]
	if !ok {
		return errors.New("pull access denied for " + image + ", repository does not exist")
	}

	if f.images == nil {
		f.images = map[string]container.ImageConfig{}
	}

	f.images[image] = ic

	return nil
}

// loseImage takes image from the daemon, as docker rmi does, and leaves the
// pull EnsureImage remembers.
func (f *fakeEngine) loseImage(image string) {
	f.mu.Lock()
	delete(f.images, image)
	f.mu.Unlock()
}

// live is the number of containers created and not removed.
func (f *fakeEngine) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.containers)
}

// createdCount is the number of containers ever created.
func (f *fakeEngine) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.created
}

// envOf is the environment of the one live container.
func (f *fakeEngine) envOf() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.containers {
		return c.env
	}

	return nil
}

func (f *fakeEngine) container(id string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.containers[id]
}

// invokeBody is what /invoke takes.
type invokeBody struct {
	InvokeID string `json:"invoke-id"`
	Payload  string `json:"payload"`
	TraceID  string `json:"trace-id"`
}

// specOf is the spec the one live container was created with.
func (f *fakeEngine) specOf() container.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.containers {
		return c.spec
	}

	return container.Spec{}
}

// tracesOf is the trace-id of each invocation of the one live container.
func (f *fakeEngine) tracesOf() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.containers {
		return append([]string(nil), c.traces...)
	}

	return nil
}

// tracesByVersion is the trace-id of each invocation of every live
// container, by the function version the container runs.
func (f *fakeEngine) tracesByVersion() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := map[string][]string{}
	for _, c := range f.containers {
		version := c.env["AWS_LAMBDA_FUNCTION_VERSION"]
		out[version] = append(out[version], c.traces...)
	}

	return out
}

// serveInvoke answers at once and reports the invocation's logs and result
// afterwards, as lambda-runtime-init does.
func (c *fakeContainer) serveInvoke(w http.ResponseWriter, r *http.Request) {
	var in invokeBody
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	c.engine.mu.Lock()
	c.traces = append(c.traces, in.TraceID)
	response := c.engine.response
	blocked := c.engine.blocked

	if c.engine.answerInit {
		response = []byte(strconv.Quote(c.env["AWS_LAMBDA_INITIALIZATION_TYPE"]))
	}

	if c.engine.answerFunction {
		response = []byte(strconv.Quote(c.env["AWS_LAMBDA_FUNCTION_NAME"]))
	}
	c.engine.mu.Unlock()

	if response == nil {
		response = []byte(in.Payload)
	}

	if blocked == nil || !strings.Contains(in.Payload, "block") {
		blocked = nil
	}

	_, _ = w.Write([]byte("OK"))

	ctx := context.WithoutCancel(r.Context())

	c.posting.Go(func() {
		if blocked != nil {
			select {
			case <-blocked:
			case <-c.stop:
				return
			}
		}

		logs, _ := json.Marshal(map[string]string{
			"logs": "START RequestId: " + in.InvokeID + "\nprint " + in.Payload + "\nEND RequestId: " + in.InvokeID + "\n",
		})
		c.post(ctx, "/invocations/"+in.InvokeID+"/logs", logs)

		if strings.Contains(in.Payload, "fail") {
			c.post(ctx, "/invocations/"+in.InvokeID+"/error", []byte(`{"errorMessage": "boom", "errorType": "ValueError"}`))

			return
		}

		c.post(ctx, "/invocations/"+in.InvokeID+"/response", response)
		c.engine.records.Add(int64(strings.Count(in.Payload, `"eventSource":`)))
		c.engine.finished.Add(1)
	})
}

// post reports to the container's runtime endpoint.
func (c *fakeContainer) post(ctx context.Context, path string, body []byte) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.env["LOCALSTACK_RUNTIME_ENDPOINT"]+path, bytes.NewReader(body))
	if err != nil {
		return
	}

	resp, err := loopback.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

// copied is every file a Copy put in a container, in order.
func (f *fakeEngine) copied() []fakeCopy {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.copies)
}
