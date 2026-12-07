package stepfunctions

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// SFN_MOCK_CONFIG, LocalStack's local mocking: a StartExecution or
// StartSyncExecution whose state machine ARN ends in #<test case> runs with
// the responses the mock configuration file gives that test case, in place of
// the calls of the Task states it names.

// Settings are the configuration Step Functions reads on each call.
type Settings struct {
	// MockConfig is SFN_MOCK_CONFIG: the path of the mock configuration file,
	// "" for none.
	MockConfig string
}

// mockConfig is a mock configuration file as LocalStack's RawMockConfig reads
// it.
type mockConfig struct {
	StateMachines map[string]struct {
		TestCases map[string]map[string]string `json:"TestCases"`
	} `json:"StateMachines"`
	MockedResponses map[string]map[string]mockResponse `json:"MockedResponses"`
}

// mockResponse is one response of a mocked response: exactly one of the keys
// Return and Throw, as RawResponseModel checks key by key, so a null value
// counts. A Throw that is not null names its Error and Cause.
type mockResponse struct {
	Return jsontext.Value `json:"Return"`
	Throw  jsontext.Value `json:"Throw"`

	parsed *mockThrow
}

// mockThrow is the error a response fails its task with.
type mockThrow struct {
	Error *string `json:"Error"`
	Cause *string `json:"Cause"`
}

var errMockConfig = errors.New("mock configuration")

// check refuses a configuration RawMockConfig does not validate.
func (c *mockConfig) check() error {
	if c.StateMachines == nil || c.MockedResponses == nil {
		return fmt.Errorf("%w: StateMachines and MockedResponses are required", errMockConfig)
	}

	for name, m := range c.StateMachines {
		if m.TestCases == nil {
			return fmt.Errorf("%w: state machine %q has no TestCases", errMockConfig, name)
		}
	}

	for name, steps := range c.MockedResponses {
		for key, r := range steps {
			err := r.check()
			if err != nil {
				return fmt.Errorf("%w: response %q %q: %w", errMockConfig, name, key, err)
			}

			steps[key] = r
		}
	}

	return nil
}

// check refuses a response RawResponseModel does not validate, and reads its
// Throw.
func (r *mockResponse) check() error {
	if (len(r.Return) > 0) == (len(r.Throw) > 0) {
		return errors.New("must contain one of 'Return' or 'Throw'")
	}

	if len(r.Throw) == 0 || string(r.Throw) == "null" {
		return nil
	}

	var t mockThrow

	err := json.Unmarshal(r.Throw, &t)
	if err != nil {
		return fmt.Errorf("throw: %w", err)
	}

	if t.Error == nil || t.Cause == nil {
		return errors.New("throws no Error or Cause")
	}

	r.parsed = &t

	return nil
}

// mockFile is the mock configuration file last read, and the test cases built
// from it, kept until its path or modification time changes, as LocalStack's
// lru_cache keeps it.
type mockFile struct {
	mu       sync.Mutex
	path     string
	modified time.Time
	config   *mockConfig
	err      error
	cases    map[[2]string]*asl.MockCase
}

// testCase is the test case testCase of the state machine named machine in
// the file at path.
func (f *mockFile) testCase(path, machine, testCase string) (*asl.MockCase, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	c, err := f.load(path)
	if err != nil {
		return nil, err
	}

	key := [2]string{machine, testCase}
	if mc, ok := f.cases[key]; ok {
		return mc, nil
	}

	responses, err := c.testCase(machine, testCase)
	if err != nil {
		return nil, err
	}

	mc := asl.NewMockCase(responses)
	f.cases[key] = mc

	return mc, nil
}

// load is the configuration in the file at path, read again when it changed.
// It runs under f.mu.
func (f *mockFile) load(path string) (*mockConfig, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMockConfig, err)
	}

	if f.path == path && f.modified.Equal(info.ModTime()) {
		return f.config, f.err
	}

	f.path, f.modified, f.config, f.err, f.cases = path, info.ModTime(), nil, nil, map[[2]string]*asl.MockCase{}

	data, err := os.ReadFile(path) //nolint:gosec // the path is the operator's SFN_MOCK_CONFIG.
	if err != nil {
		f.err = fmt.Errorf("%w: %w", errMockConfig, err)

		return nil, f.err
	}

	var c mockConfig

	err = json.Unmarshal(data, &c)
	if err == nil {
		err = c.check()
	}

	if err != nil {
		f.err = fmt.Errorf("%w: %w", errMockConfig, err)

		return nil, f.err
	}

	f.config = &c

	return f.config, nil
}

