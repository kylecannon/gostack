package model_test

import (
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	t.Parallel()

	m, err := model.Parse(`{"metadata":{"protocol":"json","targetPrefix":"Box"},
		"operations":{"Put":{"name":"Put","input":{"shape":"In"}}},
		"shapes":{"In":{"type":"structure","members":[{"name":"B","shape":"S"},{"name":"A","shape":"S"}]},
			"S":{"type":"string"}}}`)
	require.NoError(t, err)

	in := m.Shape(m.Operations["Put"].Input)
	require.Equal(t, "B", in.Members[0].Name, "members keep their order")
	require.Equal(t, model.TypeString, m.Shape(in.Lookup("A")).Type)
	require.Nil(t, in.Lookup("C"))
	require.Nil(t, m.Shape(nil))

	_, err = model.Parse("{")
	require.Error(t, err)
}
