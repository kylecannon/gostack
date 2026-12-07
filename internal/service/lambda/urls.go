package lambda

import (
	"cmp"
	"context"
	"crypto/rand"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// customURLTag is LocalStack's TAG_KEY_CUSTOM_URL: a function tagged with it
// gets its value as the id of its URL in place of a random one.
const customURLTag = "_custom_id_"

// customURLCheck is TAG_KEY_CUSTOM_URL_VALIDATOR: a DNS label.
var customURLCheck = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// urlIDChars are the characters of a random URL id.
const urlIDChars = "0123456789abcdefghijklmnopqrstuvwxyz"

// urlIDLength is the length of a random URL id.
const urlIDLength = 32

// The messages of the function URL operations, as LocalStack words them.
const (
	urlNoFunction = "Function does not exist"
	urlNoResource = "The resource you requested does not exist."
)

// The InvokeMode values.
const (
	invokeBuffered = "BUFFERED"
	invokeStream   = "RESPONSE_STREAM"
)

// urlConfig is a function URL: its id, the host's first label, and its
// configuration as LocalStack's FunctionUrlConfig holds it. Cors is kept and
// answered, as LocalStack keeps it. The URL itself is not kept: each answer
// builds it from the id and the host the settings name then (functionURL),
// so a restart under another LOCALSTACK_HOST answers the new host.
type urlConfig struct {
	// Qualifier is $LATEST or an alias.
	Qualifier   string          `json:"qualifier"`
	ID          string          `json:"id"`
	FunctionARN string          `json:"functionArn"`
	AuthType    string          `json:"authType,omitzero"`
	Cors        *lambdaapi.Cors `json:"cors,omitzero"`
	InvokeMode  string          `json:"invokeMode,omitzero"`
	Created     string          `json:"created"`
	Modified    string          `json:"modified"`
	// Seq orders a function's URLs as they were created.
	Seq uint64 `json:"seq"`
}

// out is the FunctionUrlConfig of u, whose URL is fnURL.
func (u *urlConfig) out(fnURL string) lambdaapi.FunctionUrlConfig {
	return lambdaapi.FunctionUrlConfig{
		FunctionUrl: new(fnURL), FunctionArn: new(u.FunctionARN), CreationTime: new(u.Created),
		LastModifiedTime: new(u.Modified), Cors: u.Cors, AuthType: opt(u.AuthType), InvokeMode: opt(u.InvokeMode),
	}
}

// orderedURLs is the function's URLs in the order they were created.
func (f *function) orderedURLs() []*urlConfig {
	out := slices.Collect(maps.Values(f.URLs))
	slices.SortFunc(out, func(a, b *urlConfig) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}

// checkURLQualifier refuses a qualifier a function URL cannot have: $LATEST
// written out, $LATEST.PUBLISHED and a version.
func checkURLQualifier(qualifier string) error {
	if qualifier == latest || qualifier == latest+".PUBLISHED" || isVersion(qualifier) {
		return validation("1 validation error detected: Value '" + qualifier + "' at 'qualifier' failed to " +
			`satisfy constraint: Member must satisfy regular expression pattern: ((?!^\d+$)^[0-9a-zA-Z-_]+$)`)
	}

	return nil
}

// checkInvokeMode refuses an InvokeMode that is neither BUFFERED nor
// RESPONSE_STREAM.
func checkInvokeMode(mode string) error {
	if mode != "" && mode != invokeBuffered && mode != invokeStream {
		return validation("1 validation error detected: Value '" + mode + "' at 'invokeMode' failed to satisfy " +
			"constraint: Member must satisfy enum value set: [RESPONSE_STREAM, BUFFERED]")
	}

	return nil
}

// urlTarget resolves the function a URL operation names and checks its
// qualifier and InvokeMode.
func urlTarget(ctx context.Context, name string, qualifier *string, mode string) (target, error) {
	c, err := callOf(ctx)
	if err != nil {
		return target{}, err
	}

	t, err := c.resolve(name, qualifier)
	if err != nil {
		return target{}, err
	}

	err = checkURLQualifier(t.qualifier)
	if err != nil {
		return target{}, err
	}

	return t, checkInvokeMode(mode)
}

// newURLID is the id of a new URL: the function's custom id tag, with the
// alias, when it makes a DNS label, a random one otherwise.
func newURLID(fn *function, qualifier string) string {
	if custom, ok := fn.Tags[customURLTag]; ok {
		if qualifier != "" {
			custom += "-" + qualifier
		}

		if customURLCheck.MatchString(custom) {
			return custom
		}
	}

	id := make([]byte, urlIDLength)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(id)

	for i, b := range id {
		id[i] = urlIDChars[int(b)%len(urlIDChars)]
	}

	return string(id)
}

// urlHost is LOCALSTACK_HOST's host with the gateway's port, as
// localstack_host(custom_port=GATEWAY_LISTEN[0].port) makes it.
func (s Settings) urlHost() string {
	host, _, err := net.SplitHostPort(s.Host)
	if err != nil || s.GatewayPort == 0 {
		return s.Host
	}

	return net.JoinHostPort(host, strconv.Itoa(s.GatewayPort))
}

// functionURL is the URL of u, a URL of a function in region, under the host
// the settings name now, as Code.Location is built per answer (location).
func (p *Provider) functionURL(region string, u *urlConfig) string {
	return "http://" + u.ID + urlHostMarker + region + "." + p.settings().urlHost() + "/"
}

// CreateFunctionUrlConfig gives a function or an alias a URL.
//
//nolint:revive // var-naming: the generated Handler names the operation CreateFunctionUrlConfig.
func (p *Provider) CreateFunctionUrlConfig(
	ctx context.Context, in *lambdaapi.CreateFunctionUrlConfigInput,
) (*lambdaapi.CreateFunctionUrlConfigOutput, error) {
	t, err := urlTarget(ctx, str(in.FunctionName), in.Qualifier, str(in.InvokeMode))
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
		return nil, notFound(urlNoFunction)
	}

	if u := fn.URLs[orLatest(t.qualifier)]; u != nil {
		return nil, conflict("Failed to create function url config for [functionArn = " + u.FunctionARN +
			"]. Error message:  FunctionUrlConfig exists for this Lambda function")
	}

	if t.qualifier != "" && fn.Aliases[t.qualifier] == nil {
		return nil, notFound(urlNoFunction)
	}

	id := newURLID(fn, t.qualifier)
	now := p.date()
	u := &urlConfig{
		Qualifier: orLatest(t.qualifier), ID: id,
		FunctionARN: arnOf(t.name, t.qualifier, t.account, t.region), AuthType: str(in.AuthType),
		Cors: in.Cors, InvokeMode: str(in.InvokeMode), Created: now, Modified: now, Seq: s.next(),
	}

	if fn.URLs == nil {
		fn.URLs = map[string]*urlConfig{}
	}

	fn.URLs[u.Qualifier] = u
	p.urls.add(t.account, t.region, fn, u)

	return &lambdaapi.CreateFunctionUrlConfigOutput{
		FunctionUrl: new(p.functionURL(t.region, u)), FunctionArn: new(u.FunctionARN), AuthType: opt(u.AuthType),
		Cors: u.Cors, CreationTime: new(u.Created), InvokeMode: opt(u.InvokeMode),
	}, nil
}

// GetFunctionUrlConfig answers the URL of a function or an alias.
//
//nolint:revive // var-naming: the generated Handler names the operation GetFunctionUrlConfig.
func (p *Provider) GetFunctionUrlConfig(
	ctx context.Context, in *lambdaapi.GetFunctionUrlConfigInput,
) (*lambdaapi.GetFunctionUrlConfigOutput, error) {
	t, err := urlTarget(ctx, str(in.FunctionName), in.Qualifier, "")
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil || fn.URLs[orLatest(t.qualifier)] == nil {
		return nil, notFound(urlNoResource)
	}

	u := fn.URLs[orLatest(t.qualifier)]
	out := u.out(p.functionURL(t.region, u))

	return &lambdaapi.GetFunctionUrlConfigOutput{
		FunctionUrl: out.FunctionUrl, FunctionArn: out.FunctionArn, AuthType: out.AuthType, Cors: out.Cors,
		CreationTime: out.CreationTime, LastModifiedTime: out.LastModifiedTime, InvokeMode: out.InvokeMode,
	}, nil
}

// UpdateFunctionUrlConfig changes what a URL's call gives of AuthType, Cors
// and InvokeMode.
//
//nolint:revive // var-naming: the generated Handler names the operation UpdateFunctionUrlConfig.
func (p *Provider) UpdateFunctionUrlConfig(
	ctx context.Context, in *lambdaapi.UpdateFunctionUrlConfigInput,
) (*lambdaapi.UpdateFunctionUrlConfigOutput, error) {
	t, err := urlTarget(ctx, str(in.FunctionName), in.Qualifier, str(in.InvokeMode))
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil || (t.qualifier != "" && fn.Aliases[t.qualifier] == nil) {
		return nil, notFound(urlNoFunction)
	}

	old := fn.URLs[orLatest(t.qualifier)]
	if old == nil {
		return nil, notFound(urlNoResource)
	}

	u := *old
	u.Modified = p.date()

	if in.Cors != nil {
		u.Cors = in.Cors
	}

	if in.AuthType != nil {
		u.AuthType = *in.AuthType
	}

	if in.InvokeMode != nil && *in.InvokeMode != "" {
		u.InvokeMode = *in.InvokeMode
	}

	fn.URLs[u.Qualifier] = &u

	return &lambdaapi.UpdateFunctionUrlConfigOutput{
		FunctionUrl: new(p.functionURL(t.region, &u)), FunctionArn: new(u.FunctionARN), AuthType: opt(u.AuthType),
		Cors: u.Cors, CreationTime: new(u.Created), LastModifiedTime: new(u.Modified), InvokeMode: opt(u.InvokeMode),
	}, nil
}

// DeleteFunctionUrlConfig removes the URL of a function or an alias.
//
//nolint:revive // var-naming: the generated Handler names the operation DeleteFunctionUrlConfig.
func (p *Provider) DeleteFunctionUrlConfig(
	ctx context.Context, in *lambdaapi.DeleteFunctionUrlConfigInput,
) (*lambdaapi.DeleteFunctionUrlConfigOutput, error) {
	t, err := urlTarget(ctx, str(in.FunctionName), in.Qualifier, "")
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil || fn.URLs[orLatest(t.qualifier)] == nil {
		return nil, notFound(urlNoResource)
	}

	p.urls.remove(t.account, t.region, fn.URLs[orLatest(t.qualifier)])
	delete(fn.URLs, orLatest(t.qualifier))

	return &lambdaapi.DeleteFunctionUrlConfigOutput{}, nil
}

// ListFunctionUrlConfigs answers a function's URLs, in the order they were
// created.
//
//nolint:revive // var-naming: the generated Handler names the operation ListFunctionUrlConfigs.
func (p *Provider) ListFunctionUrlConfigs(
	ctx context.Context, in *lambdaapi.ListFunctionUrlConfigsInput,
) (*lambdaapi.ListFunctionUrlConfigsOutput, error) {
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
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFound(urlNoFunction)
	}

	all := make([]lambdaapi.FunctionUrlConfig, 0, len(fn.URLs))
	for _, u := range fn.orderedURLs() {
		all = append(all, u.out(p.functionURL(t.region, u)))
	}

	items, next := page(all, func(u lambdaapi.FunctionUrlConfig) string { return str(u.FunctionArn) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListFunctionUrlConfigsOutput{FunctionUrlConfigs: items, NextMarker: next}, nil
}
