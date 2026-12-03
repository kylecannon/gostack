package persisttest_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/persist/persisttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type inner struct {
	Name  string `json:"name"`
	Extra string `json:"extra,omitzero"`
}

type embedded struct {
	Flat bool `json:"flat,omitzero"`
}

type file struct {
	embedded

	V        int              `json:"v"`
	List     []inner          `json:"list"`
	ByName   map[string]inner `json:"byName,omitzero"`
	Pointer  *inner           `json:"pointer,omitzero"`
	When     time.Time        `json:"when,omitzero"`
	Raw      []byte           `json:"raw,omitzero"`
	Skipped  string           `json:"-"`
	Untagged string
}

// Test_MissingKeys names each member of a struct type of the package that no
// object of that type holds, through lists, maps, pointers and an embedded
// struct, and treats a time and bytes as values.
func Test_MissingKeys(t *testing.T) {
	tests := []struct {
		name string
		give string
		want []string
	}{
		{
			name: "an empty list shows nothing of its elements",
			give: `{"v":1,"list":[]}`,
			want: []string{
				"file.Untagged", "file.byName", "file.flat", "file.pointer", "file.raw", "file.when",
				"inner.extra", "inner.name",
			},
		},
		{
			name: "a member held by one element of a type counts for the type",
			give: `{"v":1,"flat":true,"list":[{"name":"a"}],"byName":{"x":{"name":"b"}},` +
				`"pointer":{"name":"c","extra":"d"},"when":"2026-01-01T00:00:00Z","raw":"AA==","Untagged":""}`,
		},
		{
			name: "a member of the wrong type's object does not count",
			give: `{"v":1,"flat":true,"extra":"x","list":[{"name":"a"}],"byName":{},"pointer":null,` +
				`"when":"2026-01-01T00:00:00Z","raw":"AA==","Untagged":""}`,
			want: []string{"inner.extra"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := persisttest.MissingKeys(reflect.TypeFor[file](), []byte(tt.give))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
