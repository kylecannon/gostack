package asl

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// A JSONPath here is the dialect LocalStack evaluates with jsonpath_ng's
// extended parser: $ followed by .name, ..name, .*, ['name'], [n], [*],
// [start:end:step], [a,b] and [?(@.path op literal)] filters.

// pathStep is one step of a parsed path.
type pathStep struct {
	kind stepKind
	name string
	// names are the members of a union of names.
	names []string
	index int
	// indexes are the members of a union of indexes.
	indexes []int
	// start, end and step bound a slice; hasStart and hasEnd say whether
	// they were written.
	start, end, step int
	hasStart, hasEnd bool
	filter           *pathFilter
}

type stepKind int

const (
	stepField stepKind = iota
	stepFields
	stepDescend
	stepWildcard
	stepIndex
	stepIndexes
	stepSlice
	stepFilter
)

// pathFilter is a filter's condition: the value at path, compared with op to
// value, or only present when op is "".
type pathFilter struct {
	path  []pathStep
	op    string
	value any
	and   *pathFilter
}

// errPath is the error for a path that does not parse.
var errPath = errors.New("invalid JSONPath")

// parsePath parses a JSONPath that starts with $.
func parsePath(text string) ([]pathStep, error) {
	if !strings.HasPrefix(text, "$") {
		return nil, errPath
	}

	p := pathParser{s: text, i: 1}

	steps, err := p.steps(false)
	if err != nil {
		return nil, err
	}

	return steps, nil
}

type pathParser struct {
	s string
	i int
}

func (p *pathParser) more() bool { return p.i < len(p.s) }

func (p *pathParser) skipSpace() {
	for p.more() && p.s[p.i] == ' ' {
		p.i++
	}
}

// steps parses steps until the end, or in a filter until a character that
// cannot continue a path.
//
//nolint:revive // flag-parameter: where the path sits, which decides where it may end.
func (p *pathParser) steps(inFilter bool) ([]pathStep, error) {
	var steps []pathStep

	for p.more() {
		c := p.s[p.i]

		switch {
		case c == '.' && strings.HasPrefix(p.s[p.i:], ".."):
			p.i += 2

			name := p.name()
			if name == "" {
				return nil, errPath
			}

			steps = append(steps, pathStep{kind: stepDescend, name: name})
		case c == '.':
			p.i++

			if p.more() && p.s[p.i] == '[' {
				continue
			}

			if p.more() && p.s[p.i] == '*' {
				p.i++
				steps = append(steps, pathStep{kind: stepWildcard})

				continue
			}

			name := p.name()
			if name == "" {
				return nil, errPath
			}

			steps = append(steps, pathStep{kind: stepField, name: name})
		case c == '[':
			step, err := p.bracket()
			if err != nil {
				return nil, err
			}

			steps = append(steps, step)
		default:
			if inFilter {
				return steps, nil
			}

			return nil, errPath
		}
	}

	return steps, nil
}

// name reads a member name after a dot.
func (p *pathParser) name() string {
	start := p.i
	for p.more() && !strings.ContainsRune(".[]()=!<>&| ", rune(p.s[p.i])) {
		p.i++
	}

	return p.s[start:p.i]
}

// bracket reads a step in brackets.
func (p *pathParser) bracket() (pathStep, error) {
	p.i++ // [
	p.skipSpace()

	if !p.more() {
		return pathStep{}, errPath
	}

	switch p.s[p.i] {
	case '*':
		p.i++

		return pathStep{kind: stepWildcard}, p.close()
	case '?':
		p.i++

		f, err := p.filter()
		if err != nil {
			return pathStep{}, err
		}

		return pathStep{kind: stepFilter, filter: f}, p.close()
	case '\'', '"':
		var names []string

		for {
			name, err := p.quoted()
			if err != nil {
				return pathStep{}, err
			}

			names = append(names, name)

			p.skipSpace()

			if p.more() && p.s[p.i] == ',' {
				p.i++
				p.skipSpace()

				continue
			}

			break
		}

		if len(names) == 1 {
			return pathStep{kind: stepField, name: names[0]}, p.close()
		}

		return pathStep{kind: stepFields, names: names}, p.close()
	default:
		return p.indexes()
	}
}

