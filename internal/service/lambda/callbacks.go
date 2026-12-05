package lambda

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/logsink"
)

// callbackLimit bounds a callback's body: the largest payload
// lambda-runtime-init sends by default (LOCALSTACK_MAX_PAYLOAD_SIZE) and room
// for logs. callbackRoom is that room over a larger
// LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES.
const (
	callbackLimit = 16 << 20
	callbackRoom  = 1 << 20
)

// callbackBodyLimit is the most of a callback's body read: callbackLimit, or the
// payload limit and callbackRoom when that is more.
func (p *Provider) callbackBodyLimit() int64 {
	return max(callbackLimit, p.settings().MaxPayloadSize+callbackRoom)
}

// mount adds the routes lambda-runtime-init reports to, as LocalStack's
// executor_endpoint.py serves them: the startup status of an environment, and
// the logs and the result of each invocation. Each answers 202 with no body.
func (p *Provider) mount(r chi.Router) {
	r.Post(callbackPrefix+"{env}/status/{executor}/{status:ready|error}", p.serveStatus)
	r.Post(callbackPrefix+"{env}/invocations/{invocation}/{kind:response|error|logs}", p.serveInvocation)
}

// serveStatus takes an environment's startup status.
func (p *Provider) serveStatus(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, p.callbackBodyLimit()))

	e := p.envs.find(chi.URLParam(r, "env"))
	if e != nil {
		s := startup{failed: chi.URLParam(r, "status") == "error", payload: body}

		select {
		case e.ready <- s:
		default:
		}
	}

	w.WriteHeader(http.StatusAccepted)
}

// logsBody is what the logs callback carries.
type logsBody struct {
	Logs string `json:"logs"`
}

// serveInvocation takes the logs or the result of an environment's
// invocation. A callback for an invocation the environment no longer runs is
// dropped.
func (p *Provider) serveInvocation(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, p.callbackBodyLimit()))
	w.WriteHeader(http.StatusAccepted)

	e := p.envs.find(chi.URLParam(r, "env"))
	if e == nil {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	inv := e.current
	if inv == nil || inv.id != chi.URLParam(r, "invocation") {
		return
	}

	switch chi.URLParam(r, "kind") {
	case "logs":
		var l logsBody
		if json.Unmarshal(body, &l) == nil {
			inv.logs += l.Logs
		}
	case "error":
		inv.finish(result{payload: body, failed: true, logs: inv.logs})
	default:
		inv.finish(result{payload: body, logs: inv.logs})
	}
}

// finish hands the invocation's result to its waiter, once. The caller holds
// the environment's mu.
func (inv *invocation) finish(r result) {
	select {
	case inv.done <- r:
	default:
	}
}

// find is the environment with id, or nil.
func (envs *environments) find(id string) *environment {
	envs.mu.Lock()
	defer envs.mu.Unlock()

	return envs.byID[id]
}

// writeLogs writes an invocation's output to the environment's log stream,
// one event per line, as LocalStack's logs.py does; the sink creates the
// group and the stream on the first write. A failure is dropped: the
// invocation's result stands without its logs.
func (p *Provider) writeLogs(ctx context.Context, e *environment, logs string) {
	at := p.now()

	var events []logsink.Event

	for line := range strings.SplitSeq(logs, "\n") {
		if line != "" {
			events = append(events, logsink.Event{Timestamp: at, Message: line + "\n"})
		}
	}

	_ = p.sink.Put(ctx, e.account, e.region, e.group, e.stream, events)
}

// credentials are what a function's code signs its calls with.
type credentials struct {
	AccessKeyID     string `xml:"AccessKeyId"`
	SecretAccessKey string `xml:"SecretAccessKey"`
	SessionToken    string `xml:"SessionToken"`
}

// assumeRoleResponse is the part of STS's AssumeRole answer Lambda reads.
type assumeRoleResponse struct {
	Credentials credentials `xml:"AssumeRoleResult>Credentials"`
}

