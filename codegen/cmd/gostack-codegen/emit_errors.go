package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/kylecannon/gostack/codegen/spec"
)

// buildExceptions reads the error shapes of the primary model. For a service
// that is awsQueryCompatible, the Code is the shape name and the QueryCode is
// the code the query model gives the same shape, which is what the json
// protocol reports in x-amzn-query-error and the query protocol in <Code>.
func (g *generator) buildExceptions() error {
	compatible := g.p.Metadata.IsQueryCompatible()

	for _, name := range sortedKeys(g.p.Shapes) {
		shape := g.p.Shapes[name]
		if !shape.Exception {
			continue
		}

		ex := exception{shape: name, code: name, status: http.StatusBadRequest}

		if trait := shape.Error; trait != nil {
			if trait.Code != "" && !compatible {
				ex.code = trait.Code
			}

			if trait.HTTPStatusCode != 0 {
				ex.status = trait.HTTPStatusCode
			}

			ex.sender = trait.SenderFault
		}

		if compatible && g.q != nil {
			ex.queryCode = name

			if qs := g.q.Shapes[name]; qs != nil && qs.Error != nil {
				if qs.Error.Code != "" {
					ex.queryCode = qs.Error.Code
				}

				ex.sender = ex.sender || qs.Error.SenderFault
			}
		}

		var err error

		ex.members, err = g.exceptionMembers(name, shape)
		if err != nil {
			return fmt.Errorf("error %s: %w", name, err)
		}

		g.exceptions = append(g.exceptions, ex)
	}

	return nil
}

// exceptionMembers builds the struct of the members an error carries beside
// its message, which travels as the error's Message: in the headers and body
// of a rest error, beside __type in a json one, and after RequestId in a query
// ErrorResponse. It is nil for an error with no other member.
func (g *generator) exceptionMembers(name string, shape *spec.Shape) (*structType, error) {
	// An error that carries nothing beside its message has no struct, so it
	// may share its name with a shape the model also uses as a member: Logs'
	// InternalStreamingException is a member of an event stream as well.
	if !slices.ContainsFunc(shape.Members, func(m spec.Member) bool { return !strings.EqualFold(m.Name, "message") }) {
		return nil, nil //nolint:nilnil // an error with no members has no struct, and that is not a failure
	}

	goName := shapeName(name)
	if _, taken := g.structs[goName]; taken {
		return nil, fmt.Errorf("the Go type %s of its members is another shape's as well", goName)
	}

	st := &structType{goName: goName, shape: shape}

	for _, m := range shape.Members {
		if strings.EqualFold(m.Name, "message") {
			continue
		}

		f, err := g.newField(shape, m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Name, err)
		}

		st.fields = append(st.fields, f)

		err = g.buildNested(f.pair.p)
		if err != nil {
			return nil, err
		}
	}

	if len(st.fields) == 0 {
		return nil, nil //nolint:nilnil // an error with no members has no struct, and that is not a failure
	}

	g.structs[goName] = st

	if g.hasProtocol(protoQuery) && g.q.Shapes[name] != nil {
		err := g.attachQuery(st, name)
		if err != nil {
			return nil, err
		}
	}

	return st, nil
}

// errorsFile writes one constructor for each error shape.
func (g *generator) errorsFile() (string, error) {
	p := &printer{}

	for _, ex := range g.exceptions {
		fault := "awserr.FaultReceiver"
		if ex.sender {
			fault = "awserr.FaultSender"
		}

		p.f("// %s returns the %s error with the given message.", constructorName(ex.shape), ex.shape)
		p.f("func %s(msg string) *awserr.Error {", constructorName(ex.shape))
		p.f("\treturn &awserr.Error{")
		p.f("\t\tCode: %q,", ex.code)
		p.f("\t\tMessage: msg,")
		p.f("\t\tStatusCode: %d,", ex.status)
		p.f("\t\tFault: %s,", fault)

		if ex.queryCode != "" {
			p.f("\t\tQueryCode: %q,", ex.queryCode)
		}

		p.f("\t}")
		p.f("}")
		p.blank()

		if ex.members != nil {
			p.f("// Err returns the %s error with the given message, carrying the members in v.", ex.shape)
			p.f("func (v *%s) Err(msg string) error {", ex.members.goName)
			p.f("\treturn &modeledError{err: %s(msg), members: v}", constructorName(ex.shape))
			p.f("}")
			p.blank()
		}
	}

	if g.opts.Validation != nil {
		g.validationErrorFunc(p)
	} else {
		g.missingRequiredFunc(p)
	}

	return p.buf.String(), nil
}

// missingRequiredFunc writes the error for a required member the request
// lacks, in LocalStack's message.
func (g *generator) missingRequiredFunc(p *printer) {
	code, queryCode := "ValidationError", ""

	if mp := g.opts.MissingParam; mp != nil {
		code, queryCode = mp.Code, mp.QueryCode
	}

	p.f("// newMissingRequired returns the error for a request that lacks a required member.")
	p.f("func newMissingRequired(member string) *awserr.Error {")
	p.f("\treturn &awserr.Error{")
	p.f("\t\tCode: %q,", code)
	p.f("\t\tMessage: \"The request must contain the parameter \" + member + \".\",")
	p.f("\t\tStatusCode: 400,")
	p.f("\t\tFault: awserr.FaultSender,")

	if queryCode != "" {
		p.f("\t\tQueryCode: %q,", queryCode)
	}

	p.f("\t}")
	p.f("}")
}