func (p *pathParser) close() error {
	p.skipSpace()

	if !p.more() || p.s[p.i] != ']' {
		return errPath
	}

	p.i++

	return nil
}

// quoted reads a quoted name. A backslash escapes the next byte in a
// double-quoted name and is itself in a single-quoted one: LocalStack hands
// jsonpath_ng the path as the definition's JSON spells it, so its unescaping
// gives back the decoded definition's text.
func (p *pathParser) quoted() (string, error) {
	if !p.more() || (p.s[p.i] != '\'' && p.s[p.i] != '"') {
		return "", errPath
	}

	q := p.s[p.i]
	p.i++

	var b strings.Builder

	for p.more() {
		c := p.s[p.i]
		p.i++

		switch {
		case c == q:
			return b.String(), nil
		case c == '\\' && q == '"' && p.more():
			b.WriteByte(p.s[p.i])
			p.i++
		default:
			b.WriteByte(c)
		}
	}

	return "", errPath
}

// integer reads an optional signed integer.
func (p *pathParser) integer() (int, bool) {
	p.skipSpace()

	start := p.i
	if p.more() && p.s[p.i] == '-' {
		p.i++
	}

	for p.more() && isDigit(p.s[p.i]) {
		p.i++
	}

	if start == p.i || p.s[start:p.i] == "-" {
		p.i = start

		return 0, false
	}

	n, err := strconv.Atoi(p.s[start:p.i])

	return n, err == nil
}

// indexes reads [n], [n,m] or a slice.
func (p *pathParser) indexes() (pathStep, error) {
	first, ok := p.integer()
	p.skipSpace()

	if p.more() && p.s[p.i] == ':' {
		step := pathStep{kind: stepSlice, start: first, hasStart: ok, step: 1}
		p.i++

		step.end, step.hasEnd = p.integer()
		p.skipSpace()

		if p.more() && p.s[p.i] == ':' {
			p.i++

			if n, found := p.integer(); found {
				step.step = n
			}
		}

		if step.step == 0 {
			return pathStep{}, errPath
		}

		return step, p.close()
	}

	if !ok {
		return pathStep{}, errPath
	}

	list := []int{first}

	for p.more() && p.s[p.i] == ',' {
		p.i++

		n, ok := p.integer()
		if !ok {
			return pathStep{}, errPath
		}

		list = append(list, n)
		p.skipSpace()
	}

	if len(list) == 1 {
		return pathStep{kind: stepIndex, index: first}, p.close()
	}

	return pathStep{kind: stepIndexes, indexes: list}, p.close()
}

// filter reads (@.path op literal [&& ...]).
func (p *pathParser) filter() (*pathFilter, error) {
	p.skipSpace()

	paren := p.more() && p.s[p.i] == '('
	if paren {
		p.i++
	}

	f, err := p.condition()
	if err != nil {
		return nil, err
	}

	if paren {
		p.skipSpace()

		if !p.more() || p.s[p.i] != ')' {
			return nil, errPath
		}

		p.i++
	}

	return f, nil
}

var filterOps = []string{"==", "!=", "<=", ">=", "<", ">", "="}

func (p *pathParser) condition() (*pathFilter, error) {
	p.skipSpace()

	if !p.more() || p.s[p.i] != '@' {
		return nil, errPath
	}

	p.i++

	path, err := p.steps(true)
	if err != nil {
		return nil, err
	}

	f := &pathFilter{path: path}

	p.skipSpace()

	for _, op := range filterOps {
		if strings.HasPrefix(p.s[p.i:], op) {
			p.i += len(op)
			f.op = op

			if op == "=" {
				f.op = "=="
			}

			f.value, err = p.literal()
			if err != nil {
				return nil, err
			}

			break
		}
	}

	p.skipSpace()

	switch {
	case strings.HasPrefix(p.s[p.i:], "&&"):
		p.i += 2
	case strings.HasPrefix(p.s[p.i:], "&"):
		p.i++
	default:
		return f, nil
	}

	f.and, err = p.condition()

	return f, err
}