// credentials assumes the function's role, as LocalStack does, for a session
// named after the function. When STS does not answer, the function signs as
// its account, which gostack takes as an access key.
func (p *Provider) credentials(ctx context.Context, spec *runSpec) credentials {
	fallback := credentials{AccessKeyID: spec.account, SecretAccessKey: "test"}

	session := spec.name
	if len(session) == 1 {
		session += "@lambda_function"
	}

	form := url.Values{
		"Action": {"AssumeRole"}, "Version": {"2011-06-15"}, "RoleArn": {spec.role},
		"RoleSessionName": {session}, "DurationSeconds": {"43200"},
	}

	resp, err := p.client.Do(ctx, inproc.Call{
		Account: spec.account, Region: spec.region, Service: "sts", Method: http.MethodPost, Path: "/",
		ContentType: "application/x-www-form-urlencoded", Body: []byte(form.Encode()),
	})
	if err != nil || !resp.OK() {
		return fallback
	}

	var out assumeRoleResponse
	if xml.Unmarshal(resp.Body, &out) != nil || out.Credentials.AccessKeyID == "" {
		return fallback
	}

	return out.Credentials
}

// engineAndHost is the container engine and where functions' containers go,
// connecting to Docker on first use. Without Docker it fails, and the next
// invocation tries again.
//
//nolint:ireturn // the engine is an interface by design
func (p *Provider) engineAndHost(ctx context.Context) (Engine, host, error) {
	p.engineMu.Lock()
	defer p.engineMu.Unlock()

	if p.engine != nil {
		return p.engine, p.host, nil
	}

	d, err := p.connect(ctx)
	if err != nil {
		return nil, host{}, err
	}

	h := p.findHost(ctx, d)
	p.engine, p.host = d, h

	return d, h, nil
}

// engineIfConnected is the engine, or nil before the first invocation.
func (p *Provider) engineIfConnected() Engine { //nolint:ireturn // the engine is an interface by design
	p.engineMu.Lock()
	defer p.engineMu.Unlock()

	return p.engine
}

// connectDocker connects to the Docker daemon on the mounted socket, within
// a short time, so an Invoke without one answers at once.
func connectDocker(ctx context.Context) (Engine, error) { //nolint:ireturn // the engine is an interface by design
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	d, err := container.Connect(ctx)
	if err != nil {
		return nil, err //nolint:wrapcheck // container wraps it
	}

	return d, nil
}

// connectTimeout bounds the first ping of Docker.
const connectTimeout = 5 * time.Second

// findHost is where functions' containers go: on gostack's own network,
// reaching gostack by its address there, when gostack runs in a container it
// can find; on the default bridge, reaching gostack through the host,
// otherwise. LAMBDA_DOCKER_NETWORK and HOSTNAME_FROM_LAMBDA override each
// half.
func (p *Provider) findHost(ctx context.Context, eng Engine) host {
	s := p.settings()

	port := s.GatewayPort
	if port == 0 {
		port = defaultGatewayPort
	}

	prefix := s.MainContainerName
	if prefix == "" {
		prefix = defaultMainContainerName
	}

	network, _, _ := strings.Cut(s.DockerNetwork, ",")
	network = strings.TrimSpace(network)

	h := host{network: network, prefix: prefix, address: net.JoinHostPort("host.docker.internal", strconv.Itoa(port))}

	if s.InDocker {
		self, err := p.findSelf(ctx, eng, network, s.MainContainerName)
		if err == nil {
			h.prefix, h.network = self.Name, self.Network
			h.address = net.JoinHostPort(self.IP, strconv.Itoa(port))
		}
	}

	if s.HostnameFromLambda != "" {
		h.address = net.JoinHostPort(s.HostnameFromLambda, strconv.Itoa(port))
	}

	return h
}

// findSelf is gostack's own container: the one its hostname names, which
// Docker sets to the container's id, or the one MAIN_CONTAINER_NAME names.
func (*Provider) findSelf(ctx context.Context, eng Engine, network, mainName string) (container.Endpoint, error) {
	var last error

	hostname, _ := os.Hostname()

	for _, name := range []string{hostname, mainName} {
		if name == "" {
			continue
		}

		ep, err := eng.Inspect(ctx, name, network)
		if err == nil && ep.IP != "" {
			return ep, nil
		}

		last = err
	}

	if last == nil {
		last = errors.New("no container name to look for")
	}

	return container.Endpoint{}, last
}

// The defaults of GATEWAY_LISTEN's port and MAIN_CONTAINER_NAME.
const (
	defaultGatewayPort       = 4566
	defaultMainContainerName = "localstack-main"
)

// hostOnly is the host of host:port.
func hostOnly(address string) string {
	h, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}

	return h
}

// portOnly is the port of host:port.
func portOnly(address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}

	return port
}
