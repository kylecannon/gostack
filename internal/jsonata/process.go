package jsonata

import "strconv"

// processAST is parser.js's processAST: it turns the parse tree into paths
// of steps, attaches predicates and stages, and resolves the parent
// operator's slots.
func (p *parser) processAST(expr *node) *node {
	p.st.mustTick()
	p.treeDepth++
	if p.treeDepth > maxTreeDepth {
		panic(syntaxError("D1011", expr.position, nil))
	}
	defer func() { p.treeDepth-- }()

	var result *node
	switch expr.typ {
	case "binary":
		result = p.processBinary(expr)
	case "unary":
		result = &node{typ: expr.typ, value: expr.value, position: expr.position}
		switch expr.value {
		case "[":
			result.expressions = make([]*node, 0, len(expr.expressions))
			for _, item := range expr.expressions {
				v := p.processAST(item)
				pushAncestry(result, v)
				result.expressions = append(result.expressions, v)
			}
		case "{":
			result.pairs = make([][2]*node, 0, len(expr.pairs))
			for _, pair := range expr.pairs {
				k := p.processAST(pair[0])
				pushAncestry(result, k)
				v := p.processAST(pair[1])
				pushAncestry(result, v)
				result.pairs = append(result.pairs, [2]*node{k, v})
			}
		default:
			result.expression = p.processAST(expr.expression)
			if expr.value == "-" && result.expression.typ == tokNumber {
				result = result.expression
				f, _ := result.value.(float64)
				result.value = -f
			} else {
				pushAncestry(result, result.expression)
			}
		}
	case "function", "partial":
		result = &node{typ: expr.typ, value: expr.value, position: expr.position, noPos: expr.noPos}
		result.arguments = make([]*node, 0, len(expr.arguments))
		for _, arg := range expr.arguments {
			a := p.processAST(arg)
			pushAncestry(result, a)
			result.arguments = append(result.arguments, a)
		}
		result.procedure = p.processAST(expr.procedure)
	case "lambda":
		result = &node{typ: expr.typ, arguments: expr.arguments, sig: expr.sig, position: expr.position}
		result.body = tailCallOptimize(p.processAST(expr.body))
	case "template":
		result = &node{typ: expr.typ, value: expr.value, position: expr.position}
		for _, part := range expr.parts {
			if part.expr == nil {
				result.parts = append(result.parts, part)
				continue
			}
			e := p.processAST(part.expr)
			pushAncestry(result, e)
			result.parts = append(result.parts, templatePart{expr: e, position: part.position})
		}
	case "condition":
		result = &node{typ: expr.typ, position: expr.position}
		result.condition = p.processAST(expr.condition)
		pushAncestry(result, result.condition)
		result.then = p.processAST(expr.then)
		pushAncestry(result, result.then)
		if expr.els != nil {
			result.els = p.processAST(expr.els)
			pushAncestry(result, result.els)
		}
	case "transform":
		result = &node{typ: expr.typ, position: expr.position}
		result.pattern = p.processAST(expr.pattern)
		result.update = p.processAST(expr.update)
		if expr.del != nil {
			result.del = p.processAST(expr.del)
		}
	case "block":
		result = &node{typ: expr.typ, position: expr.position}
		result.expressions = make([]*node, 0, len(expr.expressions))
		for _, item := range expr.expressions {
			part := p.processAST(item)
			pushAncestry(result, part)
			if part.consarray || (part.typ == "path" && part.steps[0].consarray) {
				result.consarray = true
			}
			result.expressions = append(result.expressions, part)
		}
	case tokName:
		result = &node{noPos: true, typ: "path", steps: []*node{expr}}
		if expr.keepArray {
			result.keepSingletonArray = true
		}
	case "parent":
		label := "!" + strconv.Itoa(p.ancestorLabel)
		result = &node{noPos: true, typ: "parent", slot: &slot{label: label, level: 1, index: p.ancestorIndex}}
		p.ancestorLabel++
		p.ancestorIndex++
		p.ancestry = append(p.ancestry, result)
	case tokString, tokNumber, tokValue, "wildcard", "descendant", tokVariable, tokRegex:
		result = expr
	case tokOperator:
		switch expr.value {
		case "and", "or", "in":
			expr.typ = tokName
			result = p.processAST(expr)
		case "?":
			result = expr
		default:
			panic(syntaxError("S0201", expr.position, expr.value))
		}
	default:
		code := "S0206"
		if expr.id == "(end)" {
			code = "S0207"
		}
		panic(syntaxError(code, expr.position, expr.value))
	}
	if expr.keepArray {
		result.keepArray = true
	}
	return result
}

