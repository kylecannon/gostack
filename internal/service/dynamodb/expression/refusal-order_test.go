package expression_test

import (
	"testing"

	"github.com/kylecannon/gostack/internal/service/dynamodb/expression"
)

// Test_undefinedNameAfterOverlap: DynamoDB Local finds overlapping paths among
// those whose names are defined before it refuses an undefined name. The rows
// are the LocalStack image's answers in SQ-248 parity-diff r12.
//
//nolint:lll // each row holds the exact text the LocalStack image answered
func Test_undefinedNameAfterOverlap(t *testing.T) {
	t.Parallel()

	const noName = "An expression attribute name used in the document path is not defined; attribute name: "

	projections := []struct {
		name, src, names, want string
	}{
		{"projection seed 1002", "#0[1].#n1, m.l[2].c, m", `{"#n0":"nothing","#n1":"x"}`, "Invalid ProjectionExpression: Two document paths " + overlapWith + "path one: [m, l, [2], c], path two: [m]"},
		{"projection seed 7672", "#n[0], m.#n1[0], m.l[0], l.c", `{"#n0":"l","#n1":"l"}`, "Invalid ProjectionExpression: Two document paths " + overlapWith + "path one: [m, l, [0]], path two: [m, l, [0]]"},
		{"projection, no overlap", "#zz, a, b", `{}`, "Invalid ProjectionExpression: " + noName + "#zz"},
		{"projection r14 seed 2415", "l[2][0], l[1], l, #n.b", `{"#n0":"m"}`, "Invalid ProjectionExpression: " + noName + "#n"},
		{"projection r14 seed 5802", "flag, nums, #n.x.b, flag", `{"#n0":"size"}`, "Invalid ProjectionExpression: " + noName + "#n"},
		{"projection r14 seed 6054", "m, m.x, #n", `{"#n0":"missing"}`, "Invalid ProjectionExpression: " + noName + "#n"},
	}

	for _, tt := range projections {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			subs := updateSubs(t, tt.names, `{}`)
			_, err := expression.ParseProjection(tt.src, subs, nil)
			wantMessage(t, err, tt.want)
		})
	}

	updates := []struct {
		name, src, names, values, want string
	}{
		{"update seed 7706", "REMOVE l.b[1] SET #n0[0] = #n - :v0", `{"#n0":"l","#n1":"size"}`, `{":v0":{"N":"10"}}`, "Invalid UpdateExpression: Two document paths " + conflictWith + "path one: [l, b, [1]], path two: [l, [0]]"},
		{"update, no overlap", "SET a = #zz, b = :v0", `{}`, `{":v0":{"N":"1"}}`, "Invalid UpdateExpression: " + noName + "#zz"},
		{"update, undefined target", "SET #zz.a = :v0, b = :v0, b.c = :v0", `{}`, `{":v0":{"N":"1"}}`, "Invalid UpdateExpression: Two document paths " + overlapWith + "path one: [b], path two: [b, c]"},
	}

	for _, tt := range updates {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := expression.ParseUpdate(tt.src, updateSubs(t, tt.names, tt.values), nil)
			requireUpdateError(t, err, tt.want)
		})
	}
}

// Test_betweenTypeBeforeDistinct: the image refuses a BETWEEN bound's type
// before a first operand repeated among the bounds (SQ-248 parity-diff r12,
// update seed 2836).
func Test_betweenTypeBeforeDistinct(t *testing.T) {
	t.Parallel()

	_, err := filterRequest("l[1] BETWEEN :m AND l[1]", nil)
	wantMessage(t, err, "Invalid FilterExpression: Incorrect operand type for operator or function; "+
		"operator or function: BETWEEN, operand type: M")
}

// Test_CheckKeySchema_hashFirst: validateThatKeyAttributesNotUpdated walks
// the key schema, so an update of both key attributes names the hash key
// whatever order the expression writes them in (SQ-248 parity-diff r12,
// update seed 3865).
func Test_CheckKeySchema_hashFirst(t *testing.T) {
	t.Parallel()

	src := "REMOVE sk[3][1], m.x SET l = :v0, pk[2].b = :v0"

	u, err := expression.ParseUpdate(src, updateSubs(t, "", `{":v0":{"S":"deep"}}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	err = u.CheckKeySchema("pk", "sk")
	wantMessage(t, err, "One or more parameter values were invalid: Cannot update attribute pk. "+
		"This attribute is part of the key")

	err = u.CheckKeySchema("id", "")
	if err != nil {
		t.Fatalf("an update of no key attribute: %v", err)
	}
}

// Test_dotValueStep: DynamoDB Local's path grammar takes a :value after a dot
// as a #name, which no request defines, and goes on parsing after it
// (verification/SQ-248 probe-dotvalue; parity-diff r15 seeds 449, 6475, 6611).
// Where the image fails with "Internal server error" for a defined :value,
// gostack keeps the undefined-name answer.
//
//nolint:lll // each row holds the exact text the LocalStack image answered
func Test_dotValueStep(t *testing.T) {
	t.Parallel()

	const noName = "An expression attribute name used in the document path is not defined; attribute name: "

	_, err := expression.ParseProjection("m.:k, n", updateSubs(t, "", `{":k":{"S":"x"}}`), nil)
	wantMessage(t, err, "Invalid ProjectionExpression: "+noName+":k")

	_, err = expression.ParseProjection("m.:undefined#n0[2].c, l[0], #n1.#n2, #n1", updateSubs(t, `{"#n0":"l","#n1":"size","#n2":"b"}`, `{}`), nil)
	wantMessage(t, err, `Invalid ProjectionExpression: Syntax error; token: "#n0", near: ":undefined#n0["`)

	updates := []struct{ src, values, want string }{
		{"REMOVE m.:k", `{":k":{"S":"x"}}`, noName + ":k"},
		{"SET n = :one REMOVE m.:k", `{":one":{"N":"1"}}`, noName + ":k"},
		{"DELETE nums .:v0", `{":v0":{"SS":["a"]}}`, `Syntax error; token: "<EOF>", near: ":v0"`},
		{"DELETE #n0. :v0 ADD size :v1", `{":v0":{"SS":["b5"]},":v1":{"SS":["a"]}}`, `Syntax error; token: "ADD", near: ":v0 ADD size"`},
	}

	for _, tt := range updates {
		_, err = expression.ParseUpdate(tt.src, updateSubs(t, `{"#n0":"color"}`, tt.values), nil)
		wantMessage(t, err, "Invalid UpdateExpression: "+tt.want)
	}
}
