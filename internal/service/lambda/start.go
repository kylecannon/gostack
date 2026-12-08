package lambda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/container"
)

const (
	// interopPort is the port lambda-runtime-init takes invocations on.
	interopPort = 9563
	// initEntrypoint is where lambda-runtime-init is copied in a function's
	// container, and the container's entrypoint.
	initEntrypoint = "var/rapid/init"
	// initMode is the mode lambda-runtime-init is copied with.
	initMode = 0o755
	// taskRoot is where a function's code is copied.
	taskRoot = "/var/task"
	// layerRoot is where a function's layers are unpacked.
	layerRoot = "/opt"
	// imagePrefix is the repository of AWS's public runtime images.
	imagePrefix = "public.ecr.aws/lambda/"
	// resultWait is how much longer than its timeout an invocation is waited
	// for, the time lambda-runtime-init takes to report one that timed out.
	resultWait = 5 * time.Second
	// The first wait and the most a retry of a refused /invoke waits, and how
	// many retries there are, as LocalStack's _perform_invoke retries; each
	// wait doubles the one before.
	invokeBackoff    = 100 * time.Millisecond
	invokeBackoffMax = time.Second
	invokeRetries    = 5
	backoffFactor    = 2

	// DefaultInitPath is where the images put LocalStack's lambda-runtime-init,
	// which LAMBDA_INIT_BIN_PATH overrides.
	DefaultInitPath = "/usr/lib/gostack/lambda-runtime-init/init"
	// defaultStartupTimeout is LAMBDA_RUNTIME_ENVIRONMENT_TIMEOUT's default.
	defaultStartupTimeout = 20 * time.Second

	// The architectures a function runs on.
	archX86 = "x86_64"
	archARM = "arm64"
)

// startContainer makes e's container: pulls the runtime image when Docker
// lacks it, then starts the container within the startup timeout.
func (p *Provider) startContainer(ctx context.Context, eng Engine, spec *runSpec, h host, e *environment) error {
	set := p.settings()

	timeout := set.StartupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}

	image, err := imageOf(spec)
	if err != nil {
		return err
	}

	flags, err := dockerFlagsOf(set.DockerFlags)
	if err != nil {
		return err
	}

	platform := platformOf(spec.arch)

	switch {
	case flags.platform != nil:
		platform = *flags.platform
	case set.IgnoreArchitecture, spec.image != "":
		// An Image function runs on the platform its image was built for, so
		// an image built on the Docker host runs whatever architecture the
		// function names, and one the daemon lacks is pulled for the host's.
		platform = container.Platform{}
	default:
	}

	ic, err := p.bringImage(ctx, eng, spec, image, platform)
	if err != nil {
		return err
	}

	cs := p.containerSpec(ctx, spec, h, e, set, flags, image, platform)
	if spec.image != "" {
		cs.Cmd, cs.WorkingDir = imageCommand(ic, spec.imageConfig)
	}

	startCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	err = p.createAndStart(startCtx, eng, spec, e, cs)
	if err != nil {
		return timedOut(startCtx, err)
	}

	select {
	case s := <-e.ready:
		if s.failed {
			return &startError{payload: s.payload}
		}

		return nil
	case <-startCtx.Done():
		return timedOut(startCtx, startCtx.Err())
	case <-p.envs.stopping.Done():
		return errShutdown
	}
}

// localstackDomain is the name LocalStack's DNS server answers with its own
// address to a function's container; gostack, which serves no DNS, adds it to
// the container's hosts file.
const localstackDomain = "localhost.localstack.cloud"

// hostPrefixes are put before localstackDomain in the hosts file too: the
// fixed host prefixes botocore adds to the endpoint of Step Functions
// StartSyncExecution and Logs StartLiveTail, which LocalStack's DNS server
// answers like the domain itself. The specs' other prefixes carry a label,
// such as {AccountId}., that no hosts file can list.
var hostPrefixes = []string{"", "sync-", "streaming-"}

// containerSpec is the container e runs in: the runtime image with
// lambda-runtime-init as entrypoint, on gostack's network, with
// LAMBDA_DOCKER_FLAGS applied over it.
func (p *Provider) containerSpec(
	ctx context.Context, spec *runSpec, h host, e *environment, set Settings, flags *dockerFlags,
	image string, platform container.Platform,
) container.Spec {
	labels := map[string]string{}
	maps.Copy(labels, flags.labels)
	labels["gostack.lambda.function"] = spec.name

	network := h.network
	if flags.network != "" {
		network = flags.network
	}

	// The first line of a name in the hosts file wins, so the flags' come
	// first.
	extraHosts := slices.Clone(flags.extraHosts)

	ip, err := netip.ParseAddr(hostOnly(h.address))
	if err == nil {
		for _, prefix := range hostPrefixes {
			extraHosts = append(extraHosts, prefix+localstackDomain+":"+ip.String())
		}
	}

	return container.Spec{
		Name: e.name, Image: image, Platform: platform, Entrypoint: []string{"/" + initEntrypoint},
		Env: p.environmentOf(ctx, spec, h, e, set, flags.env), Network: network, Labels: labels,
		User: flags.user, Privileged: flags.privileged, ExtraHosts: extraHosts, DNS: flags.dns,
		Ulimits: flags.ulimits, Binds: flags.binds, Ports: flags.ports,
	}
}