func (p *parser) processBinary(expr *node) *node {
	var result *node
	switch expr.value {
	case ".":
		lstep := p.processAST(expr.lhs)
		switch {
		case lstep.typ == "path" && lstep.group != nil:
			block := &node{typ: "block", position: expr.lhs.position}
			pushAncestry(block, lstep)
			if lstep.consarray || lstep.steps[0].consarray {
				block.consarray = true
			}
			block.expressions = []*node{lstep}
			result = &node{noPos: true, typ: "path", steps: []*node{block}}
			pushAncestry(result, block)
		case lstep.typ == "path":
			result = lstep
		default:
			result = &node{noPos: true, typ: "path", steps: []*node{lstep}}
		}
		if lstep.typ == "parent" {
			result.seekingParent = &slotList{slots: []*slot{lstep.slot}}
		}
		rest := p.processAST(expr.rhs)
		if rest.typ == "path" {
			result.steps = append(result.steps, rest.steps...)
		} else {
			if rest.predicate != nil {
				rest.stages = rest.predicate
				rest.predicate = nil
			}
			result.steps = append(result.steps, rest)
		}
		for _, step := range result.steps {
			switch step.typ {
			case tokNumber, tokValue:
				e := syntaxError("S0213", step.position, nil)
				e.Value = step.value
				panic(e)
			case tokString:
				step.typ = tokName
			default:
			}
		}
		for _, step := range result.steps {
			if step.keepArray {
				result.keepSingletonArray = true
				break
			}
		}
		if first := result.steps[0]; first.typ == "unary" && first.value == "[" {
			first.consarray = true
		}
		if last := result.steps[len(result.steps)-1]; last.typ == "unary" && last.value == "[" {
			last.consarray = true
		}
		p.resolveAncestry(result)
	case "[":
		result = p.processAST(expr.lhs)
		step := result
		isPath := result.typ == "path"
		if isPath {
			step = result.steps[len(result.steps)-1]
		}
		if step.group != nil {
			panic(syntaxError("S0209", expr.position, nil))
		}
		predicate := p.processAST(expr.rhs)
		if predicate.seeking() {
			for _, s := range predicate.seekingParent.slots {
				if s.level == 1 {
					p.seekParent(step, s)
				} else {
					s.level--
				}
			}
			pushAncestry(step, predicate)
		}
		st := &stage{typ: "filter", expr: predicate, position: expr.position}
		if isPath {
			step.stages = append(step.stages, st)
		} else {
			step.predicate = append(step.predicate, st)
		}
	case "{":
		result = p.processAST(expr.lhs)
		if result.group != nil {
			panic(syntaxError("S0210", expr.position, nil))
		}
		g := &groupSpec{position: expr.position}
		for _, pair := range expr.pairs {
			g.pairs = append(g.pairs, [2]*node{p.processAST(pair[0]), p.processAST(pair[1])})
		}
		result.group = g
	case "^":
		result = p.processAST(expr.lhs)
		if result.typ != "path" {
			result = &node{noPos: true, typ: "path", steps: []*node{result}}
		}
		sortStep := &node{typ: "sort", position: expr.position}
		for _, term := range expr.terms {
			e := p.processAST(term.expression)
			pushAncestry(sortStep, e)
			sortStep.terms = append(sortStep.terms, sortTerm{descending: term.descending, expression: e})
		}
		result.steps = append(result.steps, sortStep)
		p.resolveAncestry(result)
	case ":=":
		result = &node{typ: "bind", value: expr.value, position: expr.position}
		result.lhs = p.processAST(expr.lhs)
		result.rhs = p.processAST(expr.rhs)
		pushAncestry(result, result.rhs)
	case "@":
		result = p.processAST(expr.lhs)
		step := result
		if result.typ == "path" {
			step = result.steps[len(result.steps)-1]
		}
		if step.stages != nil || step.predicate != nil {
			panic(syntaxError("S0215", expr.position, nil))
		}
		if step.typ == "sort" {
			panic(syntaxError("S0216", expr.position, nil))
		}
		if expr.keepArray {
			step.keepArray = true
		}
		step.focus, _ = expr.rhs.value.(string)
		step.hasFocus = true
		step.tuple = true
	case "#":
		result = p.processAST(expr.lhs)
		step := result
		if result.typ == "path" {
			step = result.steps[len(result.steps)-1]
		} else {
			result = &node{noPos: true, typ: "path", steps: []*node{result}}
			if step.predicate != nil {
				step.stages = step.predicate
				step.predicate = nil
			}
		}
		name, _ := expr.rhs.value.(string)
		if step.stages == nil {
			step.index = name
			step.hasIndex = true
		} else {
			step.stages = append(step.stages, &stage{typ: "index", value: name, position: expr.position})
		}
		step.tuple = true
	case "~>":
		result = &node{typ: "apply", value: expr.value, position: expr.position}
		result.lhs = p.processAST(expr.lhs)
		result.rhs = p.processAST(expr.rhs)
		result.keepArray = result.lhs.keepArray || result.rhs.keepArray
	default:
		result = &node{typ: expr.typ, value: expr.value, position: expr.position}
		result.lhs = p.processAST(expr.lhs)
		result.rhs = p.processAST(expr.rhs)
		pushAncestry(result, result.lhs)
		pushAncestry(result, result.rhs)
	}
	return result
}

