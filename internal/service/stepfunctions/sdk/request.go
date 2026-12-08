package sdk

import (
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// Normalize is params as LocalStack's StateTaskService._to_boto_request
// leaves them for op: each key that names a member of the input, compared in
// snake case, renamed to the member and moved last; a string member that is
// not a string written as its JSON; a blob member that is not bytes written
// as its compact JSON. Structures are read inside structures and lists, never
// inside maps, and a list's strings stay as they are. params is not changed.
func (s *Service) Normalize(op *model.Operation, params any) any {
	out := asl.Copy(params)

	o, ok := out.(*asl.Object)
	if !ok || op.Input == nil {
		return out
	}

	s.toRequest(o, s.Shape(op.Input))

	return out
}

func (s *Service) toRequest(params *asl.Object, sh *model.Shape) {
	if sh == nil || sh.Type != model.TypeStructure {
		return
	}

	bind := make(map[string]*model.Ref, len(sh.Members))
	for i := range sh.Members {
		bind[asl.SnakeCase(sh.Members[i].Name)] = &sh.Members[i]
	}

	for _, k := range append([]string(nil), params.Keys()...) {
		m := bind[asl.SnakeCase(k)]
		if m == nil {
			continue
		}

		v, _ := params.Get(k)
		params.Delete(k)
		params.Set(m.Name, s.toRequestValue(v, s.Shape(m)))
	}
}

func (s *Service) toRequestValue(v any, sh *model.Shape) any {
	if sh == nil {
		return v
	}

	switch sh.Type {
	case model.TypeStructure:
		if o, ok := v.(*asl.Object); ok {
			s.toRequest(o, sh)
		}
	case model.TypeList:
		if l, ok := v.([]any); ok {
			for _, e := range l {
				// LocalStack drops what the call returns: only structures change.
				_ = s.toRequestValue(e, s.Shape(sh.Member))
			}
		}
	case model.TypeString:
		if _, ok := v.(string); !ok {
			return asl.Spaced(v)
		}
	case model.TypeBlob:
		if _, ok := v.([]byte); !ok {
			return []byte(asl.Compact(v))
		}
	default:
	}

	return v
}

// Request is the inproc call of op with params, normalised, in account and
// region.
func (s *Service) Request(op *model.Operation, params any, account, region string) (inproc.Call, error) {
	in, _ := params.(*asl.Object)

	return s.Service.Request(op, in, account, region) //nolint:wrapcheck // the error is the task's cause as it is.
}
