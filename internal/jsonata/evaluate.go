package jsonata

import (
	"cmp"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// The evaluator is a port of jsonata.js's evaluate and its helpers. Each
// function keeps the name of the one it ports.

// lambda is a function defined in an expression, or a partial application.
type lambda struct {
	input      any
	env        *frame
	params     []string
	sig        *signature
	body       *node
	nativeBody any // *native or *goFunc: a partially applied builtin
	thunk      bool
	site       *callSite // its call site in env.state, the evaluation that made it
}

// native is a builtin, or a function registered from Go: jsonata.js's
// defineFunction objects.
type native struct {
	name   string
	arity  int      // the implementation's parameter count, used by the higher-order functions
	params []string // the implementation's parameter list, used by partial application
	sig    *signature
	fn     func(c *callCtx, args []any) (any, error)
	// owner is the evaluation that made the function, and site its call
	// site there. A builtin or registered function has none: evaluations
	// share it, so each keeps its call site in its own map.
	owner *evalState
	site  *callSite
}

// goFunc is a plain function value with no signature: a function passed as
// an argument, a regex matcher, its next(), a sort comparator.
type goFunc struct {
	arity  int
	params []string
	fn     func(args []any) (any, error)
	owner  *evalState // as for native
	site   *callSite
}

// callCtx is the this of a builtin: the calling scope and the context value.
type callCtx struct {
	env   *frame
	input any
}

// placeholder is the ? of a partial application.
type placeholder struct{}

func asError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return nil
}

func posError(code string, n *node, value any) *Error {
	e := &Error{Code: code, Value: value}
	if !n.noPos {
		e.setPosition(n.position)
	}
	return e
}

func evaluate(expr *node, input any, env *frame) (any, error) {
	st := env.state
	st.depth++
	err := st.guard()
	if err != nil {
		return nil, err
	}
	var result any
	switch expr.typ {
	case "path":
		result, err = evaluatePath(expr, input, env)
	case "binary":
		result, err = evaluateBinary(expr, input, env)
	case "unary":
		result, err = evaluateUnary(expr, input, env)
	case tokName:
		result = lookup(st, input, expr.name())
	case tokString, tokNumber, tokValue:
		result = expr.value
	case "wildcard":
		result, err = evaluateWildcard(st, input)
	case "descendant":
		result, err = evaluateDescendants(st, input)
	case "parent":
		result = env.lookup(expr.slot.label)
	case "condition":
		result, err = evaluateCondition(expr, input, env)
	case "template":
		result, err = evaluateTemplate(expr, input, env)
	case "block":
		result, err = evaluateBlock(expr, input, env)
	case "bind":
		result, err = evaluate(expr.rhs, input, env)
		if err == nil {
			env.bind(expr.lhs.name(), result)
		}
	case tokRegex:
		result = evaluateRegex(expr, st)
	case "function":
		result, err = evaluateFunction(expr, input, env, nil, false)
	case tokVariable:
		result = evaluateVariable(expr, input, env)
	case "lambda":
		result = evaluateLambda(expr, input, env)
	case "partial":
		result, err = evaluatePartialApplication(expr, input, env)
	case "apply":
		result, err = evaluateApplyExpression(expr, input, env)
	case "transform":
		result = evaluateTransformExpression(expr, env)
	default:
	}
	if err != nil {
		return nil, err
	}

	if expr.predicate != nil {
		for i, p := range expr.predicate {
			result, err = evaluateFilter(p.expr, result, env, i < len(expr.predicate)-1)
			if err != nil {
				return nil, err
			}
		}
	}
	if expr.typ != "path" && expr.group != nil {
		result, err = evaluateGroupExpression(expr.group.pairs, expr.group.position, result, env)
		if err != nil {
			return nil, err
		}
	}

	if arr, ok := result.(*Array); ok && arr.sequence && !arr.tupleStream {
		if expr.keepArray {
			arr.keepSingleton = true
		}
		switch len(arr.Items) {
		case 0:
			result = nil
		case 1:
			if !arr.keepSingleton {
				result = arr.Items[0]
			}
		default:
		}
	}
	st.depth--
	return result, nil
}

// items is the members of an array; anything else has none.
func items(v any) []any {
	if a, ok := v.(*Array); ok {
		return a.Items
	}
	return nil
}

func evaluatePath(expr *node, input any, env *frame) (any, error) {
	var inputSequence any
	if _, ok := input.(*Array); ok && expr.steps[0].typ != tokVariable {
		inputSequence = input
	} else {
		inputSequence = newSequence(input)
	}

	var resultSequence any
	isTupleStream := false
	var tupleBindings *Array
	var err error

	for i, step := range expr.steps {
		if step.tuple {
			isTupleStream = true
		}
		switch {
		case i == 0 && step.consarray:
			resultSequence, err = evaluate(step, inputSequence, env)
		case isTupleStream:
			tupleBindings, err = evaluateTupleStep(step, inputSequence, tupleBindings, env)
		default:
			resultSequence, err = evaluateStep(step, inputSequence, env, i == len(expr.steps)-1)
		}
		if err != nil {
			return nil, err
		}
		if !isTupleStream {
			if resultSequence == nil {
				break
			}
			if a, ok := resultSequence.(*Array); ok && len(a.Items) == 0 {
				break
			}
		}
		if !step.hasFocus {
			inputSequence = resultSequence
		}
	}

	if isTupleStream {
		if expr.tuple {
			resultSequence = tupleBindings
		} else {
			seq := newSequence()
			if tupleBindings != nil {
				err = env.state.work(len(tupleBindings.Items))
				if err != nil {
					return nil, err
				}
				seq.Items = make([]any, 0, len(tupleBindings.Items))
				for _, t := range tupleBindings.Items {
					seq.push(tupleContext(t))
				}
			}
			resultSequence = seq
		}
	}

	if expr.keepSingletonArray {
		if a, ok := resultSequence.(*Array); ok && a.cons && !a.sequence {
			resultSequence = newSequence(a)
		}
		if a, ok := resultSequence.(*Array); ok {
			if !a.sequence {
				// Not a sequence, so not built by this evaluation: it can be
				// the input's own array, which other evaluations read. Flag
				// a copy of the header; the clipped items reallocate on append.
				c := *a
				c.Items = slices.Clip(a.Items)
				a = &c
				resultSequence = a
			}
			a.keepSingleton = true
		}
	}

	if expr.group != nil {
		var in any
		if isTupleStream {
			in = tupleBindings
		} else {
			in = resultSequence
		}
		return evaluateGroupExpression(expr.group.pairs, expr.group.position, in, env)
	}
	return resultSequence, nil
}

