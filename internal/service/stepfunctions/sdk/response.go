package sdk

import (
	"bytes"
	"strconv"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// Response is the answer of a successful call of op as botocore parses it,
// with each value as LocalStack's to_json_str writes it: a timestamp as
// Python's isoformat, a blob as Python's repr of its bytes, and a streamed
// body as its text. Members keep botocore's names; Cased renames them.
func (s *Service) Response(op *model.Operation, resp inproc.Response) (any, error) {
	out, err := s.Service.Response(op, resp)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	return toJSONStr(out), nil
}

// toJSONStr is v with its timestamps and blobs written as LocalStack's
// to_json_str writes them.
func toJSONStr(v any) any {
	switch t := v.(type) {
	case time.Time:
		return isoformat(t)
	case []byte:
		return pyBytes(t)
	case []any:
		for i, e := range t {
			t[i] = toJSONStr(e)
		}
	case *asl.Object:
		for _, k := range t.Keys() {
			t.Set(k, toJSONStr(t.Value(k)))
		}
	default:
	}

	return v
}

// isoformat is Python's datetime.isoformat of t in UTC.
func isoformat(t time.Time) string {
	t = t.UTC().Round(time.Microsecond)
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05") + "+00:00"
	}

	return t.Format("2006-01-02T15:04:05.000000") + "+00:00"
}

// pyBytes is Python's repr of b.
func pyBytes(b []byte) string {
	quote := byte('\'')
	if bytes.IndexByte(b, '\'') >= 0 && bytes.IndexByte(b, '"') < 0 {
		quote = '"'
	}

	var sb strings.Builder

	sb.WriteByte('b')
	sb.WriteByte(quote)

	for _, c := range b {
		switch {
		case c == quote || c == '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
		case c == '\t':
			sb.WriteString(`\t`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c < ' ' || c >= 0x7f:
			sb.WriteString(`\x`)
			sb.WriteString(strconv.FormatInt(int64(c)>>4, 16))
			sb.WriteString(strconv.FormatInt(int64(c)&0xf, 16))
		default:
			sb.WriteByte(c)
		}
	}

	sb.WriteByte(quote)

	return sb.String()
}

// Cased is out with the members of op's output renamed as Step Functions
// cases them (LocalStack's _from_boto_response): inside structures and lists
// of structures, never inside maps. A renamed member moves after the others.
func (s *Service) Cased(op *model.Operation, out any) any {
	s.caseMembers(out, s.Shape(op.Output))

	return out
}

func (s *Service) caseMembers(v any, sh *model.Shape) {
	o, ok := v.(*asl.Object)
	if !ok || sh == nil || sh.Type != model.TypeStructure {
		return
	}

	for _, k := range append([]string(nil), o.Keys()...) {
		m := sh.Lookup(k)
		if m == nil {
			continue
		}

		x, _ := o.Get(k)
		o.Delete(k)

		msh := s.Shape(m)
		if msh != nil {
			switch msh.Type {
			case model.TypeStructure:
				s.caseMembers(x, msh)
			case model.TypeList:
				if l, ok := x.([]any); ok {
					for _, e := range l {
						s.caseMembers(e, s.Shape(msh.Member))
					}
				}
			default:
			}
		}

		o.Set(asl.SFNCased(k), x)
	}
}
