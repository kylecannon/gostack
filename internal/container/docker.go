package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"sync"

	cerrdefs "github.com/containerd/errdefs"
	containerapi "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ErrUnavailable is the error of a Docker that cannot be reached: no socket
// is mounted, or nothing answers on it.
var ErrUnavailable = errors.New("docker is not available")

// Docker is a client of one Docker daemon. It is safe for concurrent use.
type Docker struct {
	cli *client.Client

	// life ends at Close. A pull runs on it rather than on the call that
	// asked first, so a caller that goes away ends no other caller's wait.
	life context.Context //nolint:containedctx // the client's lifetime, which Close ends
	stop context.CancelFunc
	// pulling counts the pulls in flight, which Close waits for. It is added
	// to only under mu, while closed is false.
	pulling sync.WaitGroup

	// pulls is the pull in flight or done of each image and platform, so
	// concurrent first uses of an image pull it once.
	mu     sync.Mutex
	closed bool
	pulls  map[string]*pull
}

// pull is one image pull: done closes when it ends, with err its outcome.
type pull struct {
	done chan struct{}
	err  error
	// forced marks a pull that skips the inspect (pullAlways).
	forced bool
}

// fetch brings an image for a platform to the daemon: pull or pullAlways.
type fetch func(ctx context.Context, image string, platform Platform) error

// errClosed is a pull asked for after Close.
var errClosed = errors.New("the docker client is closed")

// platformInspectAPI is the first Engine API version whose image inspect
// takes a platform.
const platformInspectAPI = "1.49"

// Connect returns a client of the daemon DOCKER_HOST names, or of the socket
// at /var/run/docker.sock. It answers ErrUnavailable when the daemon does not
// answer a ping.
func Connect(ctx context.Context) (*Docker, error) {
	return dial(ctx, client.FromEnv)
}

// dial is Connect with the client's options.
func dial(ctx context.Context, opts ...client.Opt) (*Docker, error) {
	cli, err := client.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	_, err = cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		_ = cli.Close()

		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	life, stop := context.WithCancel(context.Background())

	return &Docker{cli: cli, life: life, stop: stop, pulls: map[string]*pull{}}, nil
}

// Close ends the pulls in flight, waits for them and lets go of the client's
// connections.
func (d *Docker) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()

	d.stop()
	d.pulling.Wait()

	_ = d.cli.Close()
}

// Platform is an os/arch pair, as "linux/arm64", with an optional variant,
// as "linux/arm/v7".
type Platform struct {
	OS, Arch, Variant string
}

// String is the platform as Docker writes it.
func (p Platform) String() string {
	if p.Variant != "" {
		return p.OS + "/" + p.Arch + "/" + p.Variant
	}

	return p.OS + "/" + p.Arch
}

func (p Platform) oci() *ocispec.Platform {
	if p.OS == "" {
		return nil
	}

	return &ocispec.Platform{OS: p.OS, Architecture: p.Arch, Variant: p.Variant}
}

// EnsureImage pulls image for platform unless the daemon has it. Concurrent
// calls for one image and platform share one pull, which runs apart from any
// one caller: each waits for it until its own ctx ends. A failed pull is
// tried again by the next call.
func (d *Docker) EnsureImage(ctx context.Context, image string, platform Platform) error {
	key := pullKey(image, platform)

	d.mu.Lock()

	if d.closed {
		d.mu.Unlock()

		return errClosed
	}

	p := d.pulls[key]
	if p == nil {
		p = d.launch(key, image, platform, &pull{done: make(chan struct{})}, d.pull)
	}

	d.mu.Unlock()

	return p.wait(ctx, image)
}

// pullKey names the pull of image for platform.
func pullKey(image string, platform Platform) string {
	return image + "|" + platform.String()
}

