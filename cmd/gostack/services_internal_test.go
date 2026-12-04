package main

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_providers_bind(t *testing.T) {
	var bound []http.Handler

	calling := registration("calling")
	calling.Bind = func(h http.Handler) { bound = append(bound, h) }

	gateway := http.NewServeMux()

	p := &providers{regs: []service.Registration{registration("alone"), calling}}
	p.bind(gateway)

	require.Len(t, bound, 1, "the service that calls others is bound once, the other is skipped")
	assert.Same(t, gateway, bound[0])
}

// Test_registrations_persistVersioned checks that every service whose state is
// saved declares its snapshot version, so a file a newer gostack wrote is left
// alone, and has the frozen version 1 fixture its tests restore.
func Test_registrations_persistVersioned(t *testing.T) {
	cfg, err := config.Load()
	require.NoError(t, err)

	fixtures := map[string]string{
		"dynamodbstreams": "../../internal/service/dynamodb/testdata/snapshot-v1-streams.streams.json",
	}

	for _, reg := range newProviders(cfg, func(string) {}).regs {
		if reg.Persist == nil {
			continue
		}

		name := reg.Metadata.Name
		_, ok := reg.Persist.(persist.Versioned)
		assert.True(t, ok, "%s implements persist.Versioned", name)

		fixture, ok := fixtures[name]
		if !ok {
			fixture = "../../internal/service/" + name + "/testdata/snapshot-v1.json"
		}

		assert.FileExists(t, fixture, "%s has a version 1 fixture", name)
		assert.FileExists(t, filepath.Join(filepath.Dir(filepath.Dir(fixture)), "snapshot-keys_internal_test.go"),
			"%s checks that its fixture holds every member of its snapshot types", name)
	}
}

func Test_registrations_bindS3(t *testing.T) {
	cfg, err := config.Load()
	require.NoError(t, err)

	var found bool

	for _, reg := range newProviders(cfg, func(string) {}).regs {
		if reg.Metadata.Name == s3Service {
			found = true

			assert.NotNil(t, reg.Bind, "S3 delivers its notifications through the gateway")
		}
	}

	require.True(t, found, "S3 is registered")
}
