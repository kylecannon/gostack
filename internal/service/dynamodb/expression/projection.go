package expression

import (
	"slices"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

// projection is a parsed ProjectionExpression: its paths, and the same paths
// as a tree that Apply walks once per item.
type projection struct {
	paths []Path
	root  *projNode
}

// projNode is one step of the projected paths. A leaf takes the whole value
// under it; otherwise the value's map keys in names, or its list elements in
// indexes, are projected in turn.
type projNode struct {
	leaf    bool
	names   map[string]*projNode
	indexes map[int]*projNode
	order   []int // the keys of indexes, ascending
}

// ParseProjection parses a ProjectionExpression: document paths separated by
// commas, none of which may overlap another. It checks, in DynamoDB's order,
// size, syntax, reserved words, then each path's depth, indexes and names,
// then overlaps.
//
//nolint:ireturn // the parsed forms are the interfaces expression.go declares
func ParseProjection(src string, subs Substitutions, used map[string]struct{}) (Projection, error) {
	p, err := newParser(ProjectionExpression, src)
	if err != nil {
		return nil, err
	}

	return parseProjectionFrom(p, subs, used)
}

// ParseStatementProjection is ParseProjection for the paths of a PartiQL
// SELECT, which DynamoDB Local holds to no size of their own: a SELECT of 800
// paths whose text runs past a ProjectionExpression's 4,096 code units is
// checked for overlap as any other and read as any other, the statement's own
// 8,192 bytes bounding the text (SQ-395, SQ-412).
//
//nolint:ireturn // the parsed forms are the interfaces expression.go declares
func ParseStatementProjection(src string, subs Substitutions, used map[string]struct{}) (Projection, error) {
	return parseProjectionFrom(newUnboundedParser(ProjectionExpression, src), subs, used)
}

//nolint:ireturn // the parsed forms are the interfaces expression.go declares
func parseProjectionFrom(p *parser, subs Substitutions, used map[string]struct{}) (Projection, error) {
	ops, err := p.parsePathList()
	if err != nil {
		return nil, err
	}

	r := &resolver{p: p, subs: subs, used: used}

	for _, o := range ops {
		err = r.checkReserved(o)
		if err != nil {
			return nil, err
		}
	}

	pr := &projection{paths: make([]Path, 0, len(ops)), root: &projNode{}}

	// An undefined name in the first path is refused after DynamoDB Local
	// finds overlapping paths among those whose names are defined (SQ-248
	// parity-diff r12, projection seeds 1002, 1776, 6904 and 7672); one first
	// met in a later path is refused at once (r14, seeds 2415, 2879, 5537).
	var undefined error

	for i, o := range ops {
		if key := r.undefinedName(o); key != "" {
			if undefined == nil && i > 0 {
				return nil, r.fail(msgNoName + key)
			}

			if undefined == nil {
				undefined = r.fail(msgNoName + key)
			}

			continue
		}

		err = r.resolvePath(o)
		if err != nil && undefined != nil {
			return nil, undefined
		}

		if err != nil {
			return nil, err
		}

		pr.paths = append(pr.paths, o.path)
	}

	err = r.checkOverlap(pr.paths)
	if err == nil {
		err = undefined
	}

	if err != nil {
		return nil, err
	}

	for _, path := range pr.paths {
		pr.root.add(path)
	}

	return pr, nil
}

// ProjectAttributes is the projection of the legacy AttributesToGet: each
// name a whole top-level attribute, taken as written, so "a.b" is the
// attribute of that name. The names must be distinct and not empty.
//
//nolint:ireturn // the parsed forms are the interfaces expression.go declares
func ProjectAttributes(names []string) Projection {
	pr := &projection{paths: make([]Path, len(names)), root: &projNode{}}

	for i, name := range names {
		pr.paths[i] = Path{{Name: name}}
		pr.root.add(pr.paths[i])
	}

	return pr
}

func (p *parser) parsePathList() ([]*operand, error) {
	var ops []*operand

	for {
		if k := p.peek().kind; k != tokIdent && k != tokName {
			return nil, p.syntaxError()
		}

		o, err := p.parsePath()
		if err != nil {
			return nil, err
		}

		ops = append(ops, o)

		switch p.peek().kind {
		case tokComma:
			p.next()
		case tokEOF:
			return ops, nil
		default:
			return nil, p.syntaxError()
		}
	}
}

// checkOverlap refuses two paths of which one is the other or leads into it,
// and two that part where one names a map key and the other a list index, as
// DynamoDB does (SQ-280), naming the pair DynamoDB Local does (SQ-333).
func (r *resolver) checkOverlap(paths []Path) error {
	c := findPathClash(paths)
	if c == nil {
		return nil
	}

	kind := "overlap"
	if c.conflict {
		kind = "conflict"
	}

	return r.fail("Two document paths " + kind + " with each other; must remove or rewrite one of these paths; " +
		"path one: " + formatPath(c.one) + ", path two: " + formatPath(c.two))
}

func (n *projNode) add(path Path) {
	cur := n

	for _, e := range path {
		cur = cur.child(e)
	}

	cur.leaf = true
}

func (n *projNode) child(e PathElement) *projNode {
	if e.Name != "" {
		if n.names == nil {
			n.names = make(map[string]*projNode)
		}

		c, ok := n.names[e.Name]
		if !ok {
			c = &projNode{}
			n.names[e.Name] = c
		}

		return c
	}

	if n.indexes == nil {
		n.indexes = make(map[int]*projNode)
	}

	c, ok := n.indexes[e.Index]
	if !ok {
		c = &projNode{}
		n.indexes[e.Index] = c

		i, _ := slices.BinarySearch(n.order, e.Index)
		n.order = slices.Insert(n.order, i, e.Index)
	}

	return c
}

// Paths returns the paths in the order the expression lists them.
func (pr *projection) Paths() []Path { return pr.paths }

// Apply returns the projected parts of item. A path that is not there is left
// out, as is a map or list that would hold nothing; the projected elements of
// a list keep their order and close up. The result shares values with item,
// which it does not change.
func (pr *projection) Apply(item value.Item) value.Item {
	return pr.root.applyMap(item)
}

// applyMap walks whichever of the projected names and the map's own is the
// shorter, so a projection of a thousand names costs an item of ten attributes
// ten lookups and no more than its own size in memory (SQ-412).
func (n *projNode) applyMap(m map[string]api.AttributeValue) map[string]api.AttributeValue {
	out := make(map[string]api.AttributeValue, min(len(n.names), len(m)))

	if len(m) < len(n.names) {
		for name, v := range m {
			c, ok := n.names[name]
			if !ok {
				continue
			}

			if r, ok := c.apply(&v); ok {
				out[name] = r
			}
		}

		return out
	}

	for name, c := range n.names {
		v, ok := m[name]
		if !ok {
			continue
		}

		if r, ok := c.apply(&v); ok {
			out[name] = r
		}
	}

	return out
}

func (n *projNode) apply(v *api.AttributeValue) (api.AttributeValue, bool) {
	if n.leaf {
		return *v, true
	}

	if v.M != nil && n.names != nil {
		if m := n.applyMap(v.M); len(m) > 0 {
			return api.AttributeValue{M: m}, true
		}
	}

	if v.L != nil && n.indexes != nil {
		var l []api.AttributeValue

		for _, i := range n.order {
			if i >= len(v.L) {
				break
			}

			if r, ok := n.indexes[i].apply(&v.L[i]); ok {
				l = append(l, r)
			}
		}

		if len(l) > 0 {
			return api.AttributeValue{L: l}, true
		}
	}

	return api.AttributeValue{}, false
}