// Create creates the container spec describes and returns its id.
func (d *Docker) Create(ctx context.Context, spec Spec) (string, error) {
	config, host, err := createConfig(spec)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", spec.Name, err)
	}

	opts := client.ContainerCreateOptions{
		Name: spec.Name, Config: config, HostConfig: host, Platform: spec.Platform.oci(),
	}

	res, err := d.cli.ContainerCreate(ctx, opts)
	if cerrdefs.IsNotFound(err) {
		// The image went after it was pulled, by docker rmi for one, or below
		// API 1.49 the tag holds another platform's image, which the inspect
		// cannot tell apart: pull it again without the inspect and create
		// once more, as LocalStack pulls before every first use.
		err = d.Repull(ctx, spec.Image, spec.Platform)
		if err == nil {
			res, err = d.cli.ContainerCreate(ctx, opts)
		}
	}

	if err != nil {
		return "", fmt.Errorf("create %s: %w", spec.Name, err)
	}

	return res.ID, nil
}

// ImageConfig is what an image runs when a container of it overrides nothing.
type ImageConfig struct {
	Entrypoint []string
	Cmd        []string
	WorkingDir string
}

// ErrNoImage is an image the daemon does not have.
var ErrNoImage = errors.New("no such image")

// ImageConfig reads the entrypoint, command and working directory of an
// image the daemon has, and fails with ErrNoImage for one it lacks.
func (d *Docker) ImageConfig(ctx context.Context, image string) (ImageConfig, error) {
	res, err := d.cli.ImageInspect(ctx, image)
	if cerrdefs.IsNotFound(err) {
		return ImageConfig{}, fmt.Errorf("inspect %s: %w: %w", image, ErrNoImage, err)
	}

	if err != nil {
		return ImageConfig{}, fmt.Errorf("inspect %s: %w", image, err)
	}

	if res.Config == nil {
		return ImageConfig{}, nil
	}

	return ImageConfig{
		Entrypoint: res.Config.Entrypoint, Cmd: res.Config.Cmd, WorkingDir: res.Config.WorkingDir,
	}, nil
}

// Copy extracts the tar stream content into the container at dir.
func (d *Docker) Copy(ctx context.Context, id, dir string, content io.Reader) error {
	_, err := d.cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: dir, Content: content})
	if err != nil {
		return fmt.Errorf("copy into %s: %w", id, err)
	}

	return nil
}

// Start starts a created container.
func (d *Docker) Start(ctx context.Context, id string) error {
	_, err := d.cli.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if err != nil {
		return fmt.Errorf("start %s: %w", id, err)
	}

	return nil
}

// Remove removes a container, running or not, with its anonymous volumes.
// A container that is already gone is not an error.
func (d *Docker) Remove(ctx context.Context, idOrName string) error {
	_, err := d.cli.ContainerRemove(ctx, idOrName, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove %s: %w", idOrName, err)
	}

	return nil
}

// Endpoint is a container as another container on one of its networks
// reaches it.
type Endpoint struct {
	// Name is the container's name, without Docker's leading slash.
	Name string
	// Network is the network the address is on.
	Network string
	// IP is the container's address on Network.
	IP string
	// Port is the port a service in the container listens on, when it is
	// not the one the caller knows. Docker leaves it zero.
	Port int
}

// Inspect returns how a container is reached on network, or on its first
// network when network is empty.
func (d *Docker) Inspect(ctx context.Context, idOrName, networkName string) (Endpoint, error) {
	res, err := d.cli.ContainerInspect(ctx, idOrName, client.ContainerInspectOptions{})
	if err != nil {
		return Endpoint{}, fmt.Errorf("inspect %s: %w", idOrName, err)
	}

	c := res.Container
	out := Endpoint{Name: strings.TrimPrefix(c.Name, "/"), Network: networkName}

	if c.NetworkSettings == nil {
		return out, fmt.Errorf("inspect %s: no network settings", idOrName)
	}

	var ep *network.EndpointSettings
	if networkName != "" {
		ep = c.NetworkSettings.Networks[networkName]
	} else {
		out.Network, ep = firstNetwork(c)
	}

	if ep == nil {
		return out, fmt.Errorf("inspect %s: not on the network %q", idOrName, networkName)
	}

	out.IP = addr(ep.IPAddress)

	return out, nil
}