// literal reads the value a filter compares with.
func (p *pathParser) literal() (any, error) {
	p.skipSpace()

	if !p.more() {
		return nil, errPath
	}

	switch c := p.s[p.i]; {
	case c == '\'' || c == '"':
		return p.quoted()
	case strings.HasPrefix(p.s[p.i:], "true"):
		p.i += 4

		return true, nil
	case strings.HasPrefix(p.s[p.i:], "false"):
		p.i += 5

		return false, nil
	case strings.HasPrefix(p.s[p.i:], "null"):
		p.i += 4

		return jsonNull, nil
	default:
		start := p.i
		for p.more() && strings.ContainsRune("+-.eE0123456789", rune(p.s[p.i])) {
			p.i++
		}

		if start == p.i {
			return nil, errPath
		}

		return parseNumber(p.s[start:p.i]), nil
	}
}

// pathMatch is one value a path found, and whether the last step that found it
// was an index into an array, which jsonpath_ng reports as an Index path.
type pathMatch struct {
	value   any
	byIndex bool
}

// findPath is every value steps find in v.
func findPath(steps []pathStep, v any) []pathMatch {
	matches := []pathMatch{{value: v}}

	for i := range steps {
		var next []pathMatch

		for _, m := range matches {
			next = steps[i].find(m.value, next)
		}

		matches = next
		if len(matches) == 0 {
			break
		}
	}

	return matches
}

func (s *pathStep) find(v any, out []pathMatch) []pathMatch {
	switch s.kind {
	case stepField:
		return members(v, []string{s.name}, out)
	case stepFields:
		return members(v, s.names, out)
	case stepWildcard:
		return wildcard(v, out)
	case stepDescend:
		return descend(s.name, v, out)
	case stepIndex:
		return elements(v, []int{s.index}, out)
	case stepIndexes:
		return elements(v, s.indexes, out)
	case stepSlice:
		a, ok := v.([]any)
		if !ok {
			return out
		}

		for _, i := range s.sliceIndexes(len(a)) {
			out = append(out, pathMatch{value: a[i], byIndex: true})
		}
	case stepFilter:
		a, ok := v.([]any)
		if !ok {
			return out
		}

		for _, x := range a {
			if s.filter.holds(x) {
				out = append(out, pathMatch{value: x, byIndex: true})
			}
		}
	default:
	}

	return out
}

// members is each of the named members of v, when v is an object.
func members(v any, names []string, out []pathMatch) []pathMatch {
	o, ok := v.(*Object)
	if !ok {
		return out
	}

	for _, name := range names {
		if x, found := o.Get(name); found {
			out = append(out, pathMatch{value: x})
		}
	}

	return out
}

// wildcard is every member or element of v.
func wildcard(v any, out []pathMatch) []pathMatch {
	switch t := v.(type) {
	case *Object:
		for _, k := range t.Keys() {
			out = append(out, pathMatch{value: t.Value(k)})
		}
	case []any:
		for _, x := range t {
			out = append(out, pathMatch{value: x, byIndex: true})
		}
	default:
	}

	return out
}

// elements is each element of v at the given indexes, counting a negative
// index from the end, when v is an array.
func elements(v any, indexes []int, out []pathMatch) []pathMatch {
	a, ok := v.([]any)
	if !ok {
		return out
	}

	for _, i := range indexes {
		if i < 0 {
			i += len(a)
		}

		if i >= 0 && i < len(a) {
			out = append(out, pathMatch{value: a[i], byIndex: true})
		}
	}

	return out
}

// sliceIndexes are the indexes a slice selects from an array of n, as Python
// slices.
func (s *pathStep) sliceIndexes(n int) []int {
	// Python's slice.indices: a bound counts from the end when negative and is
	// clamped to the array, which a negative step reaches from its end.
	lo, hi := 0, n
	if s.step < 0 {
		lo, hi = -1, n-1
	}

	bound := func(i int, set bool, def int) int {
		if !set {
			return def
		}

		if i < 0 {
			i += n
		}

		return max(lo, min(i, hi))
	}

	var out []int

	if s.step > 0 {
		end := bound(s.end, s.hasEnd, hi)
		for i := bound(s.start, s.hasStart, lo); i < end; i += s.step {
			out = append(out, i)
		}

		return out
	}

	end := bound(s.end, s.hasEnd, lo)
	for i := bound(s.start, s.hasStart, hi); i > end; i += s.step {
		out = append(out, i)
	}

	return out
}

