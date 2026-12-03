package dynamodb

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/expression"
	"github.com/kylecannon/gostack/internal/service/dynamodb/partiql"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

// The messages a PartiQL statement's expressions are refused with.
const (
	msgMissingCompare = "MISSING must be compared using IS operator"
	msgUnknownFunc    = "Unrecognized function: "
	msgSetFuncTarget  = "The first argument to %s must equal the assignment value"
	msgSetFuncValue   = "The second argument to %s must be a value with type SET at "
	msgUpdateFunc     = "The function is not allowed in an update expression; function: "
	msgUpdateCond     = "Unsupported operator in Update Expression. Operator: "
	// msgEmptyComponent refuses a path step that names an empty string.
	msgEmptyComponent = "Path component cannot be an empty string"
)

// render turns a statement's expressions into DynamoDB's expression
// language, with a #name for every attribute name and a :value for every
// value, so a statement runs through the expressions and operations the rest
// of the package has.
type render struct {
	params []api.AttributeValue
	names  map[string]string
	byName map[string]string
	values map[string]api.AttributeValue
}

func newRender(params []api.AttributeValue) *render {
	return &render{params: params}
}

// attributeNames is ExpressionAttributeNames: nil when no expression named one.
func (r *render) attributeNames() map[string]string { return r.names }

// attributeValues is ExpressionAttributeValues: nil when none held one.
func (r *render) attributeValues() map[string]api.AttributeValue { return r.values }

// name is the placeholder for the attribute name n.
func (r *render) name(n string) string {
	if ph, ok := r.byName[n]; ok {
		return ph
	}

	if r.names == nil {
		r.names, r.byName = map[string]string{}, map[string]string{}
	}

	ph := "#n" + strconv.Itoa(len(r.names))
	r.names[ph], r.byName[n] = n, ph

	return ph
}

// value is the placeholder for v.
func (r *render) value(v api.AttributeValue) string {
	if r.values == nil {
		r.values = map[string]api.AttributeValue{}
	}

	ph := ":v" + strconv.Itoa(len(r.values))
	r.values[ph] = v

	return ph
}

// path is the document path p with its names as placeholders.
func (r *render) path(p partiql.Path) string {
	var b strings.Builder

	for i, s := range p {
		switch {
		case s.IsIndex:
			b.WriteString("[" + strconv.Itoa(s.Index) + "]")
		case i > 0:
			b.WriteString("." + r.name(s.Name))
		default:
			b.WriteString(r.name(s.Name))
		}
	}

	return b.String()
}

// resolve is the value n stands for, with its parameters.
func (r *render) resolve(n *partiql.Node) (api.AttributeValue, error) {
	v, err := partiql.Value(n, r.params, rootKeyName)
	if err != nil {
		return api.AttributeValue{}, statementError(err)
	}

	// The value is checked on its own, before it stands in an expression, so
	// its message names no placeholder (verification/SQ-229 probe3).
	err = value.Validate(&v)
	if err != nil {
		return api.AttributeValue{}, err
	}

	return v, nil
}

// literal is resolve for a value that stands in an expression: it checks a
// copy and returns the value as written, so a message that quotes it reads
// "1.0" and "-0" as the image's does (SQ-248 parity-diff r12, BETWEEN). The
// handler canonicalizes it with the request's other values.
func (r *render) literal(n *partiql.Node) (api.AttributeValue, error) {
	v, err := partiql.Value(n, r.params, rootKeyName)
	if err != nil {
		return api.AttributeValue{}, statementError(err)
	}

	c := expression.Copy(&v)

	err = value.Validate(&c)
	if err != nil {
		return api.AttributeValue{}, err
	}

	if v.N != nil && c.N != nil && n.Kind != partiql.KindParam {
		v.N = new(literalNumber(*v.N, *c.N))
	}

	return v, nil
}

// literalNumber is the text the image quotes of a number literal: an Ion
// decimal as Java's BigDecimal.toPlainString writes it ("1.0" stays, "-0.0" is
// "0.0"), an integer or a float in canonical form (-0 is "0", 1e2 is "100").
// A parameter keeps the text it was sent with (SQ-248 parity-diff r13, r14).
func literalNumber(text, canonical string) string {
	if strings.ContainsAny(text, "eE") || !strings.Contains(text, ".") {
		return canonical
	}

	if canonical == "0" {
		return strings.TrimPrefix(text, "-")
	}

	return text
}