// Repull pulls image for platform without the inspect, for an image that went
// after EnsureImage remembered its pull, sharing a forced pull in flight. A
// pull that is not forced, or has finished, is replaced in the same hold of
// d.mu that looks it up, so a create that found no image never waits on an
// inspect that answers with another platform's image; the callers of the
// replaced pull still get its outcome.
func (d *Docker) Repull(ctx context.Context, image string, platform Platform) error {
	key := pullKey(image, platform)

	d.mu.Lock()

	if d.closed {
		d.mu.Unlock()

		return errClosed
	}

	p := d.pulls[key]
	if p == nil || !p.forced || p.finished() {
		p = d.launch(key, image, platform, &pull{done: make(chan struct{}), forced: true}, d.pullAlways)
	}

	d.mu.Unlock()

	return p.wait(ctx, image)
}

// launch starts p, a pull of image for platform with fetch, on d.life, as the
// pull of key, and returns it. A failed pull is forgotten, so the next caller
// tries again. The caller holds d.mu.
func (d *Docker) launch(key, image string, platform Platform, p *pull, fetch fetch) *pull {
	d.pulls[key] = p

	d.pulling.Go(func() {
		p.err = fetch(d.life, image, platform)
		if p.err != nil {
			d.forget(key, p)
		}

		close(p.done)
	})

	return p
}

// wait waits for p until ctx ends.
func (p *pull) wait(ctx context.Context, image string) error {
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return fmt.Errorf("wait for the pull of %s: %w", image, ctx.Err())
	}
}

// finished reports whether p has ended.
func (p *pull) finished() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// forget drops p as the pull of key, so the next EnsureImage asks the daemon
// again.
func (d *Docker) forget(key string, p *pull) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.pulls[key] == p {
		delete(d.pulls, key)
	}
}

// pull pulls image unless the daemon has it for platform. A daemon older
// than API 1.49 inspects an image without a platform, and so does every
// daemon for a platform without both an OS and an architecture, which its
// inspect refuses; there an image of another platform counts as present until
// a create fails and Create pulls with pullAlways.
func (d *Docker) pull(ctx context.Context, image string, platform Platform) error {
	var opts []client.ImageInspectOption
	if p := platform.oci(); p != nil && p.OS != "" && p.Architecture != "" &&
		!versions.LessThan(d.cli.ClientVersion(), platformInspectAPI) {
		opts = append(opts, client.ImageInspectWithPlatform(p))
	}

	_, err := d.cli.ImageInspect(ctx, image, opts...)
	if err == nil {
		return nil
	}

	if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect %s: %w", image, err)
	}

	return d.pullAlways(ctx, image, platform)
}

// pullAlways pulls image for platform whatever the daemon has; the pull takes
// the platform on every API version.
func (d *Docker) pullAlways(ctx context.Context, image string, platform Platform) error {
	pullOpts := client.ImagePullOptions{}
	if p := platform.oci(); p != nil {
		pullOpts.Platforms = []ocispec.Platform{*p}
	}

	resp, err := d.cli.ImagePull(ctx, image, pullOpts)
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}

	err = resp.Wait(ctx)
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}

	return nil
}

// firstNetwork is the container's network that comes first: the one its
// network mode names, or the first by name.
func firstNetwork(c containerapi.InspectResponse) (string, *network.EndpointSettings) {
	if c.HostConfig != nil {
		mode := string(c.HostConfig.NetworkMode)
		if ep := c.NetworkSettings.Networks[mode]; ep != nil {
			return mode, ep
		}
	}

	name := ""
	for n := range c.NetworkSettings.Networks {
		if name == "" || n < name {
			name = n
		}
	}

	return name, c.NetworkSettings.Networks[name]
}

// addr is an address as text, empty when it is not valid.
func addr(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}

	return a.String()
}