// tupleContext is the context item of a tuple, or the value itself.
func tupleContext(t any) any {
	if tp, ok := t.(tuple); ok {
		return tp["@"]
	}
	return propertyOf(t, "@")
}

func createFrameFromTuple(env *frame, t any) *frame {
	f := newFrame(env)
	switch tp := t.(type) {
	case tuple:
		for k, v := range tp {
			f.bind(k, v)
		}
	case *Object:
		for _, k := range tp.keys {
			f.bind(k, tp.vals[k])
		}
	default:
	}
	return f
}

func evaluateStep(expr *node, input any, env *frame, lastStep bool) (any, error) {
	if expr.typ == "sort" {
		result, err := evaluateSortExpression(expr, input, env)
		if err != nil {
			return nil, err
		}
		if expr.stages != nil {
			return evaluateStages(expr.stages, result, env)
		}
		return result, nil
	}

	in := items(input)
	result := make([]any, 0, len(in))
	for _, item := range in {
		res, err := evaluate(expr, item, env)
		if err != nil {
			return nil, err
		}
		for i, st := range expr.stages {
			res, err = evaluateFilter(st.expr, res, env, i < len(expr.stages)-1)
			if err != nil {
				return nil, err
			}
		}
		if res != nil {
			result = append(result, res)
		}
	}

	if lastStep && len(result) == 1 {
		if a, ok := result[0].(*Array); ok && !a.sequence {
			return a, nil
		}
	}
	err := env.state.work(len(result))
	if err != nil {
		return nil, err
	}
	seq := &Array{sequence: true, Items: make([]any, 0, len(result))}
	for _, res := range result {
		if a, ok := res.(*Array); ok && !a.cons {
			err := env.state.checkArray(len(seq.Items) + len(a.Items))
			if err == nil {
				err = env.state.work(len(a.Items))
			}
			if err != nil {
				return nil, err
			}
			seq.Items = append(seq.Items, a.Items...)
		} else {
			seq.push(res)
		}
	}
	return seq, nil
}

func evaluateStages(stages []*stage, input any, env *frame) (any, error) {
	result := input
	var err error
	for i, st := range stages {
		switch st.typ {
		case "filter":
			chained := i < len(stages)-1 && stages[i+1].typ == "filter"
			result, err = evaluateFilter(st.expr, result, env, chained)
			if err != nil {
				return nil, err
			}
		case "index":
			for ee, t := range items(result) {
				err = env.state.tick()
				if err != nil {
					return nil, err
				}
				if tp, ok := t.(tuple); ok {
					tp[st.value] = float64(ee)
				}
			}
		default:
		}
	}
	return result, nil
}

func evaluateTupleStep(expr *node, input any, tupleBindings *Array, env *frame) (*Array, error) {
	if expr.typ == "sort" {
		var result any
		var err error
		if tupleBindings != nil {
			result, err = evaluateSortExpression(expr, tupleBindings, env)
		} else {
			var sorted any
			sorted, err = evaluateSortExpression(expr, input, env)
			if err == nil {
				seq := &Array{sequence: true, tupleStream: true}
				indexName := "undefined"
				if expr.hasIndex {
					indexName = expr.index
				}
				sortedItems := items(sorted)
				err = checkTuples(env.state, len(sortedItems))
				if err == nil {
					err = env.state.work(len(sortedItems))
				}
				if err != nil {
					return nil, err
				}
				for i, v := range sortedItems {
					seq.push(tuple{"@": v, indexName: float64(i)})
				}
				result = seq
			}
		}
		if err != nil {
			return nil, err
		}
		if expr.stages != nil {
			result, err = evaluateStages(expr.stages, result, env)
			if err != nil {
				return nil, err
			}
		}
		return toArray(result), nil
	}

	result := &Array{sequence: true, tupleStream: true}
	var bindings []any
	if tupleBindings == nil {
		in := items(input)
		err := checkTuples(env.state, len(in))
		if err == nil {
			err = env.state.work(len(in))
		}
		if err != nil {
			return nil, err
		}
		bindings = make([]any, len(in))
		for i, it := range in {
			bindings[i] = tuple{"@": it}
		}
	} else {
		bindings = tupleBindings.Items
	}

	// held is what the stream built so far counts against MaxLength.
	held := 0
	for _, tb := range bindings {
		stepEnv := createFrameFromTuple(env, tb)
		context := tupleContext(tb)
		res, err := evaluate(expr, context, stepEnv)
		if err != nil {
			return nil, err
		}
		if res == nil {
			continue
		}
		arr, isArr := res.(*Array)
		if !isArr || (arr.cons && expr.stages == nil) {
			arr = &Array{Items: []any{res}}
		}
		for bb, v := range arr.Items {
			t := tupleCopy(tb)
			if arr.tupleStream {
				if vt, ok := v.(tuple); ok {
					maps.Copy(t, vt)
				}
			} else {
				if expr.focus != "" {
					t[expr.focus] = v
					t["@"] = context
				} else {
					t["@"] = v
				}
				if expr.index != "" {
					t[expr.index] = float64(bb)
				}
				if expr.ancestor != nil {
					t[expr.ancestor.label] = context
				}
			}
			// Each tuple copies the bindings, and one step can make as many
			// tuples as its input times its result, so the stream is
			// checked against MaxLength, for what its tuples hold, and the
			// timeout as it grows.
			held = addTupleCost(held, tupleCost(len(arr.Items), len(t)))
			err = env.state.checkArray(held)
			if err == nil {
				err = env.state.tick()
			}
			if err != nil {
				return nil, err
			}
			result.push(t)
		}
	}

	if expr.stages != nil {
		r, err := evaluateStages(expr.stages, result, env)
		if err != nil {
			return nil, err
		}
		return toArray(r), nil
	}
	return result, nil
}

// tupleWeight is what one tuple counts for against MaxLength. A tuple is a
// map of its bindings, which takes about as much memory as sixteen items of
// an array, so a tuple stream at the bound holds about what an array at the
// bound does.
const tupleWeight = 16

// checkTuples fails D2015 for a tuple stream of n tuples past MaxLength.
func checkTuples(st *evalState, n int) error {
	if n > math.MaxInt/tupleWeight {
		return st.checkArray(math.MaxInt)
	}
	return st.checkArray(n * tupleWeight)
}

// tupleCost is what one tuple a step makes counts against MaxLength, given
// how many tuples the step made from the tuple it read and how many
// bindings the new tuple holds. A step that makes several shares the values
// it binds among them, as a join does, and each counts tupleWeight. A step
// that makes one tuple for each it reads, as a chain of focus bindings
// does, can bind a value of its own to every tuple at every step, and a
// tuple holding one more binding of an object holds, measured, about 600
// bytes more: each binding past the context counts tupleWeight.
func tupleCost(made, bindings int) int {
	if made > 1 {
		return tupleWeight
	}
	return tupleWeight * max(1, bindings-1)
}

