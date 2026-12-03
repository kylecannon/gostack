package main

import (
	"fmt"
	"slices"
	"strings"
)

// rawField is the sibling of a member that holds the member's json, as the
// request had it: a []byte that is a view of the request body.
type rawField struct {
	goName string
}

// rawSuffix ends the Go name of a raw member's sibling.
const rawSuffix = "JSON"

// markRaw gives a sibling to each member the service's RawMembers names, and
// fails on an entry that is not a map member of an operation input, on a name
// the sibling would take from another member.
func (g *generator) markRaw() error {
	if len(g.opts.RawMembers) == 0 {
		return nil
	}

	if !slices.Equal(g.protocols, []string{protoJSON}) {
		return fmt.Errorf("the RawMembers option needs json as the only protocol, not %v", g.protocols)
	}

	for _, entry := range g.opts.RawMembers {
		shape, member, ok := strings.Cut(entry, ".")
		if !ok {
			return fmt.Errorf("raw member %q is not Input.Member", entry)
		}

		err := g.markRawMember(entry, shape, member)
		if err != nil {
			return err
		}
	}

	return nil
}

func (g *generator) markRawMember(entry, shape, member string) error {
	var holder *structType

	for _, op := range g.ops {
		if op.input != nil && op.input.goName == g.goTypeName(shape) {
			holder = op.input
		}
	}

	if holder == nil {
		return fmt.Errorf("raw member %s: %s is no operation input", entry, shape)
	}

	var f *field

	for _, c := range holder.fields {
		if c.member == member {
			f = c
		}
	}

	if f == nil || !strings.HasPrefix(f.typ, "map[") {
		return fmt.Errorf("raw member %s: not a map member of %s", entry, shape)
	}

	name := f.goName + rawSuffix
	if slices.ContainsFunc(holder.fields, func(o *field) bool { return o.goName == name }) {
		return fmt.Errorf("raw member %s: %s is taken", entry, name)
	}

	if rawFieldOf(holder) != nil {
		return fmt.Errorf("raw member %s: %s has a raw member already", entry, shape)
	}

	// The reader embeds the input in a struct of its own, which json can do
	// only for a struct with no json methods (emitTimeMarshalers).
	if len(timeFields(holder)) > 0 {
		return fmt.Errorf("raw member %s: %s has json methods", entry, shape)
	}

	// The reader leaves the member undecoded, so a generated check of it, or
	// of a struct inside it, would never see it.
	if f.checks != 0 || slices.ContainsFunc(g.checkedStructs(f.pair.p), func(n string) bool {
		st := g.structs[g.goTypeName(n)]

		return st != nil && st.validates
	}) {
		return fmt.Errorf("raw member %s: a Validation check reaches it", entry)
	}

	f.raw = &rawField{goName: name}

	return nil
}

// rawFieldOf returns the raw member of an operation input, or nil. An input
// has one at most (markRawMember).
func rawFieldOf(st *structType) *field {
	for _, f := range st.fields {
		if f.raw != nil {
			return f
		}
	}

	return nil
}

// rawReadName is the Go name of the struct a raw member's input is read
// through: the input embedded, and the member as an awsjson.RawMember.
func rawReadName(st *structType) string {
	return lowerFirst(st.goName) + "Raw"
}

// emitRawReads writes, for each input with a raw member, the struct its reader
// decodes the body into. Its member field is nearer the top than the input's
// own, so the decoder fills it in place of the input's (awsjson.RawMember).
func (g *generator) emitRawReads(p *printer) {
	for _, name := range g.opNames {
		op := g.ops[name]
		if op.input == nil {
			continue
		}

		f := rawFieldOf(op.input)
		if f == nil {
			continue
		}

		p.f("// %s is %s as read%s decodes it: %s is left as json.",
			rawReadName(op.input), op.input.goName, op.name, f.goName)
		p.f("type %s struct {", rawReadName(op.input))
		p.f("\t%s", op.input.goName)
		p.blank()
		p.f("\t%s awsjson.RawMember `json:%q`", f.goName, f.jsonName)
		p.f("}")
		p.blank()
	}
}