// mockCase is the test case testCase of the state machine named machine. A
// configuration that cannot be read, or that does not define the test case,
// is InvalidName.
func (p *Provider) mockCase(machine, testCase string) (*asl.MockCase, error) {
	invalid := sfnapi.NewInvalidName("Invalid mock test case name '" + testCase + "' for state machine '" + machine +
		"'.Either the test case is not defined or the mock configuration file could not be loaded. " +
		"See logs for details.")

	path := p.settings().MockConfig
	if path == "" {
		return nil, invalid
	}

	mc, err := p.mock.testCase(path, machine, testCase)
	if err != nil {
		return nil, invalid
	}

	return mc, nil
}

// testCase is the responses of each state the test case mocks, in the order
// its calls get them.
func (c *mockConfig) testCase(machine, testCase string) (map[string][]asl.MockResponse, error) {
	m, ok := c.StateMachines[machine]
	if !ok {
		return nil, fmt.Errorf("%w: no state machine %q", errMockConfig, machine)
	}

	states, ok := m.TestCases[testCase]
	if !ok {
		return nil, fmt.Errorf("%w: no test case %q", errMockConfig, testCase)
	}

	out := make(map[string][]asl.MockResponse, len(states))

	for state, name := range states {
		list, err := c.responses(name)
		if err != nil {
			return nil, err
		}

		out[state] = list
	}

	return out, nil
}

// mockRange is a response with the calls it answers, from first to last.
type mockRange struct {
	first, last int
	response    asl.MockResponse
}

// responses is the mocked response name, in the order of the calls they
// answer: each range key ("0", "1-2") answers as many calls as it spans, and
// the ranges must follow on from 0 with no gap.
func (c *mockConfig) responses(name string) ([]asl.MockResponse, error) {
	steps := c.MockedResponses[name]
	if len(steps) == 0 {
		return nil, fmt.Errorf("%w: no definitions for mocked response %q", errMockConfig, name)
	}

	ranges := make([]mockRange, 0, len(steps))

	for key, step := range steps {
		first, last, err := mockRangeOf(key)
		if err != nil {
			return nil, err
		}

		r := mockRange{first: first, last: last}
		r.response.Calls = last - first + 1

		switch {
		case step.parsed != nil:
			r.response.Throw, r.response.Error, r.response.Cause = true, *step.parsed.Error, *step.parsed.Cause
		case len(step.Throw) > 0 || string(step.Return) == "null":
			// A null Throw or Return passes the file's check but builds no
			// response: LocalStack reads a null Return as no Return, then fails
			// on the missing Throw, so the test case's start fails on either.
			return nil, fmt.Errorf("%w: response %q %q is null", errMockConfig, name, key)
		default:
			v, err := asl.ParseJSON(string(step.Return))
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errMockConfig, err)
			}

			r.response.Return = v
		}

		ranges = append(ranges, r)
	}

	slices.SortFunc(ranges, func(a, b mockRange) int { return a.first - b.first })

	out := make([]asl.MockResponse, 0, len(ranges))
	next := 0

	for _, r := range ranges {
		if r.first != next {
			return nil, fmt.Errorf("%w: response %q is not numbered from %d", errMockConfig, name, next)
		}

		out = append(out, r.response)
		next = r.last + 1
	}

	return out, nil
}

// mockRangeOf reads a range key: one number, or two joined by '-', the second
// past the first.
func mockRangeOf(key string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(key), "-")
	if len(parts) > 2 { //nolint:mnd // a range is one or two numbers.
		return 0, 0, fmt.Errorf("%w: range %q", errMockConfig, key)
	}

	first, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("%w: range %q: %w", errMockConfig, key, err)
	}

	last := first
	if len(parts) == 2 { //nolint:mnd // a range is one or two numbers.
		last, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, 0, fmt.Errorf("%w: range %q: %w", errMockConfig, key, err)
		}
	}

	if first < 0 || last < 0 || (first != last && last < first+1) {
		return 0, 0, fmt.Errorf("%w: range %q", errMockConfig, key)
	}

	return first, last, nil
}