// addTupleCost adds cost to held, stopping at math.MaxInt.
func addTupleCost(held, cost int) int {
	if held > math.MaxInt-cost {
		return math.MaxInt
	}
	return held + cost
}

func tupleCopy(t any) tuple {
	switch tp := t.(type) {
	case tuple:
		return tp.clone()
	case *Object:
		c := make(tuple, tp.Len()+1)
		for _, k := range tp.keys {
			c[k] = tp.vals[k]
		}
		return c
	}
	return tuple{}
}

// toArray makes v an array for the tuple-stream code, which only ever
// holds arrays there.
func toArray(v any) *Array {
	switch a := v.(type) {
	case *Array:
		return a
	case nil:
		return &Array{sequence: true, tupleStream: true}
	}
	return &Array{Items: []any{v}}
}

func evaluateFilter(predicate *node, input any, env *frame, chained bool) (any, error) {
	results := newSequence()
	in, isArr := input.(*Array)
	if isArr && in.tupleStream {
		results.tupleStream = true
	}
	if !isArr {
		in = newSequence(input)
	}
	if predicate.typ == tokNumber {
		f, _ := predicate.value.(float64)
		index := int(math.Floor(f))
		if index < 0 {
			index += len(in.Items)
		}
		if index >= 0 && index < len(in.Items) {
			item := in.Items[index]
			if item != nil {
				if a, ok := item.(*Array); ok {
					return a, nil
				}
				results.push(item)
			}
		}
		return results, nil
	}

	position := math.NaN()
	samePosition := true
	for index, item := range in.Items {
		context := item
		fenv := env
		if in.tupleStream {
			context = tupleContext(item)
			fenv = createFrameFromTuple(env, item)
		}
		res, err := evaluate(predicate, context, fenv)
		if err != nil {
			return nil, err
		}
		numeric, err := isNumeric(res)
		if err != nil {
			return nil, err
		}
		if numeric {
			res = &Array{Items: []any{res}}
		} else {
			samePosition = false
		}
		numbers, err := isArrayOfNumbers(env.state, res)
		if err != nil {
			return nil, err
		}
		if numbers {
			arr, _ := res.(*Array)
			for _, ires := range arr.Items {
				f, _ := ires.(float64)
				ii := math.Floor(f)
				if ii < 0 {
					ii += float64(len(in.Items))
				}
				if index > 0 && ii != position {
					samePosition = false
				}
				position = ii
				if ii == float64(index) {
					err = env.state.push(results, item)
					if err != nil {
						return nil, err
					}
				}
			}
			continue
		}
		b, err := boolize(env.state, res)
		if err != nil {
			return nil, err
		}
		if b {
			err = env.state.push(results, item)
			if err != nil {
				return nil, err
			}
		}
	}
	if chained && samePosition && len(results.Items) == 1 {
		if a, ok := results.Items[0].(*Array); ok {
			return a, nil
		}
	}
	return results, nil
}

func evaluateBinary(expr *node, input any, env *frame) (any, error) {
	lhs, err := evaluate(expr.lhs, input, env)
	if err != nil {
		return nil, err
	}
	op, _ := expr.value.(string)

	if op == "and" || op == "or" {
		rhs := func() (any, error) { return evaluate(expr.rhs, input, env) }
		result, berr := evaluateBooleanExpression(env.state, lhs, rhs, op)
		if berr != nil {
			e := asError(berr)
			if e != nil {
				if !e.hasPosition {
					e.setPosition(expr.position)
				}
				if e.Token == nil {
					e.Token = op
				}
			}
			return nil, berr
		}
		return result, nil
	}

	rhs, err := evaluate(expr.rhs, input, env)
	if err != nil {
		return nil, err
	}
	var result any
	switch op {
	case "+", "-", "*", "/", "%":
		result, err = evaluateNumericExpression(lhs, rhs, op)
	case "=", "!=":
		result = evaluateEqualityExpression(env.state, lhs, rhs, op)
	case "<", "<=", ">", ">=":
		err = env.state.work(stringWork(lhs, rhs))
		if err == nil {
			result, err = evaluateComparisonExpression(lhs, rhs, op)
		}
	case "&":
		result, err = evaluateStringConcat(env.state, lhs, rhs)
	case "..":
		result, err = evaluateRangeExpression(env.state, lhs, rhs)
	case "in":
		result, err = evaluateIncludesExpression(env.state, lhs, rhs)
	default:
	}
	if err != nil {
		e := asError(err)
		if e != nil {
			e.setPosition(expr.position)
			e.Token = op
		}
		return nil, err
	}
	return result, nil
}

func evaluateUnary(expr *node, input any, env *frame) (any, error) {
	switch expr.value {
	case "-":
		result, err := evaluate(expr.expression, input, env)
		if err != nil {
			return nil, err
		}
		if result == nil {
			return nil, nil
		}
		numeric, err := isNumeric(result)
		if err != nil {
			return nil, err
		}
		if numeric {
			f, _ := result.(float64)
			return -f, nil
		}
		e := &Error{Code: "D1002", Token: "-", Value: result}
		e.setPosition(expr.position)
		return nil, e
	case "[":
		result := &Array{Items: []any{}}
		for _, item := range expr.expressions {
			value, err := evaluate(item, input, env)
			if err != nil {
				return nil, err
			}
			if value == nil {
				continue
			}
			n := 1
			if va, ok := value.(*Array); ok && item.value != "[" {
				n = len(va.Items)
			}
			err = env.state.checkArray(len(result.Items) + n)
			if err == nil {
				err = env.state.work(n)
			}
			if err != nil {
				return nil, err
			}
			if item.value == "[" {
				result.push(value)
			} else {
				appendInto(result, value)
			}
		}
		if expr.consarray {
			result.cons = true
		}
		return result, nil
	case "{":
		return evaluateGroupExpression(expr.pairs, expr.position, input, env)
	}
	return nil, nil
}

