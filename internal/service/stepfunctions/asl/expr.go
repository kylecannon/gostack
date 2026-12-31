package asl

import (
	"crypto/md5" //nolint:gosec // States.Hash offers MD5 as AWS does.
	crand "crypto/rand"
	"crypto/sha1" //nolint:gosec // States.Hash offers SHA-1 as AWS does.
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"math"
	"math/big"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// pyError is a Python exception an evaluation raised: LocalStack ends the
// execution with States.Runtime and the exception's type and text as cause.
type pyError struct {
	kind string
	msg  string
}

func (e *pyError) Error() string { return e.kind + "(" + e.msg + ")" }

func typeError(msg string) error  { return &pyError{kind: "TypeError", msg: msg} }
func valueError(msg string) error { return &pyError{kind: "ValueError", msg: msg} }

// pyKeyError is the kind of a Python KeyError.
const pyKeyError = "KeyError"

// PyError is a Python exception of the given kind, as a host's call raises
// it: a state that meets it fails with States.Runtime and "kind(msg)".
func PyError(kind, msg string) error { return &pyError{kind: kind, msg: msg} }

// scope is what an expression reads: the value $ is, the context object $$ is
// and the variables.
type scope struct {
	input any
	ctx   *Object
	vars  *varStore
}

// contextPathError is a context object path that found nothing.
type contextPathError struct {
	path string
	ctx  any
}

func (e *contextPathError) Error() string {
	return "The JSONPath '" + e.path + "' could not be found in the input '" + Spaced(e.ctx) + "'"
}

// noVariableError is a variable that is not set.
type noVariableError struct{ name string }

func (e *noVariableError) Error() string {
	return "NoSuchVariable No such variable '" + e.name + "' in scope"
}

// sample evaluates a path, context path, variable or intrinsic function: the
// value of a "Key.$" field or of a ...Path field.
func (s *scope) sample(expr string) (any, error) {
	switch {
	case strings.HasPrefix(expr, "$$"):
		path := expr[1:]
		if path == "$" {
			return clone(s.ctx), nil
		}

		v, err := extractJSON(path, s.ctx)
		if err != nil {
			return nil, &contextPathError{path: expr, ctx: s.ctx}
		}

		return clone(v), nil
	case strings.HasPrefix(expr, "States."):
		return s.intrinsic(expr)
	case len(expr) > 1 && expr[0] == '$' && (isLetter(expr[1]) || expr[1] == '_' || isDigit(expr[1])):
		return s.variable(expr)
	default:
		v, err := extractJSON(expr, s.input)
		if err != nil {
			return nil, err
		}

		return clone(v), nil
	}
}

// variable reads $name followed by an optional path into its value.
func (s *scope) variable(expr string) (any, error) {
	i := 1
	for i < len(expr) && (isLetter(expr[i]) || isDigit(expr[i]) || expr[i] == '_') {
		i++
	}

	name := expr[1:i]

	v, ok := s.vars.get(name)
	if !ok {
		return nil, &noVariableError{name: name}
	}

	if i == len(expr) {
		return clone(v), nil
	}

	found, err := extractJSON("$"+expr[i:], v)
	if err != nil {
		return jsonNull, nil //nolint:nilerr // A variable path that finds nothing reads as null.
	}

	return clone(found), nil
}

// template evaluates a payload template: an object whose "Key.$" members are
// expressions, with nested objects and arrays evaluated the same way.
func (s *scope) template(v any) (any, error) {
	switch t := v.(type) {
	case *Object:
		out := NewObject()

		for _, k := range t.Keys() {
			x := t.Value(k)

			if expr, ok := x.(string); ok && strings.HasSuffix(k, ".$") {
				val, err := s.sample(expr)
				if err != nil {
					return nil, &fieldError{field: k, err: err}
				}

				out.Set(k[:len(k)-2], val)

				continue
			}

			val, err := s.template(x)
			if err != nil {
				return nil, err
			}

			out.Set(k, val)
		}

		return out, nil
	case []any:
		out := make([]any, len(t))

		for i := range t {
			val, err := s.template(t[i])
			if err != nil {
				return nil, err
			}

			out[i] = val
		}

		return out, nil
	default:
		return clone(v), nil
	}
}

// fieldError is an error of the expression of the field named field.
type fieldError struct {
	field string
	err   error
}

func (e *fieldError) Error() string { return e.err.Error() }
func (e *fieldError) Unwrap() error { return e.err }

// assign evaluates an Assign object into the bindings it makes, in order.
func (s *scope) assign(a *Object) ([]binding, error) {
	out := make([]binding, 0, a.Len())

	for _, k := range a.Keys() {
		x := a.Value(k)
		name := k

		var (
			val any
			err error
		)

		if expr, ok := x.(string); ok && strings.HasSuffix(k, ".$") {
			name = k[:len(k)-2]
			val, err = s.sample(expr)
		} else {
			val, err = s.template(x)
		}

		if err != nil {
			return nil, &fieldError{field: k, err: err}
		}

		out = append(out, binding{name: name, value: val})
	}

	return out, nil
}

type binding struct {
	name  string
	value any
}

// Intrinsic functions.

type intrinsicArg struct {
	literal any
	path    string
	call    *intrinsicCall
	isPath  bool
}

type intrinsicCall struct {
	name string
	args []intrinsicArg
}

// errIntrinsic is an intrinsic function that does not parse.
var errIntrinsic = errors.New("invalid intrinsic function")

func (s *scope) intrinsic(expr string) (any, error) {
	p := callParser{s: expr}

	call, err := p.call()
	if err != nil {
		return nil, err
	}

	return s.evalCall(call)
}

type callParser struct {
	s string
	i int
}

func (p *callParser) space() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

func (p *callParser) call() (*intrinsicCall, error) {
	start := p.i
	for p.i < len(p.s) && p.s[p.i] != '(' {
		p.i++
	}

	if p.i >= len(p.s) {
		return nil, errIntrinsic
	}

	c := &intrinsicCall{name: strings.TrimSpace(p.s[start:p.i])}
	p.i++
	p.space()

	if p.i < len(p.s) && p.s[p.i] == ')' {
		p.i++

		return c, nil
	}

	for {
		p.space()

		arg, err := p.argument()
		if err != nil {
			return nil, err
		}

		c.args = append(c.args, arg)
		p.space()

		if p.i >= len(p.s) {
			return nil, errIntrinsic
		}

		if p.s[p.i] == ',' {
			p.i++

			continue
		}

		if p.s[p.i] == ')' {
			p.i++

			return c, nil
		}

		return nil, errIntrinsic
	}
}

// pathEnd is the index where the path argument starting at i in s ends: at a
// comma, a closing parenthesis or a space outside brackets and quotes.
func pathEnd(s string, i int) int {
	depth := 0
	quote := byte(0)

	for ; i < len(s); i++ {
		ch := s[i]

		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '[' || ch == '(':
			depth++
		case ch == ']' || (ch == ')' && depth > 0):
			depth--
		case depth == 0 && (ch == ',' || ch == ')' || ch == ' '):
			return i
		default:
		}
	}

	return i
}