// tailCallOptimize wraps a function call in tail position in a thunk, so
// that apply can run tail recursion as a loop.
func tailCallOptimize(expr *node) *node {
	switch {
	case expr.typ == "function" && expr.predicate == nil:
		return &node{typ: "lambda", thunk: true, arguments: []*node{}, position: expr.position, body: expr}
	case expr.typ == "condition":
		expr.then = tailCallOptimize(expr.then)
		if expr.els != nil {
			expr.els = tailCallOptimize(expr.els)
		}
	case expr.typ == "block":
		if n := len(expr.expressions); n > 0 {
			expr.expressions[n-1] = tailCallOptimize(expr.expressions[n-1])
		}
	default:
	}
	return expr
}

func (p *parser) seekParent(n *node, s *slot) *slot {
	switch n.typ {
	case tokName, "wildcard":
		s.level--
		if s.level == 0 {
			if n.ancestor == nil {
				n.ancestor = s
			} else {
				p.ancestry[s.index].slot.label = n.ancestor.label
				n.ancestor = s
			}
			n.tuple = true
		}
	case "parent":
		s.level++
	case "block":
		if len(n.expressions) > 0 {
			n.tuple = true
			s = p.seekParent(n.expressions[len(n.expressions)-1], s)
		}
	case "path":
		n.tuple = true
		index := len(n.steps) - 1
		s = p.seekParent(n.steps[index], s)
		index--
		for s.level > 0 && index >= 0 {
			s = p.seekParent(n.steps[index], s)
			index--
		}
	default:
		panic(syntaxError("S0217", n.position, n.typ))
	}
	return s
}

func pushAncestry(result, value *node) {
	if !value.seeking() && value.typ != "parent" {
		return
	}
	slots := value.seekingParent
	if slots == nil {
		slots = &slotList{}
	}
	if value.typ == "parent" {
		slots.slots = append(slots.slots, value.slot)
	}
	if result.seekingParent == nil {
		result.seekingParent = slots
	} else {
		result.seekingParent.slots = append(result.seekingParent.slots, slots.slots...)
	}
}

func (p *parser) resolveAncestry(path *node) {
	index := len(path.steps) - 1
	last := path.steps[index]
	slots := last.seekingParent
	if slots == nil {
		slots = &slotList{}
	}
	if last.typ == "parent" {
		slots.slots = append(slots.slots, last.slot)
	}
	for _, s := range slots.slots {
		index = len(path.steps) - 2
		for s.level > 0 {
			if index < 0 {
				if path.seekingParent == nil {
					path.seekingParent = &slotList{slots: []*slot{s}}
				} else {
					path.seekingParent.slots = append(path.seekingParent.slots, s)
				}
				break
			}
			step := path.steps[index]
			index--
			for index >= 0 && step.focus != "" && path.steps[index].focus != "" {
				step = path.steps[index]
				index--
			}
			s = p.seekParent(step, s)
		}
	}
}
