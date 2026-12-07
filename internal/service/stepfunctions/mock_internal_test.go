package stepfunctions

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeMock writes a mock configuration of one machine "m" whose test case
// "tc" mocks state "S" with the response "r", of the steps given.
func writeMock(t *testing.T, path, steps string) {
	t.Helper()

	body := `{"StateMachines":{"m":{"TestCases":{"tc":{"S":"r"}}}},"MockedResponses":{"r":` + steps + `}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func Test_mockCase(t *testing.T) {
	cases := []struct {
		name, steps string
		calls       int
	}{
		{name: "one step", steps: `{"0":{"Return":1}}`, calls: 1},
		{
			name: "a range repeats its response", steps: `{"0":{"Return":1},"1-3":{"Throw":{"Error":"E","Cause":"c"}}}`,
			calls: 4,
		},
		{name: "keys are sorted", steps: `{"1":{"Return":2},"0":{"Return":1}}`, calls: 2},
		{name: "a gap is refused", steps: `{"0":{"Return":1},"2":{"Return":2}}`},
		{name: "not numbered from 0 is refused", steps: `{"1":{"Return":1}}`},
		{name: "a backward range is refused", steps: `{"0":{"Return":1},"3-1":{"Return":2}}`},
		{name: "both Return and Throw is refused", steps: `{"0":{"Return":1,"Throw":{"Error":"E","Cause":"c"}}}`},
		{name: "neither is refused", steps: `{"0":{}}`},
		// RawResponseModel checks which keys are there, so null counts.
		{name: "a null Return is accepted", steps: `{"0":{"Return":null}}`, calls: 1},
		{name: "a Return beside a null Throw is refused", steps: `{"0":{"Return":1,"Throw":null}}`},
		{name: "a null Throw builds no test case", steps: `{"0":{"Throw":null}}`},
		{name: "a Throw needs its Cause", steps: `{"0":{"Throw":{"Error":"E"}}}`},
		{name: "no steps is refused", steps: `{}`},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mock.json")
			writeMock(t, path, c.steps)

			p := New(func() Settings { return Settings{MockConfig: path} })
			mc, err := p.mockCase("m", "tc")

			if c.calls == 0 {
				require.Error(t, err)
				require.Contains(t, err.Error(), "Invalid mock test case name 'tc' for state machine 'm'.")

				return
			}

			require.NoError(t, err)
			require.NotNil(t, mc)

			responses, err := p.mock.config.testCase("m", "tc")
			require.NoError(t, err)

			calls := 0
			for _, r := range responses["S"] {
				calls += r.Calls
			}

			require.Equal(t, c.calls, calls)
		})
	}
}

func Test_mockCase_missing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mock.json")
	writeMock(t, path, `{"0":{"Return":1}}`)

	p := New(func() Settings { return Settings{MockConfig: path} })

	for _, names := range [][2]string{{"other", "tc"}, {"m", "other"}} {
		_, err := p.mockCase(names[0], names[1])
		require.Error(t, err, "%v", names)
	}

	_, err := New(nil).mockCase("m", "tc")
	require.Error(t, err, "no SFN_MOCK_CONFIG")

	_, err = New(func() Settings { return Settings{MockConfig: path + ".none"} }).mockCase("m", "tc")
	require.Error(t, err, "a file that is not there")
}

// A null Return answers null, and a null Throw that a test case does not use
// leaves the test cases that do not use it alone.
func Test_mockCase_null(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mock.json")
	body := `{"StateMachines":{"m":{"TestCases":{"tc":{"S":"r"},"bad":{"S":"t"}}}},` +
		`"MockedResponses":{"r":{"0":{"Return":null}},"t":{"0":{"Throw":null}}}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	p := New(func() Settings { return Settings{MockConfig: path} })

	_, err := p.mockCase("m", "tc")
	require.NoError(t, err)

	responses, err := p.mock.config.testCase("m", "tc")
	require.NoError(t, err)
	require.Len(t, responses["S"], 1)
	require.Nil(t, responses["S"][0].Return)
	require.False(t, responses["S"][0].Throw)

	_, err = p.mockCase("m", "bad")
	require.Error(t, err)
}

// The file is read again once it changes, as LocalStack reads it again.
func Test_mockCase_reloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mock.json")
	writeMock(t, path, `{"0":{"Return":1}}`)

	p := New(func() Settings { return Settings{MockConfig: path} })
	_, err := p.mockCase("m", "tc")
	require.NoError(t, err)

	writeMock(t, path, `{"5":{"Return":1}}`)
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))

	_, err = p.mockCase("m", "tc")
	require.Error(t, err)
}
