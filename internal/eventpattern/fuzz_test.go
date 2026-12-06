package eventpattern_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kylecannon/gostack/internal/eventpattern"
)

// FuzzCompile feeds (pattern, event) pairs through Compile and Match. Compile
// never panics and refuses only with *eventpattern.Error; a pattern it
// accepts compiles again to the same answers, and never makes Match panic,
// whatever the event: the event decoded when it is JSON, otherwise its text.
// The seed corpus in testdata/fuzz/FuzzCompile holds the patterns and events
// of testdata/localstack-templates.json, LocalStack's event pattern
// templates.
func FuzzCompile(f *testing.F) {
	f.Add(`{"body": {"keep": [true]}}`, `{"body": {"keep": true}}`)
	f.Add(`{"$or": [{"a": [{"numeric": [">", 0, "<=", 5]}]}, {"b": [{"prefix": "x"}]}]}`, `{"a": 3, "b": "xy"}`)
	f.Fuzz(func(t *testing.T, pattern, event string) {
		p, err := eventpattern.Compile(pattern)
		if err != nil {
			if !errors.As(err, new(*eventpattern.Error)) {
				t.Fatalf("Compile(%q) = %T %v, want *eventpattern.Error", pattern, err, err)
			}

			return
		}

		again, err := eventpattern.Compile(pattern)
		if err != nil {
			t.Fatalf("Compile(%q) refused the second time what it accepted the first: %v", pattern, err)
		}

		var decoded any = event
		if json.Unmarshal([]byte(event), &decoded) != nil {
			decoded = event
		}

		if p.Match(decoded) != again.Match(decoded) {
			t.Fatalf("Compile(%q) twice matched %q differently", pattern, event)
		}

		p.Match(nil)
		p.Match([]any{decoded, decoded})
	})
}