// bringImage pulls image for platform when Docker lacks it and reads an Image
// function's image configuration, whose command its container runs. Docker
// remembers a finished pull, so an image removed since (docker rmi) is one the
// inspect does not find: that one is pulled again, once. It runs outside the
// startup timeout, as LocalStack pulls before it starts the clock, and
// shutdown ends the wait for it.
func (p *Provider) bringImage(
	ctx context.Context, eng Engine, spec *runSpec, image string, platform container.Platform,
) (container.ImageConfig, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	unhook := p.envs.onShutdown(cancel)
	defer unhook()

	err := eng.EnsureImage(ctx, image, platform)
	if err != nil {
		return container.ImageConfig{}, fmt.Errorf("pull %s: %w", image, err)
	}

	if spec.image == "" {
		return container.ImageConfig{}, nil
	}

	ic, err := eng.ImageConfig(ctx, image)
	if errors.Is(err, container.ErrNoImage) {
		err = eng.Repull(ctx, image, platform)
		if err != nil {
			return container.ImageConfig{}, fmt.Errorf("pull %s: %w", image, err)
		}

		ic, err = eng.ImageConfig(ctx, image)
	}

	if err != nil {
		return container.ImageConfig{}, fmt.Errorf("inspect the image: %w", err)
	}

	return ic, nil
}

// createAndStart creates e's container with lambda-runtime-init and the code
// copied in, starts it and finds its address.
func (p *Provider) createAndStart(
	ctx context.Context, eng Engine, spec *runSpec, e *environment, cs container.Spec,
) error {
	id, err := eng.Create(ctx, cs)
	if err != nil {
		return fmt.Errorf("create the container: %w", err)
	}

	p.envs.mu.Lock()
	closed := p.envs.closed
	p.envs.mu.Unlock()

	if closed {
		return errShutdown
	}

	err = p.copyIn(ctx, eng, id, spec)
	if err != nil {
		return err
	}

	err = eng.Start(ctx, id)
	if err != nil {
		return fmt.Errorf("start the container: %w", err)
	}

	ep, err := eng.Inspect(ctx, id, cs.Network)
	if err != nil {
		return fmt.Errorf("inspect the container: %w", err)
	}

	port := ep.Port
	if port == 0 {
		port = interopPort
	}

	e.addr = net.JoinHostPort(ep.IP, strconv.Itoa(port))

	return nil
}

// timedOut is errStartupTimeout when the startup's own deadline ended the
// step, err otherwise.
func timedOut(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errStartupTimeout
	}

	return err
}

// copyIn copies lambda-runtime-init and the function's code into the
// container.
func (p *Provider) copyIn(ctx context.Context, eng Engine, id string, spec *runSpec) error {
	initPath := p.settings().InitPath
	if initPath == "" {
		initPath = DefaultInitPath
	}

	init, err := os.Open(initPath) //nolint:gosec // the path is LAMBDA_INIT_BIN_PATH or the image's own
	if err != nil {
		return fmt.Errorf("open lambda-runtime-init: %w", err)
	}

	defer func() { _ = init.Close() }()

	info, err := init.Stat()
	if err != nil {
		return fmt.Errorf("stat lambda-runtime-init: %w", err)
	}

	tar := container.File(initEntrypoint, initMode, init, info.Size())
	err = eng.Copy(ctx, id, "/", tar)
	_ = tar.Close()

	if err != nil {
		return fmt.Errorf("copy lambda-runtime-init: %w", err)
	}

	// A layer's files are unpacked into /opt in the order the function
	// names its layers, so a later layer's file replaces an earlier one's,
	// as AWS's "Managing Lambda dependencies with layers" describes.
	for _, layer := range spec.layers {
		err = p.copyZip(ctx, eng, id, layerRoot, layer)
		if err != nil {
			return fmt.Errorf("copy a layer: %w", err)
		}
	}

	if spec.code == nil {
		return nil
	}

	err = p.copyZip(ctx, eng, id, taskRoot, spec.code)
	if err != nil {
		return fmt.Errorf("copy the code: %w", err)
	}

	return nil
}

// copyZip unpacks the package code into dir of the container.
func (p *Provider) copyZip(ctx context.Context, eng Engine, id, dir string, code *codeRef) error {
	blob, err := p.blobs.Open(code.Blob)
	if err != nil {
		return fmt.Errorf("open the package: %w", err)
	}

	defer func() { _ = blob.Close() }()

	tar := container.Zip(&seekReaderAt{r: blob}, code.Size)
	err = eng.Copy(ctx, id, dir, tar)
	_ = tar.Close()

	if err != nil {
		return fmt.Errorf("unpack the package: %w", err)
	}

	return nil
}

