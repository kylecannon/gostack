package eventpattern_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/kylecannon/gostack/internal/eventpattern"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// template is one of LocalStack's event pattern templates
// (tests/aws/services/events/event_pattern_templates at 8b9a79f) with the
// answer LocalStack's own event_rule_engine gave for it: a match, or the
// message Compile refused it with.
type template struct {
	Pattern string `json:"pattern"`
	Event   any    `json:"event"`
	Match   *bool  `json:"match"`
	Error   string `json:"error"`
}

// orPattern matches an event with a 1 or with b 2.
const orPattern = `{"$or":[{"a":[1]},{"b":[2]}]}`

func Test_Pattern(t *testing.T) {
	raw, err := os.ReadFile("testdata/localstack-templates.json")
	require.NoError(t, err)

	var templates map[string]template
	require.NoError(t, json.Unmarshal(raw, &templates))
	require.NotEmpty(t, templates)

	for name, tt := range templates {
		t.Run(name, func(t *testing.T) {
			p, err := eventpattern.Compile(tt.Pattern)
			if tt.Error != "" {
				require.Error(t, err)
				assert.Equal(t, tt.Error, err.Error())

				var refused *eventpattern.Error
				assert.ErrorAs(t, err, &refused)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, tt.Match)
			assert.Equal(t, *tt.Match, p.Match(tt.Event))
		})
	}
}

func Test_Compile(t *testing.T) {
	tests := []struct {
		name      string
		givePat   string
		wantError string
	}{
		{name: "not json", givePat: "{", wantError: "Event pattern is not valid. Reason: Filter is not valid JSON"},
		{name: "not an object", givePat: "[1]", wantError: "Event pattern is not valid. Reason: Filter is not an object"},
		{name: "empty object", givePat: "{}"},
		{name: "or of objects", givePat: orPattern},
		{
			name: "or of scalars", givePat: `{"$or":[1,2]}`,
			wantError: "Event pattern is not valid. Reason: Only JSON object is allowed in array of $or relationship.",
		},
		{
			name: "two keys in one expression", givePat: `{"a":[{"prefix":"x","suffix":"y"}]}`,
			wantError: "Event pattern is not valid. Reason: Only one key allowed in match expression",
		},
		{
			name: "numeric bottom above top", givePat: `{"a":[{"numeric":[">",5,"<",1]}]}`,
			wantError: "Event pattern is not valid. Reason: Bottom must be less than top",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := eventpattern.Compile(tt.givePat)
			if tt.wantError == "" {
				require.NoError(t, err)

				return
			}

			require.EqualError(t, err, tt.wantError)
		})
	}
}

func Test_Match(t *testing.T) {
	tests := []struct {
		name      string
		givePat   string
		giveEvent string
		wantMatch bool
	}{
		{name: "empty pattern", givePat: `{}`, giveEvent: `{"a":1}`, wantMatch: true},
		{name: "not an object", givePat: `{}`, giveEvent: `[1]`, wantMatch: false},
		{name: "number equals integer", givePat: `{"body":{"n":[1]}}`, giveEvent: `{"body":{"n":1.0}}`, wantMatch: true},
		{name: "list element", givePat: `{"a":["x"]}`, giveEvent: `{"a":["y","x"]}`, wantMatch: true},
		{name: "missing key", givePat: `{"a":["x"]}`, giveEvent: `{"b":"x"}`, wantMatch: false},
		{name: "exists false", givePat: `{"a":[{"exists":false}]}`, giveEvent: `{"b":"x"}`, wantMatch: true},
		{name: "or second branch", givePat: orPattern, giveEvent: `{"b":2}`, wantMatch: true},
		{name: "or neither branch", givePat: orPattern, giveEvent: `{"b":3}`, wantMatch: false},
		{
			name: "numeric range", givePat: `{"n":[{"numeric":[">",0,"<=",5]}]}`,
			giveEvent: `{"n":5}`, wantMatch: true,
		},
		{
			name: "prefix ignoring case", givePat: `{"s":[{"prefix":{"equals-ignore-case":"AB"}}]}`,
			giveEvent: `{"s":"abc"}`, wantMatch: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := eventpattern.Compile(tt.givePat)
			require.NoError(t, err)

			var event any
			require.NoError(t, json.Unmarshal([]byte(tt.giveEvent), &event))

			assert.Equal(t, tt.wantMatch, p.Match(event))
		})
	}
}
