package lambda

import (
	"context"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// PublishVersion publishes $LATEST as the next version, Active at once, as
// LocalStack's synchronous publish leaves it. When $LATEST has not changed
// since the last version, it answers that one.
func (p *Provider) PublishVersion(
	ctx context.Context, in *lambdaapi.PublishVersionInput,
) (*lambdaapi.FunctionConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	err = checkPublishTo(in.PublishTo)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(qualifiedARN(t.name, latest, t.account, t.region))
	}

	l := fn.latest()

	if str(in.RevisionId) != "" && *in.RevisionId != l.RevisionID {
		return nil, preconditionFailed()
	}

	if sum := str(in.CodeSha256); sum != "" && sum != l.codeSha256() {
		return nil, invalidParameter("CodeSHA256 (" + sum + ") is different from current CodeSHA256 in $LATEST (" +
			l.codeSha256() + "). Please try again with the CodeSHA256 in $LATEST.")
	}

	v, created := p.newVersion(fn, in.Description)
	if created {
		v.Status.settle()
		v.RevisionID = newRevision()
		l.RevisionID = newRevision()
	}

	return v.out(t.name, t.account, t.region, outOptions{arn: arnQualified}), nil
}

// ListVersionsByFunction answers every version of a function, $LATEST first.
func (p *Provider) ListVersionsByFunction(
	ctx context.Context, in *lambdaapi.ListVersionsByFunctionInput,
) (*lambdaapi.ListVersionsByFunctionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkMaxItems(in.MaxItems)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)
	s.mu.RLock()

	fn := s.functions[t.name]
	if fn == nil {
		s.mu.RUnlock()

		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	items := []lambdaapi.FunctionConfiguration{}
	for _, v := range fn.orderedVersions() {
		items = append(items, *v.out(t.name, t.account, t.region, outOptions{arn: arnQualified, list: true}))
	}

	s.mu.RUnlock()

	shown, next := page(items, func(f lambdaapi.FunctionConfiguration) string { return *f.FunctionArn },
		in.Marker, atMost50(in.MaxItems))

	return &lambdaapi.ListVersionsByFunctionOutput{Versions: shown, NextMarker: next}, nil
}
