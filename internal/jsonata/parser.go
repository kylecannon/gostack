package jsonata

// The parser is a port of parser.js: a Pratt parser that builds the parse
// tree, followed by processAST, which turns it into the tree the evaluator
// walks (paths, steps, stages, tuple bindings and parent slots).

import "strings"

// maxNesting bounds the parser's recursion, so that a deeply nested
// expression fails cleanly instead of exhausting the goroutine stack.
const maxNesting = 1000

// maxTreeDepth bounds processAST's recursion. A left-deep chain such as
// 1+1+…+1 parses in a loop, so its tree can be far deeper than maxNesting;
// it gets the evaluator's default depth instead.
const maxTreeDepth = DefaultMaxDepth

// maxClonedNodes is how many parse tree nodes one parse may copy for ?: and
// ??, whose left side is copied once per operator.
const maxClonedNodes = 100000

// bindingPower is each symbol's left binding power, as symbol() and infix()
// leave it in parser.js's symbol table.
var bindingPower = map[string]int{
	".": 75, "+": 50, "-": 50, "*": 60, "/": 60, "%": 60, "=": 40, "<": 40,
	">": 40, "!=": 40, "<=": 40, ">=": 40, "&": 50, "and": 30, "or": 25,
	"in": 40, "~>": 40, "??": 40, "(": 80, "[": 80, "^": 40, "{": 70,
	":=": 10, "@": 80, "#": 80, "?": 20, "?:": 40,
	"(end)": 0, "(name)": 0, "(literal)": 0, "(regex)": 0, ":": 0, ";": 0,
	",": 0, ")": 0, "]": 0, "}": 0, "..": 0, "(template-text)": 0,
	"(template-end)": 0, "(template)": 0, "**": 0, "|": 0,
}

// node is one node of the parse tree and of the processed tree.
type node struct {
	typ      string
	id       string // parser symbol; empty once processed
	value    any
	position int
	lbp      int
	noPos    bool // jsonata-js gives this node no position

	lhs, rhs    *node
	expression  *node
	expressions []*node
	pairs       [][2]*node // object constructor or group: key and value expressions
	terms       []sortTerm // sort terms
	steps       []*node
	arguments   []*node
	procedure   *node
	body        *node
	sig         *signature
	thunk       bool
	condition   *node
	then        *node
	els         *node
	pattern     *node
	update      *node
	del         *node
	parts       []templatePart
	predicate   []*stage
	stages      []*stage
	group       *groupSpec

	keepArray          bool
	keepSingletonArray bool
	consarray          bool
	tuple              bool
	focus              string
	hasFocus           bool
	index              string
	hasIndex           bool
	ancestor           *slot
	slot               *slot
	seekingParent      *slotList
}

type sortTerm struct {
	descending bool
	expression *node
}

type templatePart struct {
	text     string
	expr     *node // nil for literal text
	position int
}

// stage is a filter (a predicate) or an index binding applied to a step.
type stage struct {
	typ      string // "filter" or "index"
	expr     *node
	value    string
	position int
}

type groupSpec struct {
	pairs    [][2]*node
	position int
}

// slot is where a parent operator finds its value: the label of the tuple
// binding, and how many steps up it still has to go.
type slot struct {
	label string
	level int
	index int
}

// slotList is shared between nodes, as the arrays in parser.js are.
type slotList struct{ slots []*slot }

func (n *node) seeking() bool { return n.seekingParent != nil }

// name is the text of a name or variable node.
func (n *node) name() string {
	s, _ := n.value.(string)
	return s
}

