package lambda

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
)

// layerARNCheck is LocalStack's LAYER_VERSION_ARN_PATTERN: a layer's ARN,
// with its version or without. Its groups are the region, the account, the
// name and the version.
var layerARNCheck = regexp.MustCompile(`^arn:aws[a-zA-Z-]*:lambda:([^:]+):(\d{12}):layer:([^:]+)(?::(\d+))?$`)

// The messages LocalStack answers a layer call with.
const (
	layerVersionLow = "Layer Version Cannot be less than 1"
	layerARNPattern = `(arn:(aws[a-zA-Z-]*)?:lambda:(eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:` +
		`\d{12}:layer:[a-zA-Z0-9-_]+:[0-9]+)|(arn:[a-zA-Z0-9-]+:lambda:::awslayer:[a-zA-Z0-9-_]+)`
	layerGetAction    = "lambda:GetLayerVersion"
	layerRevisionMiss = "The Revision Id provided does not match the latest Revision Id. " +
		"Call the GetLayerPolicy API to retrieve the latest Revision Id"
	layerArchitectures = "[x86_64, arm64]"
	// validLayerRuntimes is LocalStack's VALID_LAYER_RUNTIMES, as its error
	// message prints it.
	validLayerRuntimes = "[ruby3.5, ruby2.6, dotnetcore1.0, python3.7, nodejs8.10, nasa, ruby2.7, " +
		"python2.7-greengrass, dotnetcore2.0, python3.8, java21, dotnet6, dotnetcore2.1, python3.9, java11, " +
		"nodejs6.10, provided, dotnetcore3.1, dotnet8, java25, java17, nodejs, nodejs4.3, java8.al2, go1.x, " +
		"dotnet10, nodejs20.x, go1.9, byol, nodejs10.x, provided.al2023, nodejs22.x, python3.10, java8, " +
		"nodejs12.x, python3.11, nodejs24.x, nodejs8.x, python3.12, nodejs14.x, nodejs8.9, nodejs26.x, " +
		"python3.13, python3.14, nodejs16.x, python3.15, provided.al2, nodejs4.3-edge, nodejs18.x, ruby3.2, " +
		"python3.4, ruby3.3, ruby3.4, ruby2.5, python3.6, python2.7]"
)

// layer is a layer: its versions by number, and the number the next one
// takes, which never goes back, even once every version is deleted.
type layer struct {
	Name        string                  `json:"name"`
	NextVersion int64                   `json:"nextVersion"`
	Versions    map[int64]*layerVersion `json:"versions"`
	// Seq orders the layers of a State as they were created.
	Seq uint64 `json:"seq"`
}

// layerVersion is one version of a layer. It is never changed in place: a
// change to its policy stores a copy in its place (replacePolicy), so a
// snapshot's copy of the layer is its own.
type layerVersion struct {
	Version       int64        `json:"version"`
	Description   string       `json:"description"`
	License       *string      `json:"license,omitzero"`
	Runtimes      []string     `json:"runtimes,omitzero"`
	Architectures []string     `json:"architectures,omitzero"`
	Created       string       `json:"created"`
	Code          *codeRef     `json:"code"`
	Policy        *layerPolicy `json:"policy,omitzero"`
}

// layerPolicy is a layer version's resource-based policy: its statements in
// the order they were added. A policy is never changed once stored.
type layerPolicy struct {
	RevisionID string            `json:"revisionId"`
	Statements []*layerStatement `json:"statements"`
}

// layerStatement is a statement of a layer version's policy, in the shape
// LocalStack writes it.
type layerStatement struct {
	Sid       string `json:"Sid"`
	Effect    string `json:"Effect"`
	Principal string `json:"Principal"`
	Action    string `json:"Action"`
	Resource  string `json:"Resource"`
}

