package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_parseCPUModel(t *testing.T) {
	tests := []struct{ name, give, want string }{
		{
			"x86", "processor\t: 0\nmodel name\t: AMD EPYC 7763  64-Core Processor\nprocessor\t: 1\nmodel name\t: other\n",
			"AMD EPYC 7763 64-Core Processor",
		},
		{
			// What OrbStack on Apple silicon reports.
			"arm without a name", "processor\t: 0\nBogoMIPS\t: 48.00\nCPU implementer\t: 0x61\nCPU part\t: 0x000\n",
			"arm implementer 0x61 part 0x000",
		},
		{"board model", "processor: 0\nModel\t: Raspberry Pi 5\n", "Raspberry Pi 5"},
		{"none", "processor: 0\n", ""},
		{"empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseCPUModel(tt.give))
		})
	}
}

func Test_fingerprint_String_names_the_CPU_only_when_known(t *testing.T) {
	assert.NotContains(t, hostA.String(), "CPU ")

	withCPU := hostA
	withCPU.CPUModel = "AMD EPYC 7763"
	assert.Contains(t, withCPU.String(), ", CPU AMD EPYC 7763")
}

func Test_compare_does_not_compare_different_CPU_models(t *testing.T) {
	cell := testCell(cellID, 800, 60000, 2700, 50*bytesPerMiB)
	epyc, xeon := hostA, hostA
	epyc.CPUModel = "AMD EPYC 7763"
	xeon.CPUModel = "Intel Xeon"

	for _, tt := range []struct {
		name       string
		base, head fingerprint
	}{
		{"two models", xeon, epyc},
		{"base without a model", hostA, epyc},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			err := compareReports(t.Context(), testReport(tt.base, cell), testReport(tt.head, cell), acceptedSet{}, &out)
			require.NoError(t, err)
			assert.Contains(t, out.String(), "Not compared")
			assert.Contains(t, out.String(), "CPU AMD EPYC 7763")
		})
	}

	var out bytes.Buffer

	require.NoError(t, compareReports(t.Context(), testReport(epyc, cell), testReport(epyc, cell), acceptedSet{}, &out))
	assert.NotContains(t, out.String(), "Not compared")
}

// Test_fingerprint_JSON_leaves_out_an_empty_CPU_model: the scheduled workflow
// names its baseline with jq's `.cpu_model // "nocpu"`, which only falls back
// when the key is absent. An empty string would name the baseline with nothing
// after the dash and print ", CPU " with no model. A result written before the
// field existed loads with no model.
func Test_fingerprint_JSON_leaves_out_an_empty_CPU_model(t *testing.T) {
	host := hostA

	raw, err := json.Marshal(host)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "cpu_model")

	var legacy fingerprint

	require.NoError(t, json.Unmarshal(raw, &legacy))
	assert.Equal(t, hostA, legacy)
	assert.Empty(t, legacy.CPUModel)

	host.CPUModel = "Intel Xeon"
	raw, err = json.Marshal(host)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"cpu_model":"Intel Xeon"`)
}
