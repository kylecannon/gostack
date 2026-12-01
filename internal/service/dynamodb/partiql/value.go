package partiql

import (
	"slices"
	"strconv"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

// MsgParamCount is the message for a statement that holds more ? than the
// request gives parameters.
const MsgParamCount = "Number of parameters in request and statement don't match."

const (
	msgUnsupportedType = "Unsupported data type: "
	msgBagType         = "Unsupported data type in Bag. DynamoDB only supports either numbers or strings in bags"
	msgEmptyBag        = "Empty bags are not supported"
	msgDuplicateKey    = "Duplicate keys in tuple. Key: "
	msgBagDuplicates   = "Input collection contains duplicates"
	rootKey            = "root"
)

// IsValue reports whether n is a value: a literal, a parameter, or a tuple,
// list or bag.
func IsValue(n *Node) bool {
	switch n.Kind {
	case KindLiteral, KindParam, KindTuple, KindList, KindBag:
		return true
	default:
		return false
	}
}

// Value is the attribute value n stands for, with params for its ?. under
// names where n stands in an INSERT's item, for messages: "" for the item
// itself, "root" for a value it holds, "root.k" for one below.
func Value(n *Node, params []api.AttributeValue, under string) (api.AttributeValue, error) {
	switch n.Kind {
	case KindLiteral:
		return literal(n.Literal), nil
	case KindParam:
		if n.Param >= len(params) {
			return api.AttributeValue{}, &Error{Message: MsgParamCount}
		}

		return params[n.Param], nil
	case KindTuple:
		return tupleValue(n, params, under)
	case KindList:
		list := make([]api.AttributeValue, len(n.Args))

		for i, a := range n.Args {
			v, err := held(a, params, under+"."+strconv.Itoa(i))
			if err != nil {
				return api.AttributeValue{}, err
			}

			list[i] = v
		}

		return api.AttributeValue{L: list}, nil
	case KindBag:
		return bagValue(n, params, under)
	default:
		return api.AttributeValue{}, unsupported(n, under)
	}
}

// unsupported refuses n as a value: an INSERT's item names a path or MISSING,
// or a tuple or list holds a ? or MISSING. DynamoDB Local names the token at
// the item's top level and the node kind below it.
func unsupported(n *Node, under string) error {
	what := n.Text

	if under != rootKey {
		switch n.Kind {
		case KindPath:
			what = "VariableReference"
		case KindMissing:
			what = "LiteralMissing"
		case KindParam:
			what = "Parameter"
		default:
		}
	}

	// A comparison or an arithmetic operation is named by its operator
	// (SQ-248 parity-diff r15, seed 9406).
	if what == "" && (n.Kind == KindCompare || n.Kind == KindArith) {
		what = n.Op
	}

	return atError(msgUnsupportedType+what+" under key "+under, n.At)
}

// checkLiterals refuses the first ? or MISSING that a tuple or list literal
// holds, in the order the statement reads them. DynamoDB Local converts each
// literal operand, and each value of an INSERT's item, as it parses, so this
// comes before the table is looked up and before a tuple's duplicate keys
// (SQ-248 parity-diff r7). A bag keeps its own check (bagValue).
func checkLiterals(s *Statement) error {
	if s.Kind == Insert && s.Value != nil && s.Value.Kind == KindTuple {
		return checkOperands(s.Value.Args)
	}

	for _, a := range s.Actions {
		if a.Value == nil {
			continue
		}

		err := checkOperand(a.Value)
		if err != nil {
			return err
		}
	}

	if s.Where == nil {
		return nil
	}

	return checkOperand(s.Where)
}

func checkOperands(ns []*Node) error {
	for _, n := range ns {
		err := checkOperand(n)
		if err != nil {
			return err
		}
	}

	return nil
}

// CheckLiteral is checkLiterals for one operand n: the image's refusal of the
// first literal n holds that holds a parameter or MISSING, or nil.
func CheckLiteral(n *Node) error { return checkOperand(n) }

// checkOperand walks an expression to the literals it holds, each of which
// stands under "root".
func checkOperand(n *Node) error {
	switch n.Kind {
	case KindTuple, KindList:
		return checkHeld(n, rootKey)
	case KindBag:
		return checkBag(n)
	default:
		return checkOperands(n.Args)
	}
}

// checkHeld refuses a ? or MISSING among what the tuple or list n holds, under
// the name n stands under.
func checkHeld(n *Node, under string) error {
	for i, a := range n.Args {
		next := under + "." + strconv.Itoa(i)
		if n.Kind == KindTuple {
			next = under + "." + n.Keys[i]
		}

		var err error

		switch a.Kind {
		case KindParam, KindMissing:
			err = unsupported(a, next)
		case KindTuple, KindList:
			err = checkHeld(a, next)
		case KindBag:
			err = checkBag(a)
		default:
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// checkBag converts a bag of literals, so that its duplicates are refused in
// the order the statement reads its literals: before a later ? that a list
// holds (SQ-248 parity-diff r13, seed 9596). A bag that holds a ? is converted
// where its parameters are known.
func checkBag(n *Node) error {
	for _, a := range n.Args {
		if a.Kind == KindParam {
			return nil
		}
	}

	_, err := bagValue(n, nil, rootKey)

	return err
}

// held is the value n stands for where a tuple or list holds it, under the
// name it stands under. DynamoDB Local refuses a ? there as it converts the
// literal, in the order the literal holds its values (SQ-248 parity-diff r10,
// r11); a bag's member and an INSERT item's own value take one.
func held(n *Node, params []api.AttributeValue, under string) (api.AttributeValue, error) {
	if n.Kind == KindParam {
		return api.AttributeValue{}, unsupported(n, under)
	}

	return Value(n, params, under)
}

func literal(l Literal) api.AttributeValue {
	switch l.Kind {
	case LitString:
		return api.AttributeValue{S: new(l.Text)}
	case LitNumber:
		return api.AttributeValue{N: new(l.Text)}
	case LitBool:
		return api.AttributeValue{BOOL: new(l.Bool)}
	default:
		return api.AttributeValue{NULL: new(true)}
	}
}

func tupleValue(n *Node, params []api.AttributeValue, under string) (api.AttributeValue, error) {
	m := make(map[string]api.AttributeValue, len(n.Keys))

	// An INSERT's item itself is under "", and DynamoDB Local names it and
	// the values it holds "root"; deeper values add their keys.
	display := under
	if display == "" {
		display = rootKey
	}

	// DynamoDB Local converts each value before it checks the key: a repeated
	// key whose value is MISSING is refused for the MISSING (SQ-248
	// parity-diff r15, seeds 3695 and 4766).
	for i, k := range n.Keys {
		next := rootKey
		if under != "" {
			next = under + "." + k
		}

		convert := held
		if under == "" {
			convert = Value
		}

		v, err := convert(n.Args[i], params, next)
		if err != nil {
			return api.AttributeValue{}, err
		}

		if _, dup := m[k]; dup {
			return api.AttributeValue{}, atError(msgDuplicateKey+k+" under "+display, n.KeyAt[i])
		}

		m[k] = v
	}

	return api.AttributeValue{M: m}, nil
}

// bagValue is a string or number set: every member a literal or parameter of
// one of the two types.
func bagValue(n *Node, params []api.AttributeValue, under string) (api.AttributeValue, error) {
	if len(n.Args) == 0 {
		return api.AttributeValue{}, atError(msgEmptyBag, n.At)
	}

	var out api.AttributeValue

	for i, a := range n.Args {
		// An operation in a bag is refused for the bag's types, at the
		// operation (SQ-248 parity-diff r15, seed 3225).
		if a.Kind == KindArith || a.Kind == KindCompare {
			return api.AttributeValue{}, atError(msgBagType, a.At)
		}

		v, err := Value(a, params, under+"."+strconv.Itoa(i))
		if err != nil {
			return api.AttributeValue{}, err
		}

		switch {
		case v.S != nil && out.NS == nil:
			out.SS = append(out.SS, *v.S)
		case v.N != nil && out.SS == nil:
			out.NS = append(out.NS, *v.N)
		default:
			return api.AttributeValue{}, &Error{Message: msgBagType}
		}
	}

	// DynamoDB Local refuses a repeated string with the number set's words
	// (verification/SQ-229 probe4), and a repeated number with the value
	// check's, as it converts the bag: before what a literal holds after it
	// (SQ-248 parity-diff r11).
	if sorted := slices.Sorted(slices.Values(out.SS)); len(slices.Compact(sorted)) < len(out.SS) {
		return api.AttributeValue{}, &Error{Message: msgBagDuplicates}
	}

	if out.NS != nil {
		err := value.Validate(&out)
		if err != nil {
			return api.AttributeValue{}, err
		}
	}

	return out, nil
}
