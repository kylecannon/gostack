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

	f.raw = &rawField{goName: name}

	return nil
}

// rawFieldOf returns the raw member of an operation input, or nil.
func rawFieldOf(st *structType) *field {
	for _, f := range st.fields {
		if f.raw != nil {
			return f
		}
	}

	return nil
}