// rootKeyName is where a value outside an INSERT's item stands, for messages.
const rootKeyName = "root"

// operand renders n where an operand stands: a path, a value, size(), or a
// condition nested in one. It is cond, which holds the one list of the kinds
// that are conditions.
func (r *render) operand(n *partiql.Node) (string, error) {
	return r.cond(n)
}

// leaf renders n as an operand that is no condition.
func (r *render) leaf(n *partiql.Node) (string, error) {
	switch {
	case n.Kind == partiql.KindPath:
		return r.userPath(n.Path)
	case partiql.IsValue(n):
		v, err := r.literal(n)
		if err != nil {
			return "", err
		}

		return r.value(v), nil
	case n.Kind == partiql.KindMissing:
		return "", value.Invalid(msgMissingCompare)
	case n.Kind == partiql.KindCall:
		return r.call(n)
	case n.Kind == partiql.KindArith:
		// A sum has no place in a condition.
		return "", value.Invalid(msgConditionOperator + n.Op)
	default:
		// A kind cond does not render and neither does leaf has no rendering.
		return "", fmt.Errorf("%w: %d", errNodeKind, n.Kind)
	}
}

// errNodeKind is a node of a kind the renderer has no case for, which the
// parser does not make.
var errNodeKind = errors.New("partiql: no rendering for a node of this kind")

// userPath is the path a statement wrote, rendered with its names as
// placeholders, or the image's refusal of a step that names an empty string,
// made where the image makes it: as the path is put to use, in the order of the
// statement's expressions (SQ-418 p2a e1, p2b o).
func (r *render) userPath(p partiql.Path) (string, error) {
	if p.HasEmptyStep() {
		return "", value.Invalid(msgEmptyComponent)
	}

	return r.path(p), nil
}

// msgConditionOperator refuses an arithmetic operator in a condition; the
// operator follows.
const msgConditionOperator = "Unsupported operator in Condition Expression. Operator: "

// The functions a condition may call, and those an UPDATE's SET may.
var (
	conditionFuncs = []string{
		"begins_with", "contains", "attribute_type", "size", "attribute_exists", "attribute_not_exists",
	}
	updateFuncs = []string{"list_append", "if_not_exists"}
)

// call renders a function call of a condition. The image converts the literals
// an unknown function is given before it refuses the name (SQ-248 parity-diff
// r10).
func (r *render) call(n *partiql.Node) (string, error) {
	if !slices.Contains(conditionFuncs, n.Name) {
		err := r.literals(n.Args)
		if err != nil {
			return "", err
		}

		return "", value.Invalid(msgUnknownFunc + n.Text)
	}

	return r.callWith(n, r.operand)
}