// layerPolicyDoc is the policy document GetLayerVersionPolicy answers.
type layerPolicyDoc struct {
	Version   string            `json:"Version"`
	ID        string            `json:"Id"`
	Statement []*layerStatement `json:"Statement"`
}

// layerRef is a layer version a function version names: its ARN and its
// package. The function keeps the package when the layer version is deleted,
// as on AWS.
type layerRef struct {
	ARN  string   `json:"arn"`
	Code *codeRef `json:"code"`
}

// valid reports whether the package names a blob.
func (c *codeRef) valid() bool {
	return c != nil && c.Blob != ""
}

// valid reports whether a layer read from a snapshot holds versions that are
// whole, each under the number the layer gives it.
func (l *layer) valid() bool {
	for n, lv := range l.Versions {
		if lv == nil || lv.Version != n || n < 1 || n >= l.NextVersion || !lv.Code.valid() {
			return false
		}
	}

	return true
}

// clone copies the layer and its map of versions; the versions are shared,
// since none is changed in place once stored.
func (l *layer) clone() *layer {
	c := *l
	c.Versions = maps.Clone(l.Versions)

	return &c
}

// layerARN is the ARN of a layer.
func layerARN(name, accountID, region string) string {
	return "arn:" + account.Partition(region) + ":lambda:" + region + ":" + accountID + ":layer:" + name
}

// layerPlace is where a layer call's LayerName points: its account, region
// and name, from its ARN or from the call, as LocalStack's _resolve_layer.
func layerPlace(c call, nameOrARN string) (string, string, string) {
	if m := layerARNCheck.FindStringSubmatch(nameOrARN); m != nil {
		return m[2], m[1], m[3]
	}

	return c.account, c.region, nameOrARN
}

// out is lv as PublishLayerVersion and GetLayerVersion answer it.
func (lv *layerVersion) out(p *Provider, arn string) *lambdaapi.PublishLayerVersionOutput {
	return &lambdaapi.PublishLayerVersionOutput{
		Content: &lambdaapi.LayerVersionContentOutput{
			Location: new(p.location(lv.Code)), CodeSha256: new(lv.Code.Sha256), CodeSize: new(lv.Code.Size),
		},
		LayerArn: new(arn), LayerVersionArn: new(arn + ":" + strconv.FormatInt(lv.Version, 10)),
		Description: new(lv.Description), CreatedDate: new(lv.Created), Version: new(lv.Version),
		CompatibleRuntimes: lv.Runtimes, LicenseInfo: lv.License, CompatibleArchitectures: lv.Architectures,
	}
}

// item is lv as ListLayerVersions and ListLayers answer it.
func (lv *layerVersion) item(arn string) lambdaapi.LayerVersionsListItem {
	return lambdaapi.LayerVersionsListItem{
		LayerVersionArn: new(arn + ":" + strconv.FormatInt(lv.Version, 10)), Version: new(lv.Version),
		Description: new(lv.Description), CreatedDate: new(lv.Created), CompatibleRuntimes: lv.Runtimes,
		LicenseInfo: lv.License, CompatibleArchitectures: lv.Architectures,
	}
}

// ordered is the layer's versions by number.
func (l *layer) ordered() []*layerVersion {
	out := slices.Collect(maps.Values(l.Versions))
	slices.SortFunc(out, func(a, b *layerVersion) int { return cmp.Compare(a.Version, b.Version) })

	return out
}

