package lambda

import (
	"context"
	jsonv1 "encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/kylecannon/gostack/internal/eventpattern"
)

// invoked is what an invocation Lambda made itself ended in.
type invoked struct {
	payload         []byte
	failed          bool
	requestID       string
	executedVersion string
}

// invokeARN runs the function a qualified or unqualified ARN names with
// payload, as a RequestResponse invocation Lambda makes of itself: for an
// event source mapping's batch or an asynchronous invocation's attempt.
func (p *Provider) invokeARN(ctx context.Context, fnARN string, payload []byte, id string) (invoked, error) {
	loc := locate(fnARN)
	t := target{name: loc.name, qualifier: loc.qualifier, account: loc.account, region: loc.region}

	spec, invokedARN, err := p.specOf(t)
	if err != nil {
		return invoked{}, err
	}

	if spec.code == nil {
		return invoked{}, errors.New("container images are a Pro feature")
	}

	eng, h, err := p.engineAndHost(ctx)
	if err != nil {
		return invoked{}, fmt.Errorf("reach the container engine: %w", err)
	}

	r, err := p.run(ctx, &invocationRun{
		spec: spec, eng: eng, host: h, payload: payload, invokedARN: invokedARN, requestID: id,
	})
	if err != nil {
		return invoked{}, err
	}

	return invoked{payload: r.payload, failed: r.failed, requestID: id, executedVersion: spec.qualifier}, nil
}

// mappingTarget is the function an event source mapping hands its batches to.
type mappingTarget struct {
	p               *Provider
	account, region string
	functionARN     string
	// reportFailures is FunctionResponseTypes [ReportBatchItemFailures]: the
	// function may answer which records of a batch failed.
	reportFailures bool
}

// failure is what LocalStack's LambdaSender reports of a batch the function
// failed, which an on-failure destination's record carries.
type failure struct {
	requestID       string
	status          int
	functionError   string
	executedVersion string
}

// batchError is a batch the function failed whole: it raised an error.
type batchError struct {
	failure
}

func (e *batchError) Error() string {
	return "the function failed the batch: " + e.functionError
}

// partialError is a batch the function reported some records of failed. The
// failed ones are nil when the report was not valid, which fails them all.
type partialError struct {
	failure

	answer []byte
}

func (*partialError) Error() string {
	return "the function reported batch item failures"
}

// send runs the function with one batch, as LambdaSender.send_events does.
func (t *mappingTarget) send(ctx context.Context, payload []byte) error {
	r, err := t.p.invokeARN(ctx, t.functionARN, payload, randomUUID())
	if err != nil {
		return err
	}

	f := failure{requestID: r.requestID, status: http.StatusOK, executedVersion: r.executedVersion}

	if r.failed {
		f.functionError = "Unhandled"

		return &batchError{failure: f}
	}

	if t.reportFailures {
		if failed, ok := batchItemFailures(r.payload, nil); !ok || len(failed) > 0 {
			return &partialError{failure: f, answer: r.payload}
		}
	}

	return nil
}

// batchItemFailures reads the itemIdentifiers of a partial batch response,
// as LocalStack's parse_batch_item_failures does. ok is false when the
// answer is not a valid one, or names an item not in valid when valid is
// not nil, which fails the whole batch. An answer that is not JSON at all is
// no answer, as LambdaSender reads it.
func batchItemFailures(answer []byte, valid map[string]bool) ([]string, bool) {
	var decoded any

	if jsonv1.Unmarshal(answer, &decoded) != nil {
		return nil, true
	}

	if s, isString := decoded.(string); isString {
		if s == "" {
			return nil, true
		}

		if jsonv1.Unmarshal([]byte(s), &decoded) != nil {
			return nil, false
		}
	}

	if truthless(decoded) {
		return nil, true
	}

	obj, isObject := decoded.(map[string]any)
	if !isObject {
		return nil, false
	}

	items, _ := obj["batchItemFailures"].([]any)
	if truthless(obj["batchItemFailures"]) {
		return nil, true
	}

	failed := make([]string, 0, len(items))

	for _, item := range items {
		entry, isEntry := item.(map[string]any)
		if !isEntry {
			return nil, false
		}

		id, present := entry["itemIdentifier"]
		if !present || truthless(id) {
			return nil, false
		}

		s, isString := id.(string)
		if !isString || (valid != nil && !valid[s]) {
			return nil, false
		}

		failed = append(failed, s)
	}

	if items == nil {
		return nil, false
	}

	return failed, true
}

// truthless reports whether a decoded value is false to Python's bool.
func truthless(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

// compiledFilter is one of a mapping's filter patterns.
type compiledFilter = eventpattern.Pattern

// compileFilter compiles a pattern a mapping was created with, nil for one
// that is not valid, which checkMapping refuses before.
func compileFilter(src string) *compiledFilter {
	pat, err := eventpattern.Compile(src)
	if err != nil {
		return nil
	}

	return pat
}

// matchesAny reports whether a decoded record matches one of the filters, or
// there are none.
func matchesAny(filters []*compiledFilter, doc any) bool {
	if len(filters) == 0 {
		return true
	}

	for _, f := range filters {
		if f.Match(doc) {
			return true
		}
	}

	return false
}