// literals converts each value ns holds, at any depth, in the order they are
// read, and gives the first refusal.
func (r *render) literals(ns []*partiql.Node) error {
	for _, n := range ns {
		var err error

		if partiql.IsValue(n) {
			_, err = r.resolve(n)
		} else {
			err = r.literals(n.Args)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

func (*render) callWith(n *partiql.Node, arg func(*partiql.Node) (string, error)) (string, error) {
	args := make([]string, len(n.Args))

	for i, a := range n.Args {
		s, err := arg(a)
		if err != nil {
			return "", err
		}

		args[i] = s
	}

	return n.Name + "(" + strings.Join(args, ", ") + ")", nil
}

// cond renders n as a condition, or as the operand it is when it is none.
func (r *render) cond(n *partiql.Node) (string, error) {
	switch n.Kind {
	case partiql.KindAnd, partiql.KindOr:
		return r.joined(n)
	case partiql.KindNot:
		x, err := r.cond(n.Args[0])

		return "NOT (" + x + ")", err
	case partiql.KindCompare:
		return r.operands(n.Args, " "+n.Op+" ")
	case partiql.KindBetween:
		x, err := r.operand(n.Args[0])
		if err != nil {
			return "", err
		}

		bounds, err := r.operands(n.Args[1:], " AND ")

		return x + " BETWEEN " + bounds, err
	case partiql.KindIn:
		x, err := r.operand(n.Args[0])
		if err != nil {
			return "", err
		}

		list, err := r.operands(n.Args[1:], ", ")

		return x + " IN (" + list + ")", err
	case partiql.KindIsNull, partiql.KindIsMissing:
		return r.is(n)
	default:
		return r.leaf(n)
	}
}

func (r *render) joined(n *partiql.Node) (string, error) {
	op := " AND "
	if n.Kind == partiql.KindOr {
		op = " OR "
	}

	a, err := r.cond(n.Args[0])
	if err != nil {
		return "", err
	}

	b, err := r.cond(n.Args[1])

	return "(" + a + ")" + op + "(" + b + ")", err
}

// operands renders ns as operands joined by sep.
func (r *render) operands(ns []*partiql.Node, sep string) (string, error) {
	out := make([]string, len(ns))

	for i, x := range ns {
		s, err := r.operand(x)
		if err != nil {
			return "", err
		}

		out[i] = s
	}

	return strings.Join(out, sep), nil
}

// is renders IS [NOT] NULL, a NULL-typed attribute, and IS [NOT] MISSING, an
// absent one.
func (r *render) is(n *partiql.Node) (string, error) {
	x, err := r.operand(n.Args[0])
	if err != nil {
		return "", err
	}

	if n.Kind == partiql.KindIsMissing {
		if n.Negated {
			return "attribute_exists(" + x + ")", nil
		}

		return "attribute_not_exists(" + x + ")", nil
	}

	s := "attribute_type(" + x + ", " + r.value(api.AttributeValue{S: new(value.TypeNULL)}) + ")"
	if n.Negated {
		return "NOT " + s, nil
	}

	return s, nil
}

// The clauses of an UpdateExpression, in the order it writes them.
const (
	clauseSet = iota
	clauseRemove
	clauseAdd
	clauseDelete
)

// updateClause is the actions of one clause, with the place each has in the
// statement that lists them.
type updateClause struct {
	keyword string
	items   []string
	at      []int
}

// update renders an UPDATE's actions as an UpdateExpression: SET for an
// assignment, ADD and DELETE for set_add and set_delete, REMOVE. It also gives
// the place in the statement of each action, in the order the expression
// writes them.
func (r *render) update(actions []partiql.Action) (string, []int, error) {
	clauses := [...]updateClause{{keyword: "SET"}, {keyword: "REMOVE"}, {keyword: "ADD"}, {keyword: "DELETE"}}

	for i, a := range actions {
		// The image refuses an action's literal as it reads the action, before
		// the action's own refusals (SQ-248 parity-diff r9).
		if a.Value != nil {
			err := partiql.CheckLiteral(a.Value)
			if err != nil {
				return "", nil, statementError(err)
			}
		}

		which, item, err := r.updateAction(a)
		if err != nil {
			return "", nil, err
		}

		clauses[which].items = append(clauses[which].items, item)
		clauses[which].at = append(clauses[which].at, i)
	}

	var b strings.Builder

	rank := make([]int, 0, len(actions))

	for _, clause := range clauses {
		if len(clause.items) > 0 {
			b.WriteString(clause.keyword + " " + strings.Join(clause.items, ", ") + " ")

			rank = append(rank, clause.at...)
		}
	}

	return strings.TrimSpace(b.String()), rank, nil
}

// updateAction renders one action of an UPDATE, and says which clause it
// belongs to.
func (r *render) updateAction(a partiql.Action) (int, string, error) {
	target, err := r.userPath(a.Path)
	if err != nil {
		return 0, "", err
	}

	switch {
	case a.Value == nil:
		return clauseRemove, target, nil
	case a.Value.Kind == partiql.KindCall && (a.Value.Name == "set_add" || a.Value.Name == "set_delete"):
		operand, setErr := r.setFunc(a)
		if setErr != nil {
			return 0, "", setErr
		}

		if a.Value.Name == "set_add" {
			return clauseAdd, target + " " + operand, nil
		}

		return clauseDelete, target + " " + operand, nil
	default:
		v, valueErr := r.updateValue(a.Value)

		return clauseSet, target + " = " + v, valueErr
	}
}

// setFunc renders the set operand of SET p = set_add(p, v) or set_delete,
// whose first argument must be the assignment's own path.
func (r *render) setFunc(a partiql.Action) (string, error) {
	args := a.Value.Args
	if len(args) != 2 ||
		args[0].Kind != partiql.KindPath || !slices.Equal(args[0].Path, a.Path) {
		err := r.setFuncValue(args)
		if err != nil {
			return "", err
		}

		return "", value.Invalid(strings.Replace(msgSetFuncTarget, "%s", strings.ToUpper(a.Value.Name), 1))
	}

	// The second argument is a set literal or a parameter that holds a set;
	// DynamoDB Local's message points at the first (verification/SQ-229
	// probe6).
	if !r.isSet(args[1]) {
		msg := strings.Replace(msgSetFuncValue, "%s", strings.ToUpper(a.Value.Name), 1)

		return "", value.Invalid(msg + args[0].At.String())
	}

	return r.operand(args[1])
}

// setFuncValue refuses the value argument of a set_add or set_delete whose
// target is wrong: the image converts it first, so a literal it cannot hold,
// or MISSING, is refused before the target is (SQ-248 parity-diff r12).
func (r *render) setFuncValue(args []*partiql.Node) error {
	if len(args) != setFuncArgs {
		return nil
	}

	switch v := args[setFuncArgs-1]; {
	case v.Kind == partiql.KindMissing:
		return value.Invalid(msgMissingCompare)
	case partiql.IsValue(v):
		_, err := r.resolve(v)

		return err
	default:
		return nil
	}
}

// setFuncArgs is how many arguments set_add and set_delete take: the target
// path and the set.
const setFuncArgs = 2

// isSet reports whether n is a set: a bag, or a parameter that holds one.
func (r *render) isSet(n *partiql.Node) bool {
	switch n.Kind {
	case partiql.KindBag:
		return true
	case partiql.KindParam:
		if n.Param >= len(r.params) {
			return false
		}

		v := &r.params[n.Param]

		return v.SS != nil || v.NS != nil || v.BS != nil
	default:
		return false
	}
}

// updateValue renders the value an UPDATE's SET assigns.
func (r *render) updateValue(n *partiql.Node) (string, error) {
	switch n.Kind {
	case partiql.KindAnd, partiql.KindOr, partiql.KindNot, partiql.KindCompare, partiql.KindBetween,
		partiql.KindIn, partiql.KindIsNull, partiql.KindIsMissing:
		// A SET value is a path, a value, a sum or a function, never a
		// comparison: rendered, it would read as "a = :v0 = :v1".
		return "", value.Invalid(msgUpdateCond + conditionOperator(n))
	case partiql.KindArith:
		return r.joinedUpdate(n)
	case partiql.KindCall:
		if slices.Contains(conditionFuncs, n.Name) {
			return "", value.Invalid(msgUpdateFunc + n.Text)
		}

		// As in a condition (call), an unknown function's literals are
		// converted before its name is refused (SQ-248 parity-diff r13, seed
		// 6868).
		if !slices.Contains(updateFuncs, n.Name) {
			err := r.literals(n.Args)
			if err != nil {
				return "", err
			}

			return "", value.Invalid(msgUnknownFunc + n.Text)
		}

		return r.callWith(n, r.updateValue)
	default:
		return r.operand(n)
	}
}

// conditionOperator is the operator word the image names when a SET value is a
// condition: the comparison's own symbol, or the lower-case keyword. Only
// "and" has image evidence; the other words are the same convention, unprobed.
func conditionOperator(n *partiql.Node) string {
	switch n.Kind {
	case partiql.KindAnd:
		return "and"
	case partiql.KindOr:
		return "or"
	case partiql.KindNot:
		return "not"
	case partiql.KindCompare:
		return n.Op
	case partiql.KindBetween:
		return "between"
	case partiql.KindIn:
		return "in"
	default:
		return "is"
	}
}

// joinedUpdate renders a sum or difference. The parser groups from the left, so
// a left operand needs no parentheses and a right one that is itself a sum or
// difference does: a - (b + c) is not a - b + c.
func (r *render) joinedUpdate(n *partiql.Node) (string, error) {
	a, err := r.updateValue(n.Args[0])
	if err != nil {
		return "", err
	}

	b, err := r.updateValue(n.Args[1])
	if err != nil {
		return "", err
	}

	if n.Args[1].Kind == partiql.KindArith {
		b = "(" + b + ")"
	}

	return a + " " + n.Op + " " + b, nil
}