// orderedLayers is the State's layers in the order they were created. The
// caller holds the lock.
func (s *State) orderedLayers() []*layer {
	out := slices.Collect(maps.Values(s.layers))
	slices.SortFunc(out, func(a, b *layer) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}

// layerVersionOf is the version n of the layer name, nil when there is none.
// The caller holds the lock.
func (s *State) layerVersionOf(name string, n int64) *layerVersion {
	if l := s.layers[name]; l != nil {
		return l.Versions[n]
	}

	return nil
}

// validationErrors is LocalStack's "N validation error(s) detected: "
// message, with the failed checks joined by sep.
func validationErrors(failed []string, sep string) error {
	plural := ""
	if len(failed) > 1 {
		plural = "s"
	}

	return validation(strconv.Itoa(len(failed)) + " validation error" + plural + " detected: " +
		strings.Join(failed, sep))
}

// layerCompat is the checks LocalStack's
// validate_layer_runtimes_and_architectures fails: a runtime outside its
// runtimes, an architecture outside x86_64 and arm64.
func layerCompat(runtimes, architectures []string) []string {
	var failed []string

	if slices.ContainsFunc(runtimes, func(r string) bool { return !allRuntimes[r] }) {
		failed = append(failed, "Value '["+strings.Join(runtimes, ", ")+"]' at 'compatibleRuntimes' failed to "+
			"satisfy constraint: Member must satisfy enum value set: "+validRuntimes)
	}

	if slices.ContainsFunc(architectures, func(a string) bool { return a != archX86 && a != archARM }) {
		failed = append(failed, "Value '["+strings.Join(architectures, ", ")+"]' at 'compatibleArchitectures' "+
			"failed to satisfy constraint: Member must satisfy constraint: [Member must satisfy enum value set: "+
			layerArchitectures+", Member must not be null]")
	}

	return failed
}

// PublishLayerVersion stores a layer's package as its next version, and
// makes the layer with its first.
func (p *Provider) PublishLayerVersion(
	ctx context.Context, in *lambdaapi.PublishLayerVersionInput,
) (*lambdaapi.PublishLayerVersionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	if failed := layerCompat(in.CompatibleRuntimes, in.CompatibleArchitectures); len(failed) > 0 {
		return nil, validationErrors(failed, "; ")
	}

	content := in.Content
	if content == nil {
		content = &lambdaapi.LayerVersionContentInput{}
	}

	code, err := p.fetchCode(ctx, &c, content.ZipFile, content.S3Bucket, content.S3Key, content.S3ObjectVersion,
		"Please provide a source for the layer content.")
	if err != nil {
		return nil, err
	}

	name := str(in.LayerName)
	lv := &layerVersion{
		Description: str(in.Description), License: in.LicenseInfo, Runtimes: in.CompatibleRuntimes,
		Architectures: in.CompatibleArchitectures, Created: p.date(), Code: code,
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(c.account, c.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	l := s.layers[name]
	if l == nil {
		l = &layer{Name: name, NextVersion: 1, Versions: map[int64]*layerVersion{}, Seq: s.next()}
		s.layers[name] = l
	}

	lv.Version = l.NextVersion
	l.NextVersion++
	l.Versions[lv.Version] = lv

	return lv.out(p, layerARN(name, c.account, c.region)), nil
}

// GetLayerVersion answers a version of a layer, which may be another
// account's.
func (p *Provider) GetLayerVersion(
	ctx context.Context, in *lambdaapi.GetLayerVersionInput,
) (*lambdaapi.GetLayerVersionResponse, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	if in.VersionNumber == nil || *in.VersionNumber < 1 {
		return nil, invalidParameter(layerVersionLow)
	}

	acct, region, name := layerPlace(c, str(in.LayerName))

	return p.layerVersionOut(acct, region, name, *in.VersionNumber)
}

// GetLayerVersionByArn answers the layer version an ARN names.
//
//nolint:revive // var-naming: the generated Handler names the operation GetLayerVersionByArn.
func (p *Provider) GetLayerVersionByArn(
	ctx context.Context, in *lambdaapi.GetLayerVersionByArnInput,
) (*lambdaapi.GetLayerVersionResponse, error) {
	arn := str(in.Arn)

	m := layerARNCheck.FindStringSubmatch(arn)
	if m == nil || m[4] == "" {
		return nil, validation("1 validation error detected: Value '" + arn + "' at 'arn' failed to satisfy " +
			"constraint: Member must satisfy regular expression pattern: " + layerARNPattern)
	}

	n, err := strconv.ParseInt(m[4], 10, 64)
	if err != nil {
		return nil, notFound(urlNoResource)
	}

	return p.layerVersionOut(m[2], m[1], m[3], n)
}

// layerVersionOut answers the version n of a layer.
func (p *Provider) layerVersionOut(acct, region, name string, n int64) (*lambdaapi.GetLayerVersionResponse, error) {
	s := p.stateAt(acct, region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	lv := s.layerVersionOf(name, n)
	if lv == nil {
		return nil, notFound(urlNoResource)
	}

	return (*lambdaapi.GetLayerVersionResponse)(lv.out(p, layerARN(name, acct, region))), nil
}

// layerFilter is the checks of ListLayers' filters LocalStack fails.
func layerFilter(runtime, architecture *string) []string {
	var failed []string

	if architecture != nil && *architecture != archX86 && *architecture != archARM {
		failed = append(failed, "Value '"+*architecture+"' at 'compatibleArchitecture' failed to satisfy "+
			"constraint: Member must satisfy enum value set: "+layerArchitectures)
	}

	if runtime != nil && !allRuntimes[*runtime] {
		failed = append(failed, "Value '"+*runtime+"' at 'compatibleRuntime' failed to satisfy constraint: "+
			"Member must satisfy enum value set: "+validLayerRuntimes)
	}

	return failed
}

// ListLayers answers every layer with its latest version, in the order the
// layers were created. The filters are checked and not applied, as in
// LocalStack.
func (p *Provider) ListLayers(
	ctx context.Context, in *lambdaapi.ListLayersInput,
) (*lambdaapi.ListLayersOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	if failed := layerFilter(in.CompatibleRuntime, in.CompatibleArchitecture); len(failed) > 0 {
		return nil, validationErrors(failed, ";")
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()

	items := []lambdaapi.LayersListItem{}

	for _, l := range s.orderedLayers() {
		versions := l.ordered()
		if len(versions) == 0 {
			continue
		}

		arn := layerARN(l.Name, c.account, c.region)
		latestItem := versions[len(versions)-1].item(arn)
		items = append(items, lambdaapi.LayersListItem{
			LayerName: new(l.Name), LayerArn: new(arn), LatestMatchingVersion: &latestItem,
		})
	}

	s.mu.RUnlock()

	got, next := page(items, func(i lambdaapi.LayersListItem) string { return str(i.LayerArn) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListLayersOutput{Layers: got, NextMarker: next}, nil
}

// ListLayerVersions answers a layer's versions, the latest first.
func (p *Provider) ListLayerVersions(
	ctx context.Context, in *lambdaapi.ListLayerVersionsInput,
) (*lambdaapi.ListLayerVersionsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	var runtimes, architectures []string
	if in.CompatibleRuntime != nil {
		runtimes = []string{*in.CompatibleRuntime}
	}

	if in.CompatibleArchitecture != nil {
		architectures = []string{*in.CompatibleArchitecture}
	}

	if failed := layerCompat(runtimes, architectures); len(failed) > 0 {
		return nil, validationErrors(failed, ";")
	}

	acct, region, name := layerPlace(c, str(in.LayerName))
	s := p.stateAt(acct, region)

	s.mu.RLock()

	items := []lambdaapi.LayerVersionsListItem{}

	if l := s.layers[name]; l != nil {
		arn := layerARN(name, acct, region)

		for _, lv := range slices.Backward(l.ordered()) {
			items = append(items, lv.item(arn))
		}
	}

	s.mu.RUnlock()

	got, next := page(items, func(i lambdaapi.LayerVersionsListItem) string { return str(i.LayerVersionArn) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListLayerVersionsOutput{LayerVersions: got, NextMarker: next}, nil
}

// DeleteLayerVersion removes a layer version, and answers the same when
// there is none. Functions that name it keep its package, which is removed
// once nothing names it.
func (p *Provider) DeleteLayerVersion(
	ctx context.Context, in *lambdaapi.DeleteLayerVersionInput,
) (*lambdaapi.DeleteLayerVersionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	if in.VersionNumber == nil || *in.VersionNumber < 1 {
		return nil, invalidParameter(layerVersionLow)
	}

	acct, region, name := layerPlace(c, str(in.LayerName))

	// The transfer lock held for writing keeps a function from taking the
	// package between the check below and its removal.
	p.transfer.Lock()
	defer p.transfer.Unlock()

	s := p.stateAt(acct, region)

	s.mu.Lock()

	var gone *codeRef

	if l := s.layers[name]; l != nil && l.Versions[*in.VersionNumber] != nil {
		gone = l.Versions[*in.VersionNumber].Code
		delete(l.Versions, *in.VersionNumber)
	}

	s.mu.Unlock()

	if gone != nil {
		p.removeUnnamed([]string{gone.Blob})
	}

	return &lambdaapi.DeleteLayerVersionOutput{}, nil
}

// layerBlobs is the blob of every layer package the versions name.
func layerBlobs(versions ...*version) []string {
	var out []string

	for _, v := range versions {
		for _, ref := range v.Layers {
			out = append(out, ref.Code.Blob)
		}
	}

	return out
}

// dropLayerCode removes each layer package in blobs that nothing names any
// more: a layer version, or a function version of any State. It takes the
// transfer lock for writing, so the caller holds no lock of the provider's.
// With no blobs it takes none.
func (p *Provider) dropLayerCode(blobs []string) {
	if len(blobs) == 0 {
		return
	}

	p.transfer.Lock()
	defer p.transfer.Unlock()

	p.removeUnnamed(blobs)
}

// removeUnnamed removes each layer package in blobs that nothing names: the
// one rule every way a layer package can lose its last name ends in. The
// caller holds the transfer lock for writing, which keeps a function from
// taking a package between the check and its removal, and no State's lock.
func (p *Provider) removeUnnamed(blobs []string) {
	seen := make(map[string]bool, len(blobs))

	for _, b := range blobs {
		if seen[b] {
			continue
		}

		seen[b] = true

		if !p.layerCodeNamed(b) {
			_ = p.blobs.Remove(b)
		}
	}
}

// layerCodeNamed reports whether a layer version or a function version names
// the blob. The caller holds the transfer lock for writing, and no State's
// lock.
func (p *Provider) layerCodeNamed(blob string) bool {
	named := false

	p.states.Range(func(_, _ string, s *State) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()

		for b := range blobsOf(s.functions, s.layers) {
			if b == blob {
				named = true

				break
			}
		}

		return !named
	})

	return named
}

// findLayers checks the layer versions a function of acct in region names,
// in LocalStack's order (_validate_layers), and returns them. It takes each
// layer's State lock in turn, so the caller holds none.
func (p *Provider) findLayers(arns []string, acct, region string) ([]layerRef, error) {
	if len(arns) > layerLimit {
		return nil, invalidParameter("Cannot reference more than 5 layers.")
	}

	refs := make([]layerRef, 0, len(arns))
	visited := map[string]string{}

	for _, arn := range arns {
		m := layerARNCheck.FindStringSubmatch(arn)
		if m == nil || m[4] == "" {
			return nil, validation("1 validation error detected: Value '[" + arn + "]' at 'layers' failed to " +
				"satisfy constraint: Member must satisfy constraint: [Member must have length less than or equal " +
				"to 2048, Member must have length greater than or equal to 1, Member must satisfy regular " +
				"expression pattern: " + layerARNPattern + ", Member must not be null]")
		}

		ref, err := p.findLayer(arn, m, acct, region)
		if err != nil {
			return nil, err
		}

		base := arn[:strings.LastIndex(arn, ":")]
		if first, ok := visited[base]; ok {
			return nil, invalidParameter("Two different versions of the same layer are not allowed to be " +
				"referenced in the same function. " + first + " and " + arn + " are versions of the same layer.")
		}

		visited[base] = arn
		refs = append(refs, ref)
	}

	return refs, nil
}

// findLayer is the layer version arn names, m its match of layerARNCheck,
// for a function of acct in region.
func (p *Provider) findLayer(arn string, m []string, acct, region string) (layerRef, error) {
	layerRegion, layerAcct, name := m[1], m[2], m[3]

	n, err := strconv.ParseInt(m[4], 10, 64)
	if err != nil {
		return layerRef{}, invalidParameter("Layer version " + arn + " does not exist.")
	}

	if layerAcct == acct && layerRegion != region {
		return layerRef{}, invalidParameter("Layers are not in the same region as the function. " +
			"Layers are expected to be in region " + region + ".")
	}

	s := p.stateAt(layerAcct, layerRegion)

	s.mu.RLock()
	lv := s.layerVersionOf(name, n)
	s.mu.RUnlock()

	switch {
	case lv != nil && layerRegion == region:
		return layerRef{ARN: arn, Code: lv.Code}, nil
	case layerAcct == acct:
		return layerRef{}, invalidParameter("Layer version " + arn + " does not exist.")
	default:
		// Another account's layer in another region, or one that is not
		// there, which LocalStack Community would fetch from AWS.
		return layerRef{}, &awserr.Error{
			Code: accessDeniedCode, StatusCode: http.StatusForbidden, Fault: awserr.FaultSender,
			Message: "User: arn:" + account.Partition(region) + ":iam::" + acct + ":user/localstack-testing " +
				"is not authorized to perform: lambda:GetLayerVersion on resource: " + arn + " because no " +
				"resource-based policy allows the lambda:GetLayerVersion action",
		}
	}
}

// layerVersionMissing is the answer for the layer version a permission call
// names that does not exist, with the ARN written from the LayerName as
// given, as LocalStack writes it.
func layerVersionMissing(given, acct, region string, n int64) error {
	return notFound("Layer version " + layerARN(given, acct, region) + ":" + strconv.FormatInt(n, 10) +
		" does not exist.")
}

// AddLayerVersionPermission adds a statement to a layer version's policy.
// gostack keeps it and enforces none, as LocalStack.
func (p *Provider) AddLayerVersionPermission(
	ctx context.Context, in *lambdaapi.AddLayerVersionPermissionInput,
) (*lambdaapi.AddLayerVersionPermissionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	given := str(in.LayerName)
	acct, region, name := layerPlace(c, given)
	n := deref(in.VersionNumber)

	if str(in.Action) != layerGetAction {
		return nil, validation("1 validation error detected: Value '" + str(in.Action) + "' at 'action' failed " +
			"to satisfy constraint: Member must satisfy regular expression pattern: " + layerGetAction)
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(acct, region)

	s.mu.Lock()
	defer s.mu.Unlock()

	lv := s.layerVersionOf(name, n)
	if lv == nil {
		return nil, layerVersionMissing(given, acct, region, n)
	}

	policy := lv.Policy
	if policy == nil {
		policy = &layerPolicy{RevisionID: newRevision()}
	}

	sid := str(in.StatementId)
	if slices.ContainsFunc(policy.Statements, func(st *layerStatement) bool { return st.Sid == sid }) {
		return nil, conflict("The statement id (" + sid + ") provided already exists. Please provide a new " +
			"statement id, or remove the existing statement.")
	}

	if str(in.RevisionId) != "" && *in.RevisionId != policy.RevisionID {
		return nil, (&lambdaapi.PreconditionFailedException{Type: user()}).Err(layerRevisionMiss)
	}

	st := &layerStatement{
		Sid: sid, Effect: "Allow", Principal: str(in.Principal), Action: layerGetAction,
		Resource: layerARN(name, acct, region) + ":" + strconv.FormatInt(n, 10),
	}

	doc, err := writePolicyJSON(st)
	if err != nil {
		return nil, err
	}

	lv = s.replacePolicy(name, lv, &layerPolicy{
		RevisionID: newRevision(), Statements: append(slices.Clip(policy.Statements), st),
	})

	return &lambdaapi.AddLayerVersionPermissionOutput{Statement: new(doc), RevisionId: new(lv.Policy.RevisionID)}, nil
}

// RemoveLayerVersionPermission removes a statement from a layer version's
// policy.
func (p *Provider) RemoveLayerVersionPermission(
	ctx context.Context, in *lambdaapi.RemoveLayerVersionPermissionInput,
) (*lambdaapi.RemoveLayerVersionPermissionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	given := str(in.LayerName)
	acct, region, name := layerPlace(c, given)
	n := deref(in.VersionNumber)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(acct, region)

	s.mu.Lock()
	defer s.mu.Unlock()

	lv := s.layerVersionOf(name, n)
	if lv == nil {
		return nil, layerVersionMissing(given, acct, region, n)
	}

	policy := lv.Policy
	if policy == nil {
		policy = &layerPolicy{}
	}

	if str(in.RevisionId) != "" && *in.RevisionId != policy.RevisionID {
		return nil, (&lambdaapi.PreconditionFailedException{Type: user()}).Err(layerRevisionMiss)
	}

	sid := str(in.StatementId)

	i := slices.IndexFunc(policy.Statements, func(st *layerStatement) bool { return st.Sid == sid })
	if i < 0 {
		return nil, notFound("Statement " + sid + " is not found in resource policy.")
	}

	s.replacePolicy(name, lv, &layerPolicy{
		RevisionID: newRevision(), Statements: slices.Delete(slices.Clone(policy.Statements), i, i+1),
	})

	return &lambdaapi.RemoveLayerVersionPermissionOutput{}, nil
}

// replacePolicy stores a copy of lv, a version of the layer name, with
// policy, in lv's place, and returns it: a snapshot that copied the layer
// before keeps lv as it was. The caller holds the State's lock.
func (s *State) replacePolicy(name string, lv *layerVersion, policy *layerPolicy) *layerVersion {
	next := *lv
	next.Policy = policy
	s.layers[name].Versions[lv.Version] = &next

	return &next
}

// GetLayerVersionPolicy answers a layer version's policy.
func (p *Provider) GetLayerVersionPolicy(
	ctx context.Context, in *lambdaapi.GetLayerVersionPolicyInput,
) (*lambdaapi.GetLayerVersionPolicyOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	given := str(in.LayerName)
	acct, region, name := layerPlace(c, given)
	n := deref(in.VersionNumber)

	s := p.stateAt(acct, region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	lv := s.layerVersionOf(name, n)
	if lv == nil {
		return nil, layerVersionMissing(given, acct, region, n)
	}

	if lv.Policy == nil {
		return nil, notFound("No policy is associated with the given resource.")
	}

	statements := lv.Policy.Statements
	if statements == nil {
		statements = []*layerStatement{}
	}

	doc, err := writePolicyJSON(layerPolicyDoc{Version: "2012-10-17", ID: "default", Statement: statements})
	if err != nil {
		return nil, err
	}

	return &lambdaapi.GetLayerVersionPolicyOutput{Policy: new(doc), RevisionId: new(lv.Policy.RevisionID)}, nil
}

// writePolicyJSON writes v as Python's json.dumps does, which is how
// LocalStack writes a layer's statement and policy.
func writePolicyJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", serviceError("write the policy: " + err.Error())
	}

	doc, err := pyDumps(raw)
	if err != nil {
		return "", serviceError("write the policy: " + err.Error())
	}

	return string(doc), nil
}

// deref is *p, or zero when p is nil.
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}

	return *p
}