// clone copies a parse tree deeply, as JSON.parse(JSON.stringify(left)) does
// for the ?: and ?? operators. Each nested ?: doubles its left side, so
// clone spends from budget, the nodes one parse may still copy, and fails
// D1011 when it runs out.
func (n *node) clone(budget *int) *node {
	if n == nil {
		return nil
	}
	*budget--
	if *budget < 0 {
		panic(syntaxError("D1011", n.position, nil))
	}
	c := *n
	c.lhs = n.lhs.clone(budget)
	c.rhs = n.rhs.clone(budget)
	c.expression = n.expression.clone(budget)
	c.expressions = cloneNodes(n.expressions, budget)
	c.arguments = cloneNodes(n.arguments, budget)
	c.procedure = n.procedure.clone(budget)
	c.body = n.body.clone(budget)
	c.condition = n.condition.clone(budget)
	c.then = n.then.clone(budget)
	c.els = n.els.clone(budget)
	c.pattern = n.pattern.clone(budget)
	c.update = n.update.clone(budget)
	c.del = n.del.clone(budget)
	if n.pairs != nil {
		c.pairs = make([][2]*node, len(n.pairs))
		for i, p := range n.pairs {
			c.pairs[i] = [2]*node{p[0].clone(budget), p[1].clone(budget)}
		}
	}
	if n.terms != nil {
		c.terms = make([]sortTerm, len(n.terms))
		for i, t := range n.terms {
			c.terms[i] = sortTerm{descending: t.descending, expression: t.expression.clone(budget)}
		}
	}
	if n.parts != nil {
		c.parts = make([]templatePart, len(n.parts))
		for i, p := range n.parts {
			c.parts[i] = templatePart{text: p.text, expr: p.expr.clone(budget), position: p.position}
		}
	}
	c.id = ""
	return &c
}

func cloneNodes(ns []*node, budget *int) []*node {
	if ns == nil {
		return nil
	}
	out := make([]*node, len(ns))
	for i, n := range ns {
		out[i] = n.clone(budget)
	}
	return out
}

type parser struct {
	src     string
	length  int
	lex     *lexer
	node    *node
	nesting int
	// treeDepth is processAST's own recursion depth.
	treeDepth int
	// cloneBudget is how many more nodes ?: and ?? may copy.
	cloneBudget int

	ancestorLabel int
	ancestorIndex int
	ancestry      []*node

	// st, when set, is the evaluation a $eval parses in: each token and each
	// node processed ticks it, so a long expression stops on its timeout.
	st *evalState
}

// parse parses source into the processed tree.
func parse(source string) (*node, error) {
	return parseIn(nil, source)
}

// parseIn is parse in an evaluation, for $eval: it ticks st for each token
// it reads and each node it processes, and a timeout aborts the evaluation
// as any other loop of its does.
func parseIn(st *evalState, source string) (ast *node, err error) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(*Error)
			if !ok {
				panic(r)
			}
			e.populate()
			ast, err = nil, e
		}
	}()
	p := &parser{src: source, lex: newLexer(source), cloneBudget: maxClonedNodes, st: st}
	p.length = len(p.lex.src)
	p.advance("", false)
	expr := p.expression(0)
	if p.node.id != "(end)" {
		panic(syntaxError("S0201", p.node.position, p.node.value))
	}
	expr = p.processAST(expr)
	if expr.typ == "parent" || expr.seeking() {
		e := &Error{Code: "S0217", Token: expr.typ}
		if expr.typ != "parent" {
			e.setPosition(expr.position)
		}
		panic(e)
	}
	return expr, nil
}

func (p *parser) advance(id string, infix bool) *node {
	if id != "" && p.node.id != id {
		code := "S0202"
		if p.node.id == "(end)" {
			code = "S0203"
		}
		e := syntaxError(code, p.node.position, p.node.value)
		e.Value = id
		panic(e)
	}
	p.st.mustTick()
	tok := p.lex.next(infix)
	if tok == nil {
		p.node = &node{id: "(end)", value: "(end)", position: p.length}
		return p.node
	}
	var id2 string
	switch tok.typ {
	case tokName, tokVariable:
		id2 = "(name)"
	case tokOperator:
		id2, _ = tok.value.(string)
		if _, ok := bindingPower[id2]; !ok {
			panic(syntaxError("S0204", tok.position, tok.value))
		}
	case tokString, tokNumber, tokValue:
		id2 = "(literal)"
	case tokRegex:
		id2 = "(regex)"
	default:
		id2 = "(" + tok.typ + ")"
	}
	p.node = &node{id: id2, typ: tok.typ, value: tok.value, position: tok.position, lbp: bindingPower[id2]}
	return p.node
}