func (p *callParser) argument() (intrinsicArg, error) {
	if p.i >= len(p.s) {
		return intrinsicArg{}, errIntrinsic
	}

	rest := p.s[p.i:]

	switch c := p.s[p.i]; {
	case c == '\'':
		text, err := p.quoted()

		return intrinsicArg{literal: text}, err
	case c == '$':
		start := p.i
		p.i = pathEnd(p.s, p.i)

		return intrinsicArg{path: p.s[start:p.i], isPath: true}, nil
	case strings.HasPrefix(rest, "States."):
		call, err := p.call()

		return intrinsicArg{call: call}, err
	case strings.HasPrefix(rest, "true"):
		p.i += 4

		return intrinsicArg{literal: true}, nil
	case strings.HasPrefix(rest, "false"):
		p.i += 5

		return intrinsicArg{literal: false}, nil
	case strings.HasPrefix(rest, "null"):
		p.i += 4

		return intrinsicArg{literal: nil}, nil
	default:
		start := p.i
		for p.i < len(p.s) && strings.ContainsRune("+-.eE0123456789", rune(p.s[p.i])) {
			p.i++
		}

		if start == p.i {
			return intrinsicArg{}, errIntrinsic
		}

		return intrinsicArg{literal: parseNumber(p.s[start:p.i])}, nil
	}
}

// quoted reads a quoted string argument and replaces its escapes as
// LocalStack's preprocessor does: \n, \t and \r are control characters, any
// other escaped letter and \" are that character, and every other escape
// stays as written.
func (p *callParser) quoted() (string, error) {
	p.i++
	start := p.i

	for p.i < len(p.s) {
		switch p.s[p.i] {
		case '\\':
			p.i += 2
		case '\'':
			raw := p.s[start:p.i]
			p.i++

			return unescapeIntrinsic(raw), nil
		default:
			p.i++
		}
	}

	return "", errIntrinsic
}

