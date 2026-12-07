package container

import (
	"fmt"
	"net/netip"

	containerapi "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// Spec is a container to create.
type Spec struct {
	Name       string
	Image      string
	Platform   Platform
	Entrypoint []string
	// Cmd is the arguments of the entrypoint; nil is none, not the image's,
	// once Entrypoint is set.
	Cmd []string
	// WorkingDir is the directory the entrypoint runs in; empty is the
	// image's.
	WorkingDir string
	Env        []string
	Labels     map[string]string
	// Network is the network the container joins; empty is the default
	// bridge.
	Network string
	// User runs the entrypoint; empty is the image's.
	User string
	// Privileged gives the container extended privileges.
	Privileged bool
	// ExtraHosts are host:ip lines added to the container's /etc/hosts.
	ExtraHosts []string
	// DNS is the name servers the container uses; empty is Docker's.
	DNS []netip.Addr
	// Ulimits are the container's resource limits.
	Ulimits []Ulimit
	// Binds are bind mounts, host-path:container-path[:options], as
	// docker run -v takes them.
	Binds []string
	// Ports publishes container ports on the host.
	Ports []PortBinding
}

// Ulimit is one resource limit, as docker run --ulimit sets it.
type Ulimit struct {
	Name       string
	Soft, Hard int64
}

// PortBinding publishes a container port on the host: HostPort is a port or
// a range, first-last.
type PortBinding struct {
	HostPort      string
	ContainerPort uint16
	// Protocol is tcp, udp or sctp.
	Protocol string
}

// createConfig is the container and host configuration of spec.
func createConfig(spec Spec) (*containerapi.Config, *containerapi.HostConfig, error) {
	config := &containerapi.Config{
		Image: spec.Image, Entrypoint: spec.Entrypoint, Cmd: spec.Cmd, WorkingDir: spec.WorkingDir, Env: spec.Env,
		Labels: spec.Labels, User: spec.User,
	}
	host := &containerapi.HostConfig{
		NetworkMode: containerapi.NetworkMode(spec.Network), Privileged: spec.Privileged,
		ExtraHosts: spec.ExtraHosts, DNS: spec.DNS, Binds: spec.Binds,
	}

	for _, u := range spec.Ulimits {
		host.Ulimits = append(host.Ulimits, &containerapi.Ulimit{Name: u.Name, Soft: u.Soft, Hard: u.Hard})
	}

	for _, b := range spec.Ports {
		port, ok := network.PortFrom(b.ContainerPort, network.IPProtocol(b.Protocol))
		if !ok {
			return nil, nil, fmt.Errorf("port %d has no protocol", b.ContainerPort)
		}

		if config.ExposedPorts == nil {
			config.ExposedPorts = network.PortSet{}
			host.PortBindings = network.PortMap{}
		}

		config.ExposedPorts[port] = struct{}{}
		host.PortBindings[port] = append(host.PortBindings[port], network.PortBinding{HostPort: b.HostPort})
	}

	return config, host, nil
}
