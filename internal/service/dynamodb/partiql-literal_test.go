package dynamodb_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_partiqlLiteral_order pins where the image refuses a literal that holds
// a parameter: as a ValidationException, as it reads the statement, so after
// the refusals of what it read before (an earlier UPDATE action's) and before
// the checks of the expressions it reads the statement to, an operand's type
// included (SQ-248 parity-diff r9).
func Test_partiqlLiteral_order(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.ok(t, "CreateTable", orderTable)

	const param = `"Parameters":[{"S":"x"}]`

	literal := func(t *testing.T, stmt, under string) {
		t.Helper()

		got := s.call(t, usEast1, opStatement, `{"Statement":"`+stmt+`",`+param+`}`)
		require.Equal(t, http.StatusBadRequest, got.status, got.body)

		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(got.body), &out))
		require.Equal(t, "ValidationException", out["__type"], got.body)
		require.Contains(t, out["message"], "Unsupported data type: Parameter under key root."+under+" at ", got.body)
	}

	// Before an operand's type.
	literal(t, `UPDATE hrt SET q = list_append(n, {'l': [null, ?]}) WHERE pk = 'a' AND sk = 'b'`, "l.1")
	literal(t, `SELECT m FROM hrt WHERE pk = 'a' AND m >= [0, ?]`, "1")
	// Before its own action's function check, and a later one's.
	literal(t, `UPDATE hrt SET m.c = set_delete(q[2], [true, {'l': ?}]) WHERE pk = 'a' AND sk = 'b'`, "1.l")
	literal(t, `UPDATE hrt SET m = [?] SET q = set_add(m, 'x') WHERE pk = 'a' AND sk = 'b'`, "0")
	// Before the rest of the WHERE: a later MISSING, a bag's duplicates, a
	// function's name, and in the order the literal holds them (r10).
	literal(t, `SELECT m FROM hrt WHERE pk = 'a' AND m = [[<<1, 2>>, ?], MISSING]`, "0.1")
	literal(t, `SELECT m FROM hrt WHERE pk = 'a' AND m IN ['x', [?, <<0, 0>>]]`, "0")
	literal(t, `SELECT m FROM hrt WHERE pk = 'a' OR m BETWEEN 1 AND {'l': ?} OR m IN [MISSING, 1]`, "l")
	literal(t, `SELECT m FROM hrt WHERE begins_ith(m, [<<'a'>>, ?])`, "1")

	// After a bag the literal holds before it, and after an earlier MISSING
	// compared (r11).
	s.fails(t, opStatement, `{"Statement":"SELECT m FROM hrt WHERE pk = 'a' AND m IN ['x', [<<0, -0>>, ?]]",`+param+`}`,
		"ValidationException", "Input collection contains duplicates")
	s.fails(t, opStatement, `{"Statement":"SELECT m FROM hrt WHERE m IN ['x', MISSING] AND m = [?, 1]",`+param+`}`,
		"ValidationException", "MISSING must be compared using IS operator")

	// An earlier action's function check comes first.
	s.fails(t, opStatement, `{"Statement":"UPDATE hrt SET q = set_add(m, ?) SET m = [?] WHERE pk = 'a' AND sk = 'b'",`+
		`"Parameters":[{"SS":["x"]},{"S":"x"}]}`,
		"ValidationException", "The first argument to SET_ADD must equal the assignment value")
}