func unescapeIntrinsic(raw string) string {
	if !strings.Contains(raw, `\`) {
		return raw
	}

	var b strings.Builder

	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			b.WriteByte(raw[i])

			continue
		}

		c := raw[i+1]

		switch {
		case c == 'n':
			b.WriteByte('\n')
		case c == 't':
			b.WriteByte('\t')
		case c == 'r':
			b.WriteByte('\r')
		case isLetter(c) || c == '"':
			b.WriteByte(c)
		default:
			b.WriteByte('\\')
			b.WriteByte(c)
		}

		i++
	}

	return b.String()
}

func (s *scope) evalArgs(c *intrinsicCall) ([]any, error) {
	args := make([]any, len(c.args))

	for i, a := range c.args {
		switch {
		case a.call != nil:
			v, err := s.evalCall(a.call)
			if err != nil {
				return nil, err
			}

			args[i] = v
		case a.isPath:
			v, err := s.sample(a.path)
			if err != nil {
				return nil, err
			}

			args[i] = v
		default:
			args[i] = a.literal
		}
	}

	return args, nil
}

// maxIntrinsicInput is the longest string the encoding and hash functions take.
const maxIntrinsicInput = 10000

// intrinsic is one intrinsic function: how many arguments it takes, -1 for
// any number, and what it does with them.
type intrinsic struct {
	arity int
	fn    func(name string, args []any) (any, error)
}

// Argument counts of the intrinsic functions.
const (
	anyArgs   = -1
	oneArg    = 1
	twoArgs   = 2
	threeArgs = 3
)

// intrinsics are the intrinsic functions by name.
var intrinsics = map[string]intrinsic{
	"States.Format":         {anyArgs, intrinsicFormat},
	"States.StringToJson":   {oneArg, intrinsicStringToJSON},
	"States.JsonToString":   {oneArg, func(_ string, args []any) (any, error) { return Compact(args[0]), nil }},
	"States.Array":          {anyArgs, func(_ string, args []any) (any, error) { return args, nil }},
	"States.ArrayPartition": {twoArgs, intrinsicArrayPartition},
	"States.ArrayContains":  {twoArgs, intrinsicArrayContains},
	"States.ArrayRange":     {threeArgs, intrinsicArrayRange},
	"States.ArrayGetItem":   {twoArgs, intrinsicArrayGetItem},
	"States.ArrayLength":    {oneArg, intrinsicArrayLength},
	"States.ArrayUnique":    {oneArg, intrinsicArrayUnique},
	"States.Base64Encode":   {oneArg, intrinsicBase64},
	"States.Base64Decode":   {oneArg, intrinsicBase64},
	"States.Hash":           {twoArgs, intrinsicHash},
	"States.JsonMerge":      {threeArgs, intrinsicJSONMerge},
	"States.MathRandom":     {anyArgs, intrinsicMathRandom},
	"States.MathAdd":        {twoArgs, intrinsicMathAdd},
	"States.StringSplit":    {twoArgs, intrinsicStringSplit},
	"States.UUID":           {anyArgs, func(string, []any) (any, error) { return NewUUID(), nil }},
}

func (s *scope) evalCall(c *intrinsicCall) (any, error) {
	args, err := s.evalArgs(c)
	if err != nil {
		return nil, err
	}

	f, ok := intrinsics[c.name]
	if !ok {
		return nil, valueError("Unknown intrinsic function '" + c.name + "'.")
	}

	if f.arity != anyArgs && len(args) != f.arity {
		return nil, arityError(c.name, f.arity, len(args))
	}

	return f.fn(c.name, args)
}

func arityError(name string, want, got int) error {
	return valueError("Function " + name + " takes " + strconv.Itoa(want) + " arguments, got " + strconv.Itoa(got) +
		".")
}

func intrinsicFormat(name string, args []any) (any, error) {
	if len(args) == 0 {
		return nil, arityError(name, oneArg, 0)
	}

	format, ok := args[0].(string)
	if !ok {
		return nil, typeError("Expected a string format.")
	}

	return pyFormat(format, args[1:])
}

func intrinsicStringToJSON(_ string, args []any) (any, error) {
	text, _ := args[0].(string)
	if strings.TrimSpace(text) == "" {
		return jsonNull, nil
	}

	v, err := ParseJSON(text)
	if err != nil {
		return nil, &pyError{kind: "JSONDecodeError", msg: err.Error()}
	}

	return v, nil
}

// jsonNull is the JSON null as a value.
var jsonNull any

func intrinsicArrayPartition(_ string, args []any) (any, error) {
	size, ok := toFloat(args[1])
	if !ok || isBool(args[1]) {
		return nil, typeError("Expected an integer value as chunk_size, but got " + pyStr(args[1]) + ".")
	}

	chunk := int(math.RoundToEven(size))
	if chunk < 0 {
		return nil, valueError("Expected a non-zero, positive integer as chuck_size, but got " +
			strconv.Itoa(chunk) + ".")
	}

	arr, ok := args[0].([]any)
	if !ok {
		return nil, typeError("Expected an array type as first argument, but got " + pyStr(args[0]) + ".")
	}

	if chunk == 0 {
		return nil, valueError("range() arg 3 must not be zero")
	}

	out := []any{}
	for i := 0; i < len(arr); i += chunk {
		out = append(out, append([]any{}, arr[i:min(i+chunk, len(arr))]...))
	}

	return out, nil
}

func intrinsicArrayContains(_ string, args []any) (any, error) {
	arr, ok := args[0].([]any)
	if !ok {
		return nil, typeError("Expected an array type as first argument, but got " + pyStr(args[0]) + ".")
	}

	for _, x := range arr {
		if pyEqual(x, args[1]) {
			return true, nil
		}
	}

	return false, nil
}

// maxArrayRange is the most items States.ArrayRange makes.
const maxArrayRange = 1000

func intrinsicArrayRange(name string, args []any) (any, error) {
	// Python's integers do not overflow, so the bounds are big integers: an
	// int64 sum could wrap and never reach the last value.
	var r [threeArgs]*big.Int

	for i := range r {
		n, ok := pyRound(args[i])
		if !ok {
			return nil, typeError("Expected 3 integer arguments for function type '" + name +
				"', but got: '" + pyStr(args) + "'.")
		}

		r[i] = n
	}

	first, last, step := r[0], r[1], r[2]
	if step.Sign() <= 0 {
		return nil, valueError("Expected step argument to be non negative, but got: '" + step.String() + "'.")
	}

	// len(range(first, last + 1, step)).
	n := new(big.Int)
	if last.Cmp(first) >= 0 {
		n.Sub(last, first)
		n.Quo(n, step)
		n.Add(n, big.NewInt(1))
	}

	if n.Cmp(big.NewInt(maxArrayRange)) > 0 {
		return nil, valueError("Arrays cannot contain more than 1000 items, size: " + n.String() + ".")
	}

	count := int(n.Int64())
	out := make([]any, 0, count)
	v := new(big.Int).Set(first)

	for range count {
		out = append(out, bigNumber(v))
		v.Add(v, step)
	}

	return out, nil
}

// pyRound is Python's round() of a number: an integer as it is, a float to
// the nearest integer, ties to even. A boolean, a string or a float with no
// integer value is refused.
func pyRound(v any) (*big.Int, bool) {
	switch t := v.(type) {
	case int64:
		return big.NewInt(t), true
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return nil, false
		}

		n, _ := big.NewFloat(math.RoundToEven(t)).Int(nil)

		return n, true
	default:
		return nil, false
	}
}

// bigNumber is n as a JSON value: an int64 when it fits one, a float
// otherwise.
func bigNumber(n *big.Int) any {
	if n.IsInt64() {
		return n.Int64()
	}

	f, _ := new(big.Float).SetInt(n).Float64()

	return f
}

func intrinsicArrayGetItem(_ string, args []any) (any, error) {
	index, ok := args[1].(int64)
	if !ok {
		return nil, typeError("Expected an integer index value, but got '" + pyStr(args[1]) + "'.")
	}

	arr, ok := args[0].([]any)
	if !ok {
		return nil, typeError("Expected an array type, but got '" + pyStr(args[0]) + "'.")
	}

	i := int(index)
	if i < 0 {
		i += len(arr)
	}

	if i < 0 || i >= len(arr) {
		return nil, &pyError{kind: "IndexError", msg: "list index out of range"}
	}

	return arr[i], nil
}

func intrinsicArrayLength(_ string, args []any) (any, error) {
	arr, ok := args[0].([]any)
	if !ok {
		return nil, typeError("Expected an array type, but got '" + pyStr(args[0]) + "'.")
	}

	return int64(len(arr)), nil
}

func intrinsicArrayUnique(_ string, args []any) (any, error) {
	arr, ok := args[0].([]any)
	if !ok {
		return nil, typeError("Expected an array type, but got '" + pyStr(args[0]) + "'.")
	}

	out := []any{}

	for _, x := range arr {
		if !slices.ContainsFunc(out, func(y any) bool { return pyEqual(x, y) }) {
			out = append(out, x)
		}
	}

	return out, nil
}

func intrinsicBase64(name string, args []any) (any, error) {
	text, ok := args[0].(string)
	if !ok {
		return nil, typeError("object of type '" + typeName(args[0]) + "' has no len()")
	}

	if n := len([]rune(text)); n > maxIntrinsicInput {
		return nil, valueError("Maximum input string for function type '" + name + "' is '10000', but got '" +
			strconv.Itoa(n) + "'.")
	}

	if !isASCII(text) {
		return nil, &pyError{kind: "UnicodeEncodeError", msg: "'ascii' codec can't encode characters"}
	}

	if name == "States.Base64Encode" {
		return base64.StdEncoding.EncodeToString([]byte(text)), nil
	}

	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, &pyError{kind: "Error", msg: "Incorrect padding"}
	}

	if !isASCII(string(raw)) {
		return nil, &pyError{kind: "UnicodeDecodeError", msg: "'ascii' codec can't decode bytes"}
	}

	return string(raw), nil
}

func intrinsicJSONMerge(_ string, args []any) (any, error) {
	if deep, ok := args[2].(bool); !ok || deep {
		return nil, valueError("Currently, Step Functions only supports the shallow merging mode; " +
			"therefore, you must specify the boolean value as false.")
	}

	fst, ok1 := args[0].(*Object)
	snd, ok2 := args[1].(*Object)

	if !ok1 || !ok2 {
		return nil, typeError("Expected a JSON object as merge argument.")
	}

	merged, _ := clone(fst).(*Object)
	for _, k := range snd.Keys() {
		merged.Set(k, clone(snd.Value(k)))
	}

	return merged, nil
}

func intrinsicMathRandom(name string, args []any) (any, error) {
	if len(args) != twoArgs && len(args) != threeArgs {
		return nil, arityError(name, twoArgs, len(args))
	}

	start, err := javaInt(args[0], "start")
	if err != nil {
		return nil, err
	}

	end, err := javaInt(args[1], "end")
	if err != nil {
		return nil, err
	}

	if end < start {
		return nil, valueError("empty range for randrange()")
	}

	r := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) //nolint:gosec // Not for secrets.

	if len(args) == threeArgs {
		seed, err := javaInt(args[2], "seed")
		if err != nil {
			return nil, err
		}

		r = rand.New(rand.NewPCG(uint64(seed), 0)) //nolint:gosec // A seeded draw has to repeat.
	}

	return start + r.Int64N(end-start+1), nil
}

func intrinsicHash(name string, args []any) (any, error) { return hashOf(name, args[0], args[1]) }

func intrinsicMathAdd(_ string, args []any) (any, error) {
	a, err := javaInt(args[0], "")
	if err != nil {
		return nil, err
	}

	b, err := javaInt(args[1], "")
	if err != nil {
		return nil, err
	}

	return a + b, nil
}

func intrinsicStringSplit(_ string, args []any) (any, error) {
	delims, ok := args[1].(string)
	if !ok {
		return nil, valueError("Expected string value as delimiting characters, but got '" + pyStr(args[1]) + "'.")
	}

	text, ok := args[0].(string)
	if !ok {
		return nil, typeError("expected string or bytes-like object")
	}

	out := []any{}

	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(delims, r) }) {
		out = append(out, part)
	}

	return out, nil
}

func isBool(v any) bool {
	_, ok := v.(bool)

	return ok
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

// half moves a float so that flooring it rounds half up.
const half = 0.5

// javaInt is LocalStack's _validate_integer_value: an int as it is, and a
// float rounded half up as Java's Math.round rounds it for MathAdd, or
// truncated for MathRandom's named arguments.
func javaInt(v any, what string) (int64, error) {
	switch t := v.(type) {
	case int64:
		return t, nil
	case float64:
		if what != "" {
			return int64(t), nil
		}

		return int64(math.Floor(t + half)), nil
	}

	if what != "" {
		return 0, typeError("Expected integer value for " + what + ", but got: '" + pyStr(v) + "'.")
	}

	return 0, typeError("Expected integer value, but got: '" + pyStr(v) + "'.")
}

// newHash is a hash of the algorithm States.Hash and $hash know by name, nil
// for a name that is none.
func newHash(name string) hash.Hash {
	switch name {
	case "MD5":
		return md5.New() //nolint:gosec // States.Hash offers MD5 as AWS does.
	case "SHA-1":
		return sha1.New() //nolint:gosec // States.Hash offers SHA-1 as AWS does.
	case "SHA-256":
		return sha256.New()
	case "SHA-384":
		return sha512.New384()
	case "SHA-512":
		return sha512.New()
	default:
		return nil
	}
}

func hashOf(name string, data, algorithm any) (any, error) {
	hashName, _ := algorithm.(string)

	h := newHash(hashName)
	if h == nil {
		return nil, valueError("Unknown hash function '" + pyStr(algorithm) + "'.")
	}

	text, ok := data.(string)
	if !ok {
		return nil, typeError("Expected string type as input data for function type '" + name +
			"', but got: '" + pyStr(data) + "'.")
	}

	if n := len([]rune(text)); n > maxIntrinsicInput {
		//nolint:dupword // LocalStack's message says "for" twice.
		return nil, valueError("Maximum character input length for  for function type '" + name +
			"' is '10000', but got '" + strconv.Itoa(n) + "'.")
	}

	h.Write([]byte(text))

	return hex.EncodeToString(h.Sum(nil)), nil
}

// pyFormat is States.Format: each {} of format replaced by the next value, as
// Python's str.format with LocalStack's string forms of the values.
func pyFormat(format string, values []any) (any, error) {
	var b strings.Builder

	next := 0

	for i := 0; i < len(format); i++ {
		c := format[i]

		switch {
		case c == '{' && i+1 < len(format) && format[i+1] == '{':
			b.WriteByte('{')
			i++
		case c == '}' && i+1 < len(format) && format[i+1] == '}':
			b.WriteByte('}')
			i++
		case c == '{':
			end := strings.IndexByte(format[i:], '}')
			if end < 0 {
				return nil, valueError("Single '{' encountered in format string")
			}

			field := format[i+1 : i+end]
			idx := next

			if field != "" {
				n, err := strconv.Atoi(field)
				if err != nil {
					return nil, &pyError{kind: pyKeyError, msg: "'" + field + "'"}
				}

				idx = n
			} else {
				next++
			}

			if idx >= len(values) {
				return nil, &pyError{
					kind: "IndexError",
					msg:  "Replacement index " + strconv.Itoa(idx) + " out of range for positional args tuple",
				}
			}

			b.WriteString(formatRepr(values[idx]))

			i += end
		case c == '}':
			return nil, valueError("Single '}' encountered in format string")
		default:
			b.WriteByte(c)
		}
	}

	return b.String(), nil
}

// formatRepr is LocalStack's StringFormat._to_str_repr.
func formatRepr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		parts := make([]string, len(t))
		for i := range t {
			parts[i] = formatRepr(t[i])
		}

		return "[" + strings.Join(parts, ", ") + "]"
	case *Object:
		parts := make([]string, t.Len())
		for i, k := range t.Keys() {
			parts[i] = k + "=" + formatRepr(t.Value(k))
		}

		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return Spaced(v)
	}
}

// fnmatch is Python's fnmatch.fnmatch: * matches anything, ? one character
// and [...] a set.
func fnmatch(name, pattern string) bool {
	var b strings.Builder

	b.WriteString(`(?s)^`)

	runes := []rune(pattern)

	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; c {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteString(`.`)
		case '[':
			end := slices.Index(runes[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)

				continue
			}

			set := string(runes[i+1 : i+1+end])
			if strings.HasPrefix(set, "!") {
				set = "^" + set[1:]
			}

			b.WriteString("[" + strings.ReplaceAll(set, `\`, `\\`) + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}

	b.WriteString(`$`)

	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}

	return re.MatchString(name)
}

// The bits a version 4 UUID sets in its version and variant bytes.
const (
	uuidVersionKeep = 0x0f
	uuidVersion4    = 0x40
	uuidVariantKeep = 0x3f
	uuidVariant     = 0x80
)

// NewUUID is a random version 4 UUID.
func NewUUID() string {
	var b [16]byte

	// crypto/rand.Read never returns an error.
	_, _ = crand.Read(b[:])

	b[6] = b[6]&uuidVersionKeep | uuidVersion4
	b[8] = b[8]&uuidVariantKeep | uuidVariant

	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" + hex.EncodeToString(b[6:8]) + "-" +
		hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:16])
}
