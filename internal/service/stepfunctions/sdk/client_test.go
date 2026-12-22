package sdk_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/sdk"
	"github.com/stretchr/testify/require"
)

func TestResponseUnpatchedModel(t *testing.T) {
	t.Parallel()

	s3 := sdk.Lookup("s3")
	get := s3.Operation("getObject")

	out, err := s3.Response(get, inproc.Response{Status: http.StatusOK, Body: []byte("x")})
	require.NoError(t, err)

	_, ok := s3.Cased(get, out).(*asl.Object).Get("StatusCode") //nolint:forcetypeassert // an answer is an object
	require.False(t, ok, "StatusCode is a member only LocalStack's patches add")
}
