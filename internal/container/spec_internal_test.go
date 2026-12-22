package container

import (
	"net/netip"
	"testing"

	containerapi "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_createConfig: every field of a Spec reaches the container or host
// configuration Docker takes, and two bindings of one port share it.
func Test_createConfig(t *testing.T) {
	config, host, err := createConfig(Spec{
		Name: "fn", Image: "img", Entrypoint: []string{"/init"}, Cmd: []string{"/run", "h"}, WorkingDir: "/w",
		Env:    []string{"A=1"},
		Labels: map[string]string{"k": "v"}, Network: "net", User: "1000", Privileged: true,
		ExtraHosts: []string{"db:10.0.0.9"}, DNS: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		Ulimits: []Ulimit{{Name: "nofile", Soft: 1024, Hard: 2048}}, Binds: []string{"/host:/ctr"},
		Ports: []PortBinding{
			{HostPort: "8080", ContainerPort: 80, Protocol: "tcp"},
			{HostPort: "8081", ContainerPort: 80, Protocol: "tcp"},
			{HostPort: "9000-9001", ContainerPort: 53, Protocol: "udp"},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, "img", config.Image)
	assert.Equal(t, []string{"/init"}, config.Entrypoint)
	assert.Equal(t, []string{"/run", "h"}, config.Cmd)
	assert.Equal(t, "/w", config.WorkingDir)
	assert.Equal(t, []string{"A=1"}, config.Env)
	assert.Equal(t, map[string]string{"k": "v"}, config.Labels)
	assert.Equal(t, "1000", config.User)

	assert.Equal(t, containerapi.NetworkMode("net"), host.NetworkMode)
	assert.True(t, host.Privileged)
	assert.Equal(t, []string{"db:10.0.0.9"}, host.ExtraHosts)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.2")}, host.DNS)
	assert.Equal(t, []string{"/host:/ctr"}, host.Binds)
	assert.Equal(t, []*containerapi.Ulimit{{Name: "nofile", Soft: 1024, Hard: 2048}}, host.Ulimits)

	tcp80 := network.MustParsePort("80/tcp")
	udp53 := network.MustParsePort("53/udp")

	assert.Equal(t, network.PortSet{tcp80: {}, udp53: {}}, config.ExposedPorts)
	assert.Equal(t, network.PortMap{
		tcp80: {{HostPort: "8080"}, {HostPort: "8081"}},
		udp53: {{HostPort: "9000-9001"}},
	}, host.PortBindings)
}

// Test_createConfig_empty: a Spec without ports exposes none, and a port
// without a protocol is an error.
func Test_createConfig_empty(t *testing.T) {
	config, host, err := createConfig(Spec{Image: "img"})
	require.NoError(t, err)
	assert.Nil(t, config.ExposedPorts)
	assert.Nil(t, host.PortBindings)

	_, _, err = createConfig(Spec{Ports: []PortBinding{{HostPort: "1", ContainerPort: 1}}})
	require.Error(t, err)
}

// TestPlatform: a platform is written and sent to Docker with its variant;
// the zero platform is none.
func TestPlatform(t *testing.T) {
	p := Platform{OS: arm.OS, Arch: "arm", Variant: "v7"}
	assert.Equal(t, "linux/arm/v7", p.String())
	assert.Equal(t, "v7", p.oci().Variant)
	assert.Equal(t, "linux/s390x", Platform{OS: arm.OS, Arch: "s390x"}.String())
	assert.Nil(t, Platform{}.oci())
}