// descend is every member named name at or under v, v's own first.
func descend(name string, v any, out []pathMatch) []pathMatch {
	switch t := v.(type) {
	case *Object:
		if x, ok := t.Get(name); ok {
			out = append(out, pathMatch{value: x})
		}

		for _, k := range t.Keys() {
			out = descend(name, t.Value(k), out)
		}
	case []any:
		for _, x := range t {
			out = descend(name, x, out)
		}
	default:
	}

	return out
}

// holds reports whether x passes the filter.
func (f *pathFilter) holds(x any) bool {
	matches := findPath(f.path, x)
	if len(matches) == 0 {
		return false
	}

	if f.op != "" && !compareFilter(matches[0].value, f.op, f.value) {
		return false
	}

	return f.and == nil || f.and.holds(x)
}

func compareFilter(a any, op string, b any) bool {
	switch op {
	case "==":
		return pyEqual(a, b)
	case "!=":
		return !pyEqual(a, b)
	}

	if af, ok := toFloat(a); ok {
		bf, ok := toFloat(b)
		if !ok {
			return false
		}

		return compareOrdered(af, bf, op)
	}

	as, aok := a.(string)
	bs, bok := b.(string)

	if !aok || !bok {
		return false
	}

	return compareOrdered(as, bs, op)
}

func compareOrdered[T float64 | string](a, b T, op string) bool {
	switch op {
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	}

	return false
}

// noPathError is a path that found nothing in data.
type noPathError struct {
	path string
	data any
}

func (e *noPathError) Error() string {
	return "The JSONPath '" + e.path + "' could not be found in the input '" + Spaced(e.data) + "'"
}

var (
	// singletonIndex is LocalStack's pattern of a path that ends in one index,
	// whose single match is returned bare.
	singletonIndex = regexp.MustCompile(`\[\d+\]$`)
	// sliceOrWildcard is LocalStack's pattern of a path that answers [] when it
	// finds nothing.
	sliceOrWildcard = regexp.MustCompile(`\$(?:\.[^[]+\[(?:\*|\d*:\d*)\]|\[\*\])(?:\.[^[]+)*$`)
)

// extractJSON is LocalStack's extract_json: the value path finds in data. A
// path that finds nothing is an *noPathError, except a slice or wildcard over an
// array, which finds []. Several matches, or one found by an index, are a list,
// and a list of one found by a path that ends in [n] is its one value.
func extractJSON(path string, data any) (any, error) {
	if path == "$" {
		return data, nil
	}

	steps, err := parsePath(path)
	if err != nil {
		return nil, &noPathError{path: path, data: data}
	}

	matches := findPath(steps, data)
	if len(matches) == 0 {
		if sliceOrWildcard.MatchString(path) {
			return []any{}, nil
		}

		return nil, &noPathError{path: path, data: data}
	}

	if len(matches) > 1 || matches[0].byIndex {
		values := make([]any, len(matches))
		for i := range matches {
			values[i] = matches[i].value
		}

		if len(values) == 1 && singletonIndex.MatchString(path) {
			return values[0], nil
		}

		return values, nil
	}

	return matches[0].value, nil
}

// updateOrCreate is jsonpath_ng's update_or_create: data with value put at
// path, the objects and arrays on the way made where they are missing. Path $
// is value itself.
func updateOrCreate(path string, data, value any) (any, error) {
	steps, err := parsePath(path)
	if err != nil {
		return nil, err
	}

	return setAt(steps, data, value)
}

func setAt(steps []pathStep, data, value any) (any, error) {
	if len(steps) == 0 {
		return value, nil
	}

	s := steps[0]

	switch s.kind {
	case stepField:
		o, ok := data.(*Object)
		if !ok {
			o = NewObject()
		}

		cur, _ := o.Get(s.name)

		v, err := setAt(steps[1:], cur, value)
		if err != nil {
			return nil, err
		}

		o.Set(s.name, v)

		return o, nil
	case stepIndex:
		a, _ := data.([]any)

		i := s.index
		if i < 0 {
			i += len(a)
		}

		if i < 0 {
			return nil, errPath
		}

		for len(a) <= i {
			a = append(a, nil)
		}

		v, err := setAt(steps[1:], a[i], value)
		if err != nil {
			return nil, err
		}

		a[i] = v

		return a, nil
	default:
		return nil, errPath
	}
}