// evaluateWildcard is evaluateWildcard. The result starts as a sequence; as
// with fn.append in jsonata.js, the first array value flattened into it
// makes it a plain array.
func evaluateWildcard(st *evalState, input any) (any, error) {
	out := newSequence()
	if a, ok := input.(*Array); ok && a.outerWrapper && len(a.Items) > 0 {
		input = a.Items[0]
	}
	var values []any
	switch t := input.(type) {
	case *Object:
		err := st.work(t.Len())
		if err != nil {
			return nil, err
		}
		values = make([]any, 0, t.Len())
		for _, k := range t.keys {
			values = append(values, t.vals[k])
		}
	case *Array:
		values = t.Items
	default:
		return out, nil
	}
	for _, v := range values {
		if a, ok := v.(*Array); ok {
			out.sequence = false
			err := flatten(st, a, out, 0)
			if err != nil {
				return nil, err
			}
		} else {
			err := st.push(out, v)
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// flatten appends arg's members, and their members in turn, onto flattened.
func flatten(st *evalState, arg any, flattened *Array, depth int) error {
	a, ok := arg.(*Array)
	if !ok {
		err := st.checkArray(len(flattened.Items) + 1)
		if err == nil {
			err = st.push(flattened, arg)
		}
		return err
	}
	if depth > maxValueDepth {
		return depthError()
	}
	err := st.tick()
	if err != nil {
		return err
	}
	for _, it := range a.Items {
		err := flatten(st, it, flattened, depth+1)
		if err != nil {
			return err
		}
	}
	return nil
}

func evaluateDescendants(st *evalState, input any) (any, error) {
	if input == nil {
		return nil, nil
	}
	seq := newSequence()
	err := recurseDescendants(st, input, seq, 0)
	if err != nil {
		return nil, err
	}
	if len(seq.Items) == 1 {
		return seq.Items[0], nil
	}
	return seq, nil
}

func recurseDescendants(st *evalState, input any, results *Array, depth int) error {
	switch input.(type) {
	case *Array, *Object:
		if depth > maxValueDepth {
			return depthError()
		}
		err := st.tick()
		if err != nil {
			return err
		}
	default:
	}
	switch t := input.(type) {
	case *Array:
		for _, m := range t.Items {
			err := recurseDescendants(st, m, results, depth+1)
			if err != nil {
				return err
			}
		}
	case *Object:
		err := st.push(results, input)
		if err != nil {
			return err
		}
		for _, k := range t.keys {
			err := recurseDescendants(st, t.vals[k], results, depth+1)
			if err != nil {
				return err
			}
		}
	case *lambda, *native, *goFunc:
	default:
		err := st.push(results, input)
		if err != nil {
			return err
		}
	}
	return st.checkArray(len(results.Items))
}

func evaluateNumericExpression(lhs, rhs any, op string) (any, error) {
	if lhs != nil {
		n, err := isNumeric(lhs)
		if err != nil {
			return nil, err
		}
		if !n {
			return nil, &Error{Code: "T2001", Value: lhs}
		}
	}
	if rhs != nil {
		n, err := isNumeric(rhs)
		if err != nil {
			return nil, err
		}
		if !n {
			return nil, &Error{Code: "T2002", Value: rhs}
		}
	}
	if lhs == nil || rhs == nil {
		return nil, nil
	}
	l, _ := lhs.(float64)
	r, _ := rhs.(float64)
	switch op {
	case "+":
		return l + r, nil
	case "-":
		return l - r, nil
	case "*":
		return l * r, nil
	case "/":
		return l / r, nil
	case "%":
		return math.Mod(l, r), nil
	}
	return nil, nil
}

func evaluateEqualityExpression(st *evalState, lhs, rhs any, op string) any {
	if lhs == nil || rhs == nil {
		return false
	}
	eq := isDeepEqual(st, lhs, rhs)
	if op == "!=" {
		return !eq
	}
	return eq
}

func isComparable(v any) bool {
	switch v.(type) {
	case nil, string, float64:
		return true
	}
	return false
}

func evaluateComparisonExpression(lhs, rhs any, op string) (any, error) {
	if !isComparable(lhs) || !isComparable(rhs) {
		value := rhs
		switch lhs.(type) {
		case string, float64:
		default:
			value = lhs
		}
		return nil, &Error{Code: "T2010", Value: value}
	}
	if lhs == nil || rhs == nil {
		return nil, nil
	}
	switch l := lhs.(type) {
	case string:
		r, ok := rhs.(string)
		if !ok {
			return nil, &Error{Code: "T2009", Value: lhs, Value2: rhs}
		}
		return compareResult(compareUTF16(l, r), op), nil
	case float64:
		r, ok := rhs.(float64)
		if !ok {
			return nil, &Error{Code: "T2009", Value: lhs, Value2: rhs}
		}
		switch op {
		case "<":
			return l < r, nil
		case "<=":
			return l <= r, nil
		case ">":
			return l > r, nil
		case ">=":
			return l >= r, nil
		}
	default:
	}
	return nil, nil
}

func compareResult(c int, op string) bool {
	switch op {
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	}
	return c >= 0
}

func evaluateIncludesExpression(st *evalState, lhs, rhs any) (any, error) {
	if lhs == nil || rhs == nil {
		return false, nil
	}
	if a, ok := rhs.(*Array); ok {
		err := st.work(len(a.Items))
		if err != nil {
			return nil, err
		}
		for _, it := range a.Items {
			err = st.work(stringWork(it, lhs))
			if err != nil {
				return nil, err
			}
			if strictEqual(it, lhs) {
				return true, nil
			}
		}
		return false, nil
	}
	err := st.work(stringWork(rhs, lhs))
	if err != nil {
		return nil, err
	}
	return strictEqual(rhs, lhs), nil
}

func evaluateBooleanExpression(st *evalState, lhs any, evalrhs func() (any, error), op string) (any, error) {
	l, err := boolize(st, lhs)
	if err != nil {
		return nil, err
	}
	switch op {
	case "and":
		if !l {
			return false, nil
		}
	case "or":
		if l {
			return true, nil
		}
	default:
	}
	rhs, err := evalrhs()
	if err != nil {
		return nil, err
	}
	r, err := boolize(st, rhs)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// boolize is $boolean as a Go bool: undefined is false.
func boolize(st *evalState, v any) (bool, error) {
	b, err := boolean(st, v)
	if err != nil {
		return false, err
	}
	t, _ := b.(bool)
	return t, nil
}

func evaluateStringConcat(st *evalState, lhs, rhs any) (any, error) {
	l, err := castString(st, lhs)
	if err != nil {
		return nil, err
	}
	r, err := castString(st, rhs)
	if err != nil {
		return nil, err
	}
	err = st.checkString(len(l) + len(r))
	if err != nil {
		return nil, err
	}
	// The copy below is one pass over both strings, charged before it.
	err = st.work((len(l) + len(r)) >> 12)
	if err != nil {
		return nil, err
	}
	return l + r, nil
}

func castString(st *evalState, v any) (string, error) {
	if v == nil {
		return "", nil
	}
	s, err := stringValue(st, v, false)
	if err != nil {
		return "", err
	}
	return s, nil
}

func evaluateTemplate(expr *node, input any, env *frame) (any, error) {
	var b strings.Builder
	for _, part := range expr.parts {
		if part.expr == nil {
			err := env.state.work(len(part.text) >> 12)
			if err != nil {
				return nil, err
			}
			b.WriteString(part.text)
			continue
		}
		v, err := evaluate(part.expr, input, env)
		if err != nil {
			return nil, err
		}
		s, err := castString(env.state, v)
		if err != nil {
			e := asError(err)
			if e != nil {
				e.setPosition(part.position)
				e.Token = "{"
			}
			return nil, err
		}
		err = env.state.checkString(b.Len() + len(s))
		if err == nil {
			err = env.state.work(len(s) >> 12)
		}
		if err != nil {
			return nil, err
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

type groupEntry struct {
	data      any
	exprIndex int
	// owned is data once a second item made it an array this evaluation
	// built, which later items are appended to in place.
	owned *Array
}

func evaluateGroupExpression(pairs [][2]*node, position int, input any, env *frame) (any, error) {
	st := env.state
	var groupKeys []string
	groups := map[string]*groupEntry{}
	in, isArr := input.(*Array)
	reduce := isArr && in.tupleStream
	if !isArr {
		in = newSequence(input)
	}
	list := in.Items
	if len(list) == 0 && !reduce {
		list = []any{nil}
	}

	posErr := func(code string, value any) *Error {
		e := &Error{Code: code, Value: value}
		e.setPosition(position)
		return e
	}

	for _, item := range list {
		genv := env
		context := item
		if reduce {
			genv = createFrameFromTuple(env, item)
			context = tupleContext(item)
		}
		for pairIndex, pair := range pairs {
			key, err := evaluate(pair[0], context, genv)
			if err != nil {
				return nil, err
			}
			if key == nil {
				continue
			}
			k, ok := key.(string)
			if !ok {
				return nil, posErr("T1003", key)
			}
			if k == "_jsonata_lambda" || k == "_jsonata_function" {
				return nil, posErr("D1013", k)
			}
			if g, ok := groups[k]; ok {
				if g.exprIndex != pairIndex {
					return nil, posErr("D1009", k)
				}
				n := valueCount(item)
				if g.owned == nil {
					n += valueCount(g.data)
				}
				err = st.work(n)
				if err != nil {
					return nil, err
				}
				switch {
				case g.owned != nil:
					appendInto(g.owned, item)
				case g.data != nil && item != nil:
					g.owned, _ = appendValues(g.data, item).(*Array)
					g.data = g.owned
				default:
					g.data = appendValues(g.data, item)
				}
				if g.owned != nil {
					err = env.state.checkArray(len(g.owned.Items))
					if err != nil {
						return nil, err
					}
				}
			} else {
				groups[k] = &groupEntry{data: item, exprIndex: pairIndex}
				groupKeys = append(groupKeys, k)
			}
		}
	}

	// The groups' values are evaluated in the order the object keeps its keys.
	// Only the order is wanted here: a value that is undefined gets no key.
	order := orderedObject(st, groupKeys, nil).keys
	result := NewObject()
	for _, k := range order {
		entry := groups[k]
		context := entry.data
		genv := env
		if reduce {
			t, err := reduceTupleStream(st, entry.data)
			if err != nil {
				return nil, err
			}
			context = t["@"]
			delete(t, "@")
			genv = createFrameFromTuple(env, t)
		}
		value, err := evaluate(pairs[entry.exprIndex][1], context, genv)
		if err != nil {
			return nil, err
		}
		if value != nil {
			result.Set(k, value)
		}
	}
	return result, nil
}

// reduceTupleStream merges a group's tuples into one, each binding holding
// every tuple's value for it; each binding it copies ticks st.
func reduceTupleStream(st *evalState, stream any) (tuple, error) {
	a, ok := stream.(*Array)
	if !ok {
		return tupleCopy(stream), nil
	}
	if len(a.Items) == 0 {
		return tuple{}, nil
	}
	result := tupleCopy(a.Items[0])
	// owned holds the arrays this loop built, which it appends to in place
	// rather than copying once per tuple.
	owned := map[string]*Array{}
	for _, it := range a.Items[1:] {
		t, _ := it.(tuple)
		for k, v := range t {
			n := 1 + valueCount(v)
			if owned[k] == nil {
				n += valueCount(result[k])
			}
			err := st.work(n)
			if err != nil {
				return nil, err
			}
			if o := owned[k]; o != nil {
				appendInto(o, v)
				continue
			}
			merged := appendValues(result[k], v)
			if result[k] != nil && v != nil {
				owned[k], _ = merged.(*Array)
			}
			result[k] = merged
		}
	}
	return result, nil
}

func evaluateRangeExpression(st *evalState, lhs, rhs any) (any, error) {
	if lhs != nil {
		if f, ok := lhs.(float64); !ok || !isInteger(f) {
			return nil, &Error{Code: "T2003", Value: lhs}
		}
	}
	if rhs != nil {
		if f, ok := rhs.(float64); !ok || !isInteger(f) {
			return nil, &Error{Code: "T2004", Value: rhs}
		}
	}
	if lhs == nil || rhs == nil {
		return nil, nil
	}
	l, _ := lhs.(float64)
	r, _ := rhs.(float64)
	if l > r {
		return nil, nil
	}
	size := r - l + 1
	if size > 1e7 {
		return nil, &Error{Code: "D2014", Value: size}
	}
	n := int(size)
	err := st.checkArray(n)
	if err == nil {
		err = st.work(n)
	}
	if err != nil {
		return nil, err
	}
	// Counted, not stepped with v++: past 2^53 an increment is lost to
	// rounding and a stepped loop would never reach r.
	result := &Array{sequence: true, Items: make([]any, n)}
	for i := range n {
		result.Items[i] = l + float64(i)
	}
	return result, nil
}

func evaluateCondition(expr *node, input any, env *frame) (any, error) {
	cond, err := evaluate(expr.condition, input, env)
	if err != nil {
		return nil, err
	}
	b, err := boolize(env.state, cond)
	if err != nil {
		return nil, err
	}
	if b {
		return evaluate(expr.then, input, env)
	}
	if expr.els != nil {
		return evaluate(expr.els, input, env)
	}
	return nil, nil
}

func evaluateBlock(expr *node, input any, env *frame) (any, error) {
	f := newFrame(env)
	var result any
	for _, e := range expr.expressions {
		var err error
		result, err = evaluate(e, input, f)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func evaluateVariable(expr *node, input any, env *frame) any {
	name, _ := expr.value.(string)
	if name == "" {
		if a, ok := input.(*Array); ok && a.outerWrapper {
			if len(a.Items) > 0 {
				return a.Items[0]
			}
			return nil
		}
		return input
	}
	return env.lookup(name)
}

func evaluateSortExpression(expr *node, input any, env *frame) (any, error) {
	in, _ := input.(*Array)
	isTupleSort := in != nil && in.tupleStream
	termValue := func(term sortTerm, v any) (any, error) {
		if isTupleSort {
			return evaluate(term.expression, tupleContext(v), createFrameFromTuple(env, v))
		}
		return evaluate(term.expression, v, env)
	}
	comparator := func(a, b any) (bool, error) {
		comp := 0
		for _, term := range expr.terms {
			if comp != 0 {
				break
			}
			aa, err := termValue(term, a)
			if err != nil {
				return false, err
			}
			bb, err := termValue(term, b)
			if err != nil {
				return false, err
			}
			if aa == nil {
				if bb != nil {
					comp = 1
				}
				continue
			}
			if bb == nil {
				comp = -1
				continue
			}
			_, aStr := aa.(string)
			_, aNum := aa.(float64)
			_, bStr := bb.(string)
			_, bNum := bb.(float64)
			aOK, bOK := aStr || aNum, bStr || bNum
			if !aOK || !bOK {
				value := bb
				if !aOK {
					value = aa
				}
				e := &Error{Code: "T2008", Value: value}
				e.setPosition(expr.position)
				return false, e
			}
			if aStr != bStr {
				e := &Error{Code: "T2007", Value: aa, Value2: bb}
				e.setPosition(expr.position)
				return false, e
			}
			err = env.state.work(stringWork(aa, bb))
			if err != nil {
				return false, err
			}
			switch {
			case aa == bb:
				continue
			case lessThan(aa, bb):
				comp = -1
			default:
				comp = 1
			}
			if term.descending {
				comp = -comp
			}
		}
		return comp == 1, nil
	}
	if input == nil {
		return nil, nil
	}
	if in == nil || len(in.Items) <= 1 {
		return input, nil
	}
	sorted, err := mergeSort(env.state, in.Items, comparator)
	if err != nil {
		return nil, err
	}
	return &Array{Items: sorted}, nil
}

func lessThan(a, b any) bool {
	switch l := a.(type) {
	case string:
		r, _ := b.(string)
		return compareUTF16(l, r) < 0
	case float64:
		r, _ := b.(float64)
		return l < r
	}
	return false
}

// stringWork is the ticks comparing a and b counts for when both are
// strings: one for each 4 KiB of the shorter.
func stringWork(a, b any) int {
	l, lok := a.(string)
	r, rok := b.(string)
	if !lok || !rok {
		return 0
	}
	return min(len(l), len(r)) >> 12
}

// compareUTF16 orders two strings by UTF-16 code units, as JavaScript's <
// does. That is code point order except that a character from U+E000 to
// U+FFFF sorts after one past U+FFFF, whose first unit is a surrogate.
func compareUTF16(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	if i == len(a) || i == len(b) {
		return cmp.Compare(len(a), len(b))
	}
	for i > 0 && !utf8.RuneStart(a[i]) {
		i--
	}
	ua, ra := firstUTF16Unit(a[i:])
	ub, rb := firstUTF16Unit(b[i:])
	if ua != ub {
		return cmp.Compare(ua, ub)
	}
	return cmp.Compare(ra, rb)
}

// firstUTF16Unit is the first UTF-16 code unit of s and the code point it
// starts. A WTF-8 lone surrogate is its own unit.
func firstUTF16Unit(s string) (rune, rune) {
	if isSurrogateAt(s, 0) {
		u := rune(s[0]&0x0F)<<12 | rune(s[1]&0x3F)<<6 | rune(s[2]&0x3F)
		return u, u
	}
	r, _ := utf8.DecodeRuneInString(s)
	if r >= 0x10000 {
		return 0xD800 + (r-0x10000)>>10, r
	}
	return r, r
}

// mergeSort is the stable merge sort of functions.js's $sort: swap means
// the right item goes first. It returns a sorted copy of arr, and makes the
// comparisons functions.js makes in the same order, but merges through one
// scratch slice rather than copying each half at every level, so that it
// allocates two slices of arr's length. The copy ticks st, as each
// comparison swap makes should.
func mergeSort(st *evalState, arr []any, swap func(a, b any) (bool, error)) ([]any, error) {
	if len(arr) <= 1 {
		return arr, nil
	}
	err := st.work(len(arr))
	if err != nil {
		return nil, err
	}
	sorted := slices.Clone(arr)
	err = mergeSortInto(sorted, make([]any, len(arr)), swap)
	if err != nil {
		return nil, err
	}
	return sorted, nil
}

// mergeSortInto sorts a in place, with scratch as long as a.
func mergeSortInto(a, scratch []any, swap func(a, b any) (bool, error)) error {
	if len(a) <= 1 {
		return nil
	}
	middle := len(a) / 2
	err := mergeSortInto(a[:middle], scratch[:middle], swap)
	if err != nil {
		return err
	}
	err = mergeSortInto(a[middle:], scratch[middle:], swap)
	if err != nil {
		return err
	}
	copy(scratch, a)
	left, right := scratch[:middle], scratch[middle:len(a)]
	l, r, i := 0, 0, 0
	for l < len(left) && r < len(right) {
		s, err := swap(left[l], right[r])
		if err != nil {
			return err
		}
		if s {
			a[i] = right[r]
			r++
		} else {
			a[i] = left[l]
			l++
		}
		i++
	}
	i += copy(a[i:], left[l:])
	copy(a[i:], right[r:])
	return nil
}

// objectsWithin is every object and array reachable from v. A non-nil st
// is ticked for every member looked at.
func objectsWithin(st *evalState, v any) (map[any]bool, error) {
	seen := map[any]bool{}
	_, err := walkContainers(st, v, func(any) bool { return false }, seen)
	if err != nil {
		return nil, err
	}
	return seen, nil
}

// reaches reports whether target is v or is reachable from v. It ticks st
// for every member it looks at, so a large value stored many times by a
// transform still times out.
func reaches(st *evalState, v any, target *Object) (bool, error) {
	return walkContainers(st, v, func(c any) bool { return c == target }, map[any]bool{})
}

// walkContainers visits each object and array reachable from v once,
// recording it in seen, and stops early when stop returns true for one. A
// non-nil st is ticked for every member looked at.
func walkContainers(st *evalState, v any, stop func(any) bool, seen map[any]bool) (bool, error) {
	var pending []any
	visit := func(c any) bool {
		switch c.(type) {
		case *Object, *Array:
		default:
			return false
		}
		if seen[c] {
			return false
		}
		seen[c] = true
		if stop(c) {
			return true
		}
		pending = append(pending, c)
		return false
	}
	if visit(v) {
		return true, nil
	}
	for len(pending) > 0 {
		item := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		var obj *Object
		var keys []string
		var members []any
		switch t := item.(type) {
		case *Object:
			obj, keys = t, t.keys
		case *Array:
			members = t.Items
		default:
		}
		for i := range len(keys) + len(members) {
			err := st.tick()
			if err != nil {
				return false, err
			}
			var m any
			if i < len(keys) {
				m = obj.vals[keys[i]]
			} else {
				m = members[i-len(keys)]
			}
			if visit(m) {
				return true, nil
			}
		}
	}
	return false, nil
}

var transformerSig = mustSignature("<(oa):o>")

func mustSignature(s string) *signature {
	sig, err := parseSignature(s)
	if err != nil {
		panic(err)
	}
	return sig
}

func evaluateTransformExpression(expr *node, env *frame) any {
	transformer := func(_ *callCtx, args []any) (any, error) {
		obj := argAt(args, 0)
		if obj == nil {
			return nil, nil
		}
		cloneFn := env.lookup("clone")
		if !isFunction(cloneFn) {
			e := &Error{Code: "T2013"}
			e.setPosition(expr.position)
			return nil, e
		}
		result, err := apply(cloneFn, []any{obj}, nil, env)
		if err != nil {
			return nil, err
		}
		matches, err := evaluate(expr.pattern, result, env)
		if err != nil {
			return nil, err
		}
		if matches == nil {
			return result, nil
		}
		list := []any{matches}
		if a, ok := matches.(*Array); ok {
			list = a.Items
		}
		copied, err := objectsWithin(env.state, result)
		if err != nil {
			return nil, err
		}
		for _, m := range list {
			switch m.(type) {
			case *Object, *Array:
				if !copied[m] {
					e := &Error{Code: "D1014"}
					e.setPosition(expr.position)
					return nil, e
				}
			case *lambda, *native, *goFunc:
				e := &Error{Code: "D1014"}
				e.setPosition(expr.position)
				return nil, e
			default:
			}
		}
		for _, m := range list {
			update, err := evaluate(expr.update, m, env)
			if err != nil {
				return nil, err
			}
			if update != nil {
				u, ok := update.(*Object)
				if !ok {
					value := update
					if isFunction(update) {
						value = nil
					}
					return nil, posError("T2011", expr.update, value)
				}
				if target, ok := m.(*Object); ok {
					for _, k := range u.keys {
						v := u.vals[k]
						// Storing a value that reaches target would make
						// target contain itself, which no JSON can hold and
						// every value walker would follow forever.
						cycle, err := reaches(env.state, v, target)
						if err != nil {
							return nil, err
						}
						if cycle {
							return nil, posError("D1015", expr.update, nil)
						}
						target.Set(k, v)
					}
				}
			}
			if expr.del != nil {
				deletions, err := evaluate(expr.del, m, env)
				if err != nil {
					return nil, err
				}
				if deletions == nil {
					continue
				}
				val := deletions
				dl, ok := deletions.(*Array)
				if !ok {
					dl = &Array{Items: []any{deletions}}
				}
				strs, err := isArrayOfStrings(env.state, dl)
				if err != nil {
					return nil, err
				}
				if !strs {
					return nil, posError("T2012", expr.del, val)
				}
				if target, ok := m.(*Object); ok {
					for _, d := range dl.Items {
						// A delete searches and shifts the key order.
						err = env.state.work(1 + target.Len())
						if err != nil {
							return nil, err
						}
						if key, ok := d.(string); ok {
							target.Delete(key)
						}
					}
				}
			}
		}
		return result, nil
	}
	return &native{
		name: "transformer", arity: 1, params: []string{"obj"}, sig: transformerSig, fn: transformer,
		owner: env.state,
	}
}

var chainAST = mustParse("function($f, $g) { function($x){ $g($f($x)) } }")

func mustParse(src string) *node {
	n, err := parse(src)
	if err != nil {
		panic(err)
	}
	return n
}

func evaluateApplyExpression(expr *node, input any, env *frame) (any, error) {
	lhs, err := evaluate(expr.lhs, input, env)
	if err != nil {
		return nil, err
	}
	if expr.rhs.typ == "function" {
		return evaluateFunction(expr.rhs, input, env, lhs, true)
	}
	fn, err := evaluate(expr.rhs, input, env)
	if err != nil {
		return nil, err
	}
	if !isFunction(fn) {
		e := &Error{Code: "T2006", Value: fn}
		e.setPosition(expr.position)
		return nil, e
	}
	if isFunction(lhs) {
		chain, err := evaluate(chainAST, Null{}, env)
		if err != nil {
			return nil, err
		}
		return apply(chain, []any{lhs, fn}, nil, env)
	}
	return apply(fn, []any{lhs}, nil, env)
}

func functionArity(fn any) int {
	switch f := fn.(type) {
	case *lambda:
		return len(f.params)
	case *native:
		return f.arity
	case *goFunc:
		return f.arity
	}
	return 0
}

// procedureName is the name a call's errors report: the first step of a
// path, or the procedure's own value.
func procedureName(proc *node) any {
	if proc.typ == "path" {
		return proc.steps[0].value
	}
	return proc.value
}

func evaluateFunction(expr *node, input any, env *frame, context any, applyTo bool) (any, error) {
	proc, err := evaluate(expr.procedure, input, env)
	if err != nil {
		return nil, err
	}
	if proc == nil && expr.procedure.typ == "path" {
		if name, ok := expr.procedure.steps[0].value.(string); ok && jsTruthy(env.lookup(name)) {
			e := &Error{Code: "T1005", Token: name}
			e.setPosition(expr.position)
			return nil, e
		}
	}
	args := make([]any, 0, len(expr.arguments)+1)
	if applyTo {
		args = append(args, context)
	}
	for _, a := range expr.arguments {
		v, aerr := evaluate(a, input, env)
		if aerr != nil {
			return nil, aerr
		}
		if isFunction(v) {
			args = append(args, wrapFunction(v, env))
		} else {
			args = append(args, v)
		}
	}
	name := procedureName(expr.procedure)
	switch proc.(type) {
	case *lambda, *native:
		env.state.setSite(proc, name, true, expr.position, !expr.noPos)
	default:
	}
	result, err := apply(proc, args, input, env)
	if err != nil {
		e := asError(err)
		if e != nil {
			if !e.hasPosition || e.Position == 0 {
				if !expr.noPos {
					e.setPosition(expr.position)
				}
			}
			if !jsTruthy(e.Token) {
				e.Token = name
			}
		}
		return nil, err
	}
	return result, nil
}

// wrapFunction is the closure evaluateFunction passes in place of a
// function argument.
func wrapFunction(fn any, env *frame) *goFunc {
	return &goFunc{
		arity:  functionArity(fn),
		params: []string{"...params"},
		fn: func(params []any) (any, error) {
			return apply(fn, params, nil, env)
		},
		owner: env.state,
	}
}

func apply(proc any, args []any, input any, env *frame) (any, error) {
	result, err := applyInner(proc, args, input, env)
	if err != nil {
		return nil, err
	}
	for {
		l, ok := result.(*lambda)
		if !ok || !l.thunk {
			return result, nil
		}
		procNode := l.body.procedure
		next, err := evaluate(procNode, l.input, l.env)
		if err != nil {
			return nil, err
		}
		switch next.(type) {
		case *lambda, *native, *goFunc:
			var token any
			isVar := procNode.typ == tokVariable
			if isVar {
				token = procNode.value
			}
			env.state.setSite(next, token, isVar, procNode.position, !procNode.noPos)
		default:
			e := &Error{Code: "T1006"}
			if !procNode.noPos {
				e.setPosition(procNode.position)
			}
			return nil, e
		}
		evaluated := make([]any, 0, len(l.body.arguments))
		for _, a := range l.body.arguments {
			v, aerr := evaluate(a, l.input, l.env)
			if aerr != nil {
				return nil, aerr
			}
			evaluated = append(evaluated, v)
		}
		result, err = applyInner(next, evaluated, input, env)
		if err != nil {
			return nil, err
		}
	}
}

func applyInner(proc any, args []any, input any, env *frame) (any, error) {
	result, err := applyCall(proc, args, input, env)
	if err != nil && jsTruthy(proc) {
		e := asError(err)
		if e != nil {
			if site := env.state.site(proc); site != nil {
				if e.Token == nil && site.token != nil {
					e.Token = site.token
				}
				if site.hasPos && site.position != 0 {
					e.setPosition(site.position)
				}
			}
		}
	}
	return result, err
}

func applyCall(proc any, args []any, input any, env *frame) (any, error) {
	switch p := proc.(type) {
	case *lambda:
		validated := args
		if p.sig != nil {
			var err error
			validated, err = p.sig.validate(env.state, args, input)
			if err != nil {
				return nil, err
			}
		}
		return applyProcedure(p, validated)
	case *native:
		validated := args
		if p.sig != nil {
			var err error
			validated, err = p.sig.validate(env.state, args, input)
			if err != nil {
				return nil, err
			}
		}
		return callNative(p, &callCtx{env: env, input: input}, validated)
	case *goFunc:
		return p.fn(args)
	}
	return nil, &Error{Code: "T1006"}
}

// callNative runs a builtin or registered function and holds what it
// returns to MaxLength, so that repeating a builtin that grows its input
// ($append, $encodeUrl, a registered function) fails instead of doubling
// past memory.
func callNative(p *native, c *callCtx, args []any) (any, error) {
	result, err := p.fn(c, args)
	if err != nil {
		return nil, err
	}
	err = c.env.state.checkValue(result)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func applyProcedure(proc *lambda, args []any) (any, error) {
	env := newFrame(proc.env)
	for i, name := range proc.params {
		env.bind(name, argAt(args, i))
	}
	if proc.nativeBody != nil {
		return applyNativeFunction(proc.nativeBody, env)
	}
	return evaluate(proc.body, proc.input, env)
}

func nativeParams(fn any) []string {
	switch f := fn.(type) {
	case *native:
		return f.params
	case *goFunc:
		return f.params
	}
	return nil
}

func applyNativeFunction(fn any, env *frame) (any, error) {
	params := nativeParams(fn)
	args := make([]any, len(params))
	for i, p := range params {
		args[i] = env.lookup(strings.TrimSpace(p))
	}
	switch f := fn.(type) {
	case *native:
		return callNative(f, &callCtx{env: env}, args)
	case *goFunc:
		return f.fn(args)
	}
	return nil, &Error{Code: "T1006"}
}

func evaluateLambda(expr *node, input any, env *frame) any {
	params := make([]string, len(expr.arguments))
	for i, a := range expr.arguments {
		params[i], _ = a.value.(string)
	}
	return &lambda{input: input, env: env, params: params, sig: expr.sig, body: expr.body, thunk: expr.thunk}
}

func evaluatePartialApplication(expr *node, input any, env *frame) (any, error) {
	args := make([]any, 0, len(expr.arguments))
	for _, a := range expr.arguments {
		if a.typ == tokOperator && a.value == "?" {
			args = append(args, placeholder{})
			continue
		}
		v, err := evaluate(a, input, env)
		if err != nil {
			return nil, err
		}
		args = append(args, v)
	}
	proc, err := evaluate(expr.procedure, input, env)
	if err != nil {
		return nil, err
	}
	if proc == nil && expr.procedure.typ == "path" {
		if name, ok := expr.procedure.steps[0].value.(string); ok && jsTruthy(env.lookup(name)) {
			e := &Error{Code: "T1007", Token: name}
			e.setPosition(expr.position)
			return nil, e
		}
	}
	switch p := proc.(type) {
	case *lambda:
		return partialApplyProcedure(p, args, env), nil
	case *native, *goFunc:
		return partialApplyNativeFunction(p, args, env)
	}
	e := &Error{Code: "T1008", Token: procedureName(expr.procedure)}
	e.setPosition(expr.position)
	return nil, e
}

func partialApplyProcedure(proc *lambda, args []any, env *frame) *lambda {
	base := proc.env
	if base == nil {
		base = env
	}
	penv := newFrame(base)
	var unbound []string
	for i, name := range proc.params {
		arg := argAt(args, i)
		if _, ok := arg.(placeholder); ok {
			unbound = append(unbound, name)
		} else {
			penv.bind(name, arg)
		}
	}
	return &lambda{input: proc.input, env: penv, params: unbound, body: proc.body, nativeBody: proc.nativeBody}
}

func partialApplyNativeFunction(fn any, args []any, env *frame) (any, error) {
	params := nativeParams(fn)
	sigArgs := make([]string, len(params))
	for i, p := range params {
		sigArgs[i] = "$" + strings.TrimSpace(p)
	}
	bodyAST, err := parse("function(" + strings.Join(sigArgs, ", ") + "){ _ }")
	if err != nil {
		return nil, err
	}
	names := make([]string, len(bodyAST.arguments))
	for i, a := range bodyAST.arguments {
		names[i], _ = a.value.(string)
	}
	return partialApplyProcedure(&lambda{params: names, nativeBody: fn}, args, env), nil
}

// call invokes a function value from a builtin, as func.apply(this, args)
// does in functions.js.
func (c *callCtx) call(fn any, args ...any) (any, error) {
	if g, ok := fn.(*goFunc); ok {
		return g.fn(args)
	}
	return apply(fn, args, nil, c.env)
}
