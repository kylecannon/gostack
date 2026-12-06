package lambda

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_pyDumps(t *testing.T) {
	tests := []struct {
		name        string
		give        string
		giveCompact bool
		want        string
	}{
		{name: "spaced", give: `{"raise_error":1}`, want: `{"raise_error": 1}`},
		{name: "compact", give: `{"a": [1, 2]}`, giveCompact: true, want: `{"a":[1,2]}`},
		{name: "member order kept", give: `{"b":1,"a":{"d":[],"c":{}}}`, want: `{"b": 1, "a": {"d": [], "c": {}}}`},
		{name: "ascii escaped", give: `["é"," "]`, want: "[\"\\u00e9\", \"\\u2028\"]"},
		{name: "floats", give: `[1.0,1e5,2.50,1e16,1.5e-7,-0.0]`, want: `[1.0, 100000.0, 2.5, 1e+16, 1.5e-07, -0.0]`},
		{name: "scalars", give: `[true,false,null,"x"]`, want: `[true, false, null, "x"]`},
		{name: "a bare string", give: `"s"`, want: `"s"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dumps := pyDumps
			if tt.giveCompact {
				dumps = pyDumpsCompact
			}

			got, err := dumps([]byte(tt.give))
			require.NoError(t, err)
			require.Equal(t, tt.want, string(got))
		})
	}
}