func startsOperand(t *node) bool {
	if t.typ != tokOperator {
		return false
	}
	switch t.value {
	case "-", "(", "[", "{", "|":
		return true
	}
	return false
}

func (p *parser) expression(rbp int) *node {
	p.nesting++
	if p.nesting > maxNesting {
		panic(syntaxError("D1011", p.node.position, p.node.value))
	}
	defer func() { p.nesting-- }()
	t := p.node
	p.advance("", !startsOperand(t))
	left := p.nud(t)
	for rbp < p.node.lbp {
		t = p.node
		p.advance("", false)
		left = p.led(t, left)
	}
	return left
}

func (p *parser) nud(t *node) *node {
	switch t.id {
	case "(end)", "(name)", "(literal)", "(regex)", "and", "or", "in":
		return t
	case "-":
		t.expression = p.expression(70)
		t.typ = "unary"
		return t
	case "*":
		t.typ = "wildcard"
		return t
	case "**":
		t.typ = "descendant"
		return t
	case "%":
		t.typ = "parent"
		return t
	case "(template)":
		return p.template(t)
	case "(":
		var exprs []*node
		for p.node.id != ")" {
			exprs = append(exprs, p.expression(0))
			if p.node.id != ";" {
				break
			}
			p.advance(";", false)
		}
		p.advance(")", true)
		t.typ = "block"
		t.expressions = exprs
		return t
	case "[":
		var items []*node
		if p.node.id != "]" {
			for {
				item := p.expression(0)
				if p.node.id == ".." {
					rng := &node{typ: "binary", value: "..", position: p.node.position, lhs: item}
					p.advance("..", false)
					rng.rhs = p.expression(0)
					item = rng
				}
				items = append(items, item)
				if p.node.id != "," {
					break
				}
				p.advance(",", false)
			}
		}
		p.advance("]", true)
		t.expressions = items
		t.typ = "unary"
		return t
	case "{":
		return p.object(t, nil)
	case "|":
		t.typ = "transform"
		t.pattern = p.expression(0)
		p.advance("|", false)
		t.update = p.expression(0)
		if p.node.id == "," {
			p.advance(",", false)
			t.del = p.expression(0)
		}
		p.advance("|", false)
		return t
	}
	panic(syntaxError("S0211", t.position, t.value))
}

func (p *parser) template(t *node) *node {
	t.typ = "template"
	for {
		switch p.node.id {
		case "(template-text)":
			s, _ := p.node.value.(string)
			t.parts = append(t.parts, templatePart{text: s})
			p.advance("", false)
		case "{":
			pos := p.node.position
			p.advance("", false)
			if p.node.id != "}" {
				t.parts = append(t.parts, templatePart{expr: p.expression(0), position: pos})
			}
			p.advance("}", false)
		case "(template-end)":
			p.advance("", true)
			return t
		case "(end)":
			closer := "»"
			if t.value == "<<" {
				closer = ">>"
			}
			e := syntaxError("S0107", p.node.position, nil)
			e.Value = closer
			panic(e)
		default:
			return t
		}
	}
}

func (p *parser) object(t, left *node) *node {
	var pairs [][2]*node
	if p.node.id != "}" {
		for {
			n := p.expression(0)
			p.advance(":", false)
			v := p.expression(0)
			pairs = append(pairs, [2]*node{n, v})
			if p.node.id != "," {
				break
			}
			p.advance(",", false)
		}
	}
	p.advance("}", true)
	t.pairs = pairs
	if left == nil {
		t.typ = "unary"
	} else {
		t.lhs = left
		t.typ = "binary"
	}
	return t
}

