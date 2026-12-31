package asl

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_VariableReferences(t *testing.T) {
	cases := []struct {
		name, definition string
		want             map[string][]string
	}{
		{
			name:       "none",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Assign":{"x":1},"End":true}}}`,
		},
		{
			name: "choice and template",
			definition: `{"StartAt":"C","States":{"C":{"Type":"Choice","Choices":[{"Variable":"$guess",
				"StringEqualsPath":"$answer","Next":"W"}],"Default":"W"},
				"W":{"Type":"Pass","Assign":{"guess.$":"$answer.x[0]","lit":"$notRead"},"Result":{"r.$":"$no"},"End":true}}}`,
			want: map[string][]string{"C": {"answer", "guess"}, "W": {"answer"}},
		},
		{
			name: "intrinsic arguments, quoted text left out",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Parameters":{"a.$":
				"States.Format('{} $quoted', States.MathAdd($b, $a), $.path, $$.Execution.Id, $a)"},"End":true}}}`,
			want: map[string][]string{"P": {"a", "b"}},
		},
		{
			name: "nested programs",
			definition: `{"StartAt":"M","States":{"M":{"Type":"Map","MaxConcurrencyPath":"$max",
				"ItemReader":{"ReaderConfig":{"MaxItemsPath":"$items"}},
				"ItemProcessor":{"StartAt":"I","States":{"I":{"Type":"Pass","InputPath":"$in","End":true}}},"Next":"P"},
				"P":{"Type":"Parallel","Branches":[{"StartAt":"B","States":{"B":{"Type":"Wait","SecondsPath":"$s","End":true}}}],
				"End":true}}}`,
			want: map[string][]string{"M": {"items", "max"}, "I": {"in"}, "B": {"s"}},
		},
		{
			name:       "escaped dollar",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Parameters":{"x.$":"\u0024a"},"End":true}}}`,
			want:       map[string][]string{"P": {"a"}},
		},
		{
			name:       "escaped name",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Parameters":{"x.$":"$\u0062"},"End":true}}}`,
			want:       map[string][]string{"P": {"b"}},
		},
		{
			name: "paths and context only",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass",
				"Parameters":{"x.$":"$.a","y.$":"$$.Execution.Id"},"End":true}}}`,
		},
		{
			name: "JSONata expressions and literals",
			definition: `{"QueryLanguage":"JSONata","StartAt":"C","States":{"C":{"Type":"Choice","Choices":[
				{"Condition":"{% $guess = $answer %}","Assign":{"x":"{% $guess %}"},"Next":"P"}],"Default":"P"},
				"P":{"Type":"Pass","Output":{"a.$":"$x","InputPath":"$y"},"End":true}}}`,
		},
		{
			name: "both languages",
			definition: `{"StartAt":"A","States":{
				"A":{"Type":"Pass","QueryLanguage":"JSONata","Output":{"a.$":"$x"},"Next":"M"},
				"M":{"Type":"Map","QueryLanguage":"JSONata","Items":"{% $list %}","ItemProcessor":{
					"StartAt":"I","States":{"I":{"Type":"Pass","InputPath":"$in","End":true}}},"End":true}}}`,
			want: map[string][]string{"I": {"in"}},
		},
		{name: "not JSON", definition: `{`},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, VariableReferences(c.definition))
		})
	}
}

func FuzzVariableReferences(f *testing.F) {
	for _, seed := range []string{
		`{"States":{"P":{"InputPath":"$v"}}}`,
		`{"States":{"P":{"Parameters":{"a.$":"States.Format('$x', $y)"}}}}`,
		`{"States":{"P":{"Branches":[{"States":{"Q":{"Variable":"$"}}}]}}}`,
		`{"States":{"P":{"Parameters":{"a.$":"States.Format('\\`,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, definition string) {
		require.Equal(t, parsedReferences(definition), VariableReferences(definition),
			"skipping the parse changed the answer")

		for state, names := range VariableReferences(definition) {
			require.NotEmpty(t, names, state)
			require.True(t, slices.IsSorted(names), state)
		}
	})
}
