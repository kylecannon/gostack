package value

import "strings"

// packedSame is what comparing two packed items in place found.
type packedSame int

const (
	packedEqual packedSame = iota
	packedDiffer
	// packedUnsure is two items whose json differs where equal items can
	// differ too: members in another order, or a set's elements.
	packedUnsure
)

// SamePacked reports whether a and b hold equal items, as EqualItems compares
// them, reading both in place: known is false when it cannot tell without
// decoding one of them, and the caller compares them another way (EqualPacked
// of a and b unpacked). It walks the two in step and decodes nothing. A
// packed item writes each name, string, number and binary one way, so two
// such values are equal exactly when their json is; a set's elements and a
// map's members can come in another order, and their json then differs
// where the items do not.
func SamePacked(a, b Packed) (equal, known bool) {
	if a == b {
		return true, true
	}

	if a == "" || b == "" {
		return false, true
	}

	ha, hb := a.header(), b.header()
	if ha.attrs != hb.attrs {
		return false, true
	}

	ua := unpacker{s: string(a), i: ha.body}
	ub := unpacker{s: string(b), i: hb.body}

	r := sameObject(&ua, &ub)

	return r == packedEqual, r != packedUnsure
}

// sameObject compares the maps at a.i and b.i, member by member in the order
// each holds them, and leaves both past them when it finds them equal.
func sameObject(a, b *unpacker) packedSame {
	a.i++ // {
	b.i++

	if ea, eb := a.s[a.i] == '}', b.s[b.i] == '}'; ea || eb {
		a.i++
		b.i++

		if ea && eb {
			return packedEqual
		}

		return packedDiffer
	}

	for {
		na := a.i
		a.skipString()

		nb := b.i
		b.skipString()

		if a.s[na:a.i] != b.s[nb:b.i] {
			return packedUnsure
		}

		a.i++ // :
		b.i++

		r := sameValue(a, b)
		if r != packedEqual {
			return r
		}

		ca, cb := a.s[a.i], b.s[b.i]
		a.i++
		b.i++

		if ca != cb {
			// One map ends where the other goes on, after members that
			// matched: they hold different counts.
			return packedDiffer
		}

		if ca == '}' {
			return packedEqual
		}
	}
}

// sameList compares the lists at a.i and b.i, element by element, and leaves
// both past them when it finds them equal.
func sameList(a, b *unpacker) packedSame {
	a.i++ // [
	b.i++

	if ea, eb := a.s[a.i] == ']', b.s[b.i] == ']'; ea || eb {
		a.i++
		b.i++

		if ea && eb {
			return packedEqual
		}

		return packedDiffer
	}

	for {
		r := sameValue(a, b)
		if r != packedEqual {
			return r
		}

		ca, cb := a.s[a.i], b.s[b.i]
		a.i++
		b.i++

		if ca != cb {
			return packedDiffer
		}

		if ca == ']' {
			return packedEqual
		}
	}
}

// sameValue compares the attribute values at a.i and b.i, and leaves both
// past them when it finds them equal.
func sameValue(a, b *unpacker) packedSame {
	sa, sb := a.i, b.i

	a.i += len(`{"`)
	b.i += len(`{"`)

	ka := a.i + strings.IndexByte(a.s[a.i:], '"')
	kb := b.i + strings.IndexByte(b.s[b.i:], '"')

	kind := a.s[a.i:ka]
	if kind != b.s[b.i:kb] {
		return packedDiffer
	}

	a.i = ka + len(`":`)
	b.i = kb + len(`":`)

	var r packedSame

	switch kind {
	case TypeM:
		r = sameObject(a, b)
	case TypeL:
		r = sameList(a, b)
	default:
		a.i, b.i = sa, sb
		a.skip()
		b.skip()

		ja, jb := a.s[sa:a.i], b.s[sb:b.i]

		switch {
		case ja == jb:
			return packedEqual
		case kind == TypeSS || kind == TypeNS || kind == TypeBS:
			return packedUnsure
		case strings.IndexByte(ja, '\\') >= 0 || strings.IndexByte(jb, '\\') >= 0:
			// Every writer quotes a string one way, but an escape is where
			// two could differ: the decoded comparison settles it.
			return packedUnsure
		default:
			return packedDiffer
		}
	}

	if r != packedEqual {
		return r
	}

	a.i++ // }
	b.i++

	return packedEqual
}