func (p *parser) led(t, left *node) *node {
	switch t.id {
	case "(":
		return p.call(t, left)
	case "[":
		if p.node.id == "]" {
			step := left
			for step != nil && step.typ == "binary" && step.value == "[" {
				step = step.lhs
			}
			step.keepArray = true
			p.advance("]", false)
			return left
		}
		t.lhs = left
		t.rhs = p.expression(0)
		t.typ = "binary"
		p.advance("]", true)
		return t
	case "^":
		p.advance("(", false)
		var terms []sortTerm
		for {
			term := sortTerm{}
			switch p.node.id {
			case "<":
				p.advance("<", false)
			case ">":
				term.descending = true
				p.advance(">", false)
			default:
			}
			term.expression = p.expression(0)
			terms = append(terms, term)
			if p.node.id != "," {
				break
			}
			p.advance(",", false)
		}
		p.advance(")", false)
		t.lhs = left
		t.terms = terms
		t.typ = "binary"
		return t
	case "{":
		return p.object(t, left)
	case ":=":
		if left.typ != tokVariable {
			panic(syntaxError("S0212", left.position, left.value))
		}
		t.lhs = left
		t.rhs = p.expression(bindingPower[":="] - 1)
		t.typ = "binary"
		return t
	case "@", "#":
		t.lhs = left
		t.rhs = p.expression(bindingPower[t.id])
		if t.rhs.typ != tokVariable {
			panic(syntaxError("S0214", t.rhs.position, t.id))
		}
		t.typ = "binary"
		return t
	case "?":
		t.typ = "condition"
		t.condition = left
		t.then = p.expression(0)
		if p.node.id == ":" {
			p.advance(":", false)
			t.els = p.expression(0)
		}
		return t
	case "?:":
		t.typ = "condition"
		t.condition = left.clone(&p.cloneBudget)
		t.then = left
		t.els = p.expression(0)
		return t
	case "??":
		t.typ = "condition"
		t.condition = &node{
			noPos:     true,
			typ:       "function",
			value:     "(",
			procedure: &node{noPos: true, typ: tokVariable, value: "exists"},
			arguments: []*node{left.clone(&p.cloneBudget)},
		}
		t.then = left
		t.els = p.expression(0)
		return t
	}
	t.lhs = left
	t.rhs = p.expression(t.lbp)
	t.typ = "binary"
	return t
}

func (p *parser) call(t, left *node) *node {
	t.procedure = left
	t.typ = "function"
	t.arguments = []*node{}
	if p.node.id != ")" {
		for {
			if p.node.typ == tokOperator && p.node.id == "?" {
				t.typ = "partial"
				t.arguments = append(t.arguments, p.node)
				p.advance("?", false)
			} else {
				t.arguments = append(t.arguments, p.expression(0))
			}
			if p.node.id != "," {
				break
			}
			p.advance(",", false)
		}
	}
	p.advance(")", true)
	if left.typ == tokName && (left.value == "function" || left.value == "λ") {
		for i, arg := range t.arguments {
			if arg.typ != tokVariable {
				e := syntaxError("S0208", arg.position, arg.value)
				e.Value = float64(i + 1)
				panic(e)
			}
		}
		t.typ = "lambda"
		if p.node.id == "<" {
			sigPos := p.node.position
			depth := 1
			var sig strings.Builder
			sig.WriteString("<")
			for depth > 0 && p.node.id != "{" && p.node.id != "(end)" {
				tok := p.advance("", false)
				switch tok.id {
				case ">":
					depth--
				case "<":
					depth++
				default:
				}
				sig.WriteString(rawString(tok.value))
			}
			p.advance(">", false)
			s, err := parseSignature(sig.String())
			if err != nil {
				err.setPosition(sigPos + err.Position)
				panic(err)
			}
			t.sig = s
		}
		p.advance("{", false)
		t.body = p.expression(0)
		p.advance("}", false)
	}
	return t
}
