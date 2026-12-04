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
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ErrUnavailable is the error of a Docker that cannot be reached: no socket
// is mounted, or nothing answers on it.
var ErrUnavailable = errors.New("docker is not available")

// Docker is a client of one Docker daemon. It is safe for concurrent use.
type Docker struct {
	cli *client.Client

	// pulls is the pull in flight or done of each image and platform, so
	// concurrent first uses of an image pull it once.
	mu    sync.Mutex
	pulls map[string]*pull
}

// pull is one image pull: done closes when it ends, with err its outcome.
type pull struct {
	done chan struct{}
	err  error
}

// Connect returns a client of the daemon DOCKER_HOST names, or of the socket
// at /var/run/docker.sock. It answers ErrUnavailable when the daemon does not
// answer a ping.
func Connect(ctx context.Context) (*Docker, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	_, err = cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		_ = cli.Close()

		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	return &Docker{cli: cli, pulls: map[string]*pull{}}, nil
}

// Close lets go of the client's connections.
func (d *Docker) Close() {
	_ = d.cli.Close()
}

// Platform is an os/arch pair, as "linux/arm64".
type Platform struct {
	OS, Arch string
}

// String is the platform as Docker writes it.
func (p Platform) String() string {
	return p.OS + "/" + p.Arch
}

func (p Platform) oci() *ocispec.Platform {
	if p.OS == "" {
		return nil
	}

	return &ocispec.Platform{OS: p.OS, Architecture: p.Arch}
}

// EnsureImage pulls image for platform unless the daemon has it. Concurrent
// calls for one image and platform share one pull; a failed pull is tried
// again by the next call.
func (d *Docker) EnsureImage(ctx context.Context, image string, platform Platform) error {
	key := image + "|" + platform.String()

	d.mu.Lock()

	p := d.pulls[key]
	if p == nil {
		p = &pull{done: make(chan struct{})}
		d.pulls[key] = p
		d.mu.Unlock()

		p.err = d.pull(ctx, image, platform)
		if p.err != nil {
			d.mu.Lock()
			delete(d.pulls, key)
			d.mu.Unlock()
		}

		close(p.done)

		return p.err
	}

	d.mu.Unlock()

	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return fmt.Errorf("wait for the pull of %s: %w", image, ctx.Err())
	}
}

// Spec is a container to create.
type Spec struct {
	Name       string
	Image      string
	Platform   Platform
	Entrypoint []string
	Env        []string
	Labels     map[string]string
	// Network is the network the container joins; empty is the default
	// bridge.
	Network string
}

// Create creates the container spec describes and returns its id.
func (d *Docker) Create(ctx context.Context, spec Spec) (string, error) {
	opts := client.ContainerCreateOptions{
		Name: spec.Name,
		Config: &containerapi.Config{
			Image: spec.Image, Entrypoint: spec.Entrypoint, Env: spec.Env, Labels: spec.Labels,
		},
		HostConfig: &containerapi.HostConfig{NetworkMode: containerapi.NetworkMode(spec.Network)},
		Platform:   spec.Platform.oci(),
	}

	res, err := d.cli.ContainerCreate(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", spec.Name, err)
	}

	return res.ID, nil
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

// pull pulls image unless the daemon has it for platform.
func (d *Docker) pull(ctx context.Context, image string, platform Platform) error {
	var opts []client.ImageInspectOption
	if p := platform.oci(); p != nil {
		opts = append(opts, client.ImageInspectWithPlatform(p))
	}

	_, err := d.cli.ImageInspect(ctx, image, opts...)
	if err == nil {
		return nil
	}

	if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect %s: %w", image, err)
	}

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