// imageCommand is what lambda-runtime-init runs in an Image function's
// container, and where: the image's ENTRYPOINT then its CMD, each replaced by
// the function's ImageConfig EntryPoint or Command when set, in its WORKDIR or
// the ImageConfig WorkingDirectory. lambda-runtime-init is the container's
// entrypoint: it runs its arguments as the runtime's bootstrap and takes the
// last one as the handler when there are two or more, which is what AWS's
// base images' /lambda-entrypoint.sh <handler> needs.
func imageCommand(ic container.ImageConfig, override lambdaapi.ImageConfig) ([]string, string) {
	entry := ic.Entrypoint
	if len(override.EntryPoint) > 0 {
		entry = override.EntryPoint
	}

	cmd := ic.Cmd
	if len(override.Command) > 0 {
		cmd = override.Command
	}

	dir := ic.WorkingDir
	if wd := str(override.WorkingDirectory); wd != "" {
		dir = wd
	}

	return append(slices.Clone(entry), cmd...), dir
}

// platformOf is the Docker platform of a Lambda architecture.
func platformOf(arch string) container.Platform {
	if arch == archARM {
		return container.Platform{OS: "linux", Arch: archARM}
	}

	return container.Platform{OS: "linux", Arch: "amd64"}
}

// imageOf is the image spec's function runs in: an Image function's own, or
// its runtime's.
func imageOf(spec *runSpec) (string, error) {
	if spec.image != "" {
		return spec.image, nil
	}

	return runtimeImage(spec.runtime)
}

// runtimeImage is the image a runtime's functions run in, as LocalStack's
// IMAGE_MAPPING names it: the runtime's family, then its version without
// the family's separator, nodejs's ".x" or go's.
func runtimeImage(runtime string) (string, error) {
	if !allRuntimes[runtime] {
		return "", errors.New("ValueError: Unsupported runtime " + runtime + "!")
	}

	// The two whose tag is not their version.
	if tag, ok := map[string]string{"go1.x": "go:1", "provided": "provided:alami"}[runtime]; ok {
		return imagePrefix + tag, nil
	}

	for _, family := range []string{"python", "nodejs", "java", "dotnet", "ruby", "provided."} {
		if version, ok := strings.CutPrefix(runtime, family); ok {
			version = strings.TrimSuffix(version, ".x")

			return imagePrefix + strings.TrimSuffix(family, ".") + ":" + version, nil
		}
	}

	return "", errors.New("ValueError: Unsupported runtime " + runtime + "!")
}

// invokeRequest is what lambda-runtime-init's /invoke takes.
type invokeRequest struct {
	InvokeID    string `json:"invoke-id"`
	FunctionARN string `json:"invoked-function-arn"`
	Payload     string `json:"payload"`
	TraceID     string `json:"trace-id"`
}

// interopClient posts invocations to lambda-runtime-init. It keeps no idle
// connection, so no goroutine waits on one between invocations.
var interopClient = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

// send runs one invocation in e and waits for its result, for at most the
// function's timeout and resultWait.
func (p *Provider) send(ctx context.Context, e *environment, req invokeRequest, timeout time.Duration) (result, error) {
	inv := &invocation{id: req.InvokeID, done: make(chan result, 1)}

	e.mu.Lock()
	e.current = inv
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.current = nil
		e.mu.Unlock()
	}()

	body, err := json.Marshal(req)
	if err != nil {
		return result{}, fmt.Errorf("encode the invocation: %w", err)
	}

	err = post(ctx, "http://"+e.addr+"/invoke", body)
	if err != nil {
		return result{}, err
	}

	wait := time.NewTimer(timeout + resultWait)
	defer wait.Stop()

	select {
	case r := <-inv.done:
		return r, nil
	case <-wait.C:
		return result{}, errors.New("lambda-runtime-init did not answer the invocation")
	case <-ctx.Done():
		return result{}, fmt.Errorf("wait for the invocation: %w", ctx.Err())
	case <-p.envs.stopping.Done():
		return result{}, errShutdown
	}
}

// post sends an invocation to lambda-runtime-init, again after a refused
// connection while the container's server comes up.
func post(ctx context.Context, url string, body []byte) error {
	backoff := invokeBackoff

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("make the invocation: %w", err)
		}

		req.Header.Set("Content-Type", "application/json")

		resp, err := interopClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode >= http.StatusBadRequest {
				return fmt.Errorf("send the invocation to %s: status %d", url, resp.StatusCode)
			}

			return nil
		}

		if attempt == invokeRetries || ctx.Err() != nil {
			return fmt.Errorf("send the invocation to %s: %w", url, err)
		}

		t := time.NewTimer(backoff)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()

			return fmt.Errorf("send the invocation: %w", ctx.Err())
		}

		backoff = min(backoff*backoffFactor, invokeBackoffMax)
	}
}
