package lambda

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"sync"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// The values of a version's State and LastUpdateStatus.
const (
	statePending    = "Pending"
	stateActive     = "Active"
	updateProgress  = "InProgress"
	updateSucceeded = "Successful"
	reasonCreating  = "Creating"
	creatingMessage = "The function is being created."
	packageZip      = "Zip"
	packageImage    = "Image"
)

// codeRef is a zip package: the blob that holds it and what Lambda reports of
// it. Versions published from $LATEST share it, so it is removed only once no
// version names it.
type codeRef struct {
	// ID is the last segment of the Code.Location URL, random and never
	// reused, so a URL names one package and cannot be guessed from another.
	ID string `json:"id"`
	// Blob is the id of the bytes in the provider's blob store.
	Blob   string `json:"blob"`
	Sha256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// imageRef is a container image package.
type imageRef struct {
	URI    string `json:"uri"`
	Sha256 string `json:"sha256"`
}

// status is a version's State and LastUpdateStatus with their reasons. An
// empty field is not reported.
type status struct {
	State                string `json:"state,omitzero"`
	StateReason          string `json:"stateReason,omitzero"`
	StateReasonCode      string `json:"stateReasonCode,omitzero"`
	LastUpdate           string `json:"lastUpdate,omitzero"`
	LastUpdateReason     string `json:"lastUpdateReason,omitzero"`
	LastUpdateReasonCode string `json:"lastUpdateReasonCode,omitzero"`
}

// settling reports whether the version is waiting for its transition to
// Active or Successful.
func (s *status) settling() bool {
	return s.State == statePending || s.LastUpdate == updateProgress
}

// settle is the status a transition ends in: Active, and the update
// Successful.
func (s *status) settle() {
	*s = status{State: stateActive, LastUpdate: updateSucceeded}
}

// version is one version of a function, $LATEST or a published one: its
// configuration as LocalStack's VersionFunctionConfiguration holds it. Its
// fields are the snapshot's.
type version struct {
	Qualifier   string `json:"qualifier"`
	Description string `json:"description"`
	Role        string `json:"role"`
	Timeout     int32  `json:"timeout"`
	// starting is set while a transition is armed for the version: an update
	// of $LATEST then conflicts. It is not saved: Restore starts again the
	// transition of a version saved in one. It sits in the padding after
	// Timeout, which keeps a version in the 448-byte size class; moving a
	// saved field instead would change the order of the snapshot's keys.
	starting      bool
	Runtime       string                      `json:"runtime,omitzero"`
	MemorySize    int32                       `json:"memorySize"`
	Handler       string                      `json:"handler,omitzero"`
	PackageType   string                      `json:"packageType"`
	Environment   map[string]string           `json:"environment,omitzero"`
	Architectures []string                    `json:"architectures,omitzero"`
	TracingMode   string                      `json:"tracingMode"`
	Ephemeral     int32                       `json:"ephemeral"`
	DeadLetterARN string                      `json:"deadLetterArn,omitzero"`
	ImageConfig   *lambdaapi.ImageConfig      `json:"imageConfig,omitzero"`
	Logging       lambdaapi.LoggingConfig     `json:"logging"`
	SnapStart     lambdaapi.SnapStartResponse `json:"snapStart"`
	RuntimeARN    string                      `json:"runtimeArn,omitzero"`
	Code          *codeRef                    `json:"code,omitzero"`
	Image         *imageRef                   `json:"image,omitzero"`
	// Layers are the layer versions the version names, in the order they are
	// unpacked into /opt.
	Layers       []layerRef `json:"layers,omitzero"`
	LastModified string     `json:"lastModified"`
	RevisionID   string     `json:"revisionId"`
	// Internal changes with every change to the configuration or code, and is
	// what PublishVersion compares to tell whether $LATEST changed since the
	// last version.
	Internal string `json:"internal"`
	Status   status `json:"status"`

	// gen tells the transition armed last from an older one. It is not saved.
	gen uint64
}

// clone copies v deeply enough that changing the copy's fields leaves v as it
// was: the code and image records are shared, since they are never changed.
func (v *version) clone() *version {
	c := *v
	c.Environment = cloneEnv(v.Environment)
	c.Architectures = slices.Clone(v.Architectures)
	c.Layers = slices.Clone(v.Layers)
	c.starting, c.gen = false, 0

	if v.ImageConfig != nil {
		ic := *v.ImageConfig
		c.ImageConfig = &ic
	}

	return &c
}

// cloneEnv copies an environment, keeping nil apart from empty.
func cloneEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}

	return maps.Clone(env)
}

// codeSha256 is the CodeSha256 Lambda reports: the zip's or the image's.
func (v *version) codeSha256() string {
	switch {
	case v.Code != nil:
		return v.Code.Sha256
	case v.Image != nil:
		return v.Image.Sha256
	default:
		return ""
	}
}

// alias is a named pointer to a version.
type alias struct {
	Name            string             `json:"name"`
	FunctionVersion string             `json:"functionVersion"`
	Description     string             `json:"description"`
	Weights         map[string]float64 `json:"weights,omitzero"`
	RevisionID      string             `json:"revisionId"`
	// Seq orders the aliases of a function as they were created.
	Seq uint64 `json:"seq"`
}

// function is a function: its versions by qualifier, $LATEST among them, its
// aliases by name and its tags.
type function struct {
	Name        string
	Seq         uint64
	Versions    map[string]*version
	Aliases     map[string]*alias
	NextVersion int
	Tags        map[string]string
	// InvokeConfigs are the FunctionEventInvokeConfigs by qualifier: $LATEST,
	// a version or an alias.
	InvokeConfigs map[string]*invokeConfig
	// Reserved is the function's ReservedConcurrentExecutions, nil when it
	// reserves none.
	Reserved *int32
	// Policies are the resource-based policies' statements by qualifier,
	// $LATEST for the unqualified function. A slice is never changed once
	// stored: a change stores a new one.
	Policies map[string][]*statement
	// URLs are the function URLs by qualifier: $LATEST or an alias.
	URLs map[string]*urlConfig
	// CodeSigning is the ARN of the code signing configuration the function
	// names, empty when it names none.
	CodeSigning string
	// Recursion is the function's RecursiveLoop, empty for Terminate.
	Recursion string
	// Runtimes are the runtime management configurations by qualifier.
	Runtimes map[string]*runtimeManagement
	// Provisioned are the provisioned concurrency configs by qualifier: a
	// version or an alias.
	Provisioned map[string]provisioned
}

// latest is the function's $LATEST version, which every function has.
func (f *function) latest() *version {
	return f.Versions[latest]
}

// orderedVersions is the function's versions in LocalStack's order: $LATEST,
// then the published ones by number.
func (f *function) orderedVersions() []*version {
	out := slices.Collect(maps.Values(f.Versions))
	slices.SortFunc(out, func(a, b *version) int {
		return cmp.Compare(versionRank(a.Qualifier), versionRank(b.Qualifier))
	})

	return out
}

// versionRank orders a qualifier: $LATEST first, then by number.
func versionRank(qualifier string) int {
	n, err := strconv.Atoi(qualifier)
	if err != nil {
		return -1
	}

	return n
}

// orderedAliases is the function's aliases in the order they were created.
func (f *function) orderedAliases() []*alias {
	out := slices.Collect(maps.Values(f.Aliases))
	slices.SortFunc(out, func(a, b *alias) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}

// codeUsed reports whether any version of the function names the package.
func (f *function) codeUsed(c *codeRef) bool {
	for _, v := range f.Versions {
		if v.Code != nil && v.Code.ID == c.ID {
			return true
		}
	}

	return false
}

// State is the functions and event source mappings of one account and
// region. Its lock guards the maps and everything in each function and
// mapping.
type State struct {
	mu        sync.RWMutex
	functions map[string]*function
	// mappings are the event source mappings by UUID.
	mappings map[string]*mapping
	// cscs are the code signing configurations by ARN.
	cscs map[string]*codeSigningConfig
	// layers are the layers by name.
	layers map[string]*layer
	// seq numbers functions, aliases, mappings, code signing configurations
	// and layers in the order they were created.
	seq uint64
	// allocated is the sum of every function's allocation: the concurrency
	// on-demand invocations of a function with no reservation cannot use.
	// Every change to a reservation, a provisioned config or the functions
	// moves it (realloc), so a lease reads it without a walk.
	allocated int
}

// allocation is the concurrency fn takes from the account's unreserved
// pool before any invocation runs, as LocalStack's get_invocation_lease
// counts it: its reservation, or what its configs provision.
func (f *function) allocation() int {
	if f.Reserved != nil {
		return int(*f.Reserved)
	}

	return int(f.provisionedSum())
}

// realloc runs change, which changes fn's reservation or provisioned
// configs, and moves the State's allocated by what fn's allocation moved.
// The caller holds the lock for writing.
func (s *State) realloc(fn *function, change func()) {
	before := fn.allocation()
	change()
	s.allocated += fn.allocation() - before
}

// dropFunction removes fn from the State. The caller holds the lock for
// writing.
func (s *State) dropFunction(fn *function) {
	delete(s.functions, fn.Name)
	s.allocated -= fn.allocation()
}

// recount sets allocated from the functions. The caller holds the lock for
// writing.
func (s *State) recount() {
	s.allocated = 0
	for _, fn := range s.functions {
		s.allocated += fn.allocation()
	}
}

func newState(string, string) *State {
	return &State{
		functions: map[string]*function{}, mappings: map[string]*mapping{},
		cscs: map[string]*codeSigningConfig{}, layers: map[string]*layer{},
	}
}

// taken is what take empties a State of.
type taken struct {
	functions map[string]*function
	mappings  map[string]*mapping
	layers    map[string]*layer
}

// reset empties the State in place.
func (s *State) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.functions = map[string]*function{}
	s.mappings = map[string]*mapping{}
	s.cscs = map[string]*codeSigningConfig{}
	s.layers = map[string]*layer{}
	s.allocated = 0
}

// take empties the State and returns the functions, mappings and layers it
// held. The caller removes their code and stops their pollers.
func (s *State) take() taken {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := taken{functions: s.functions, mappings: s.mappings, layers: s.layers}
	s.functions, s.mappings = map[string]*function{}, map[string]*mapping{}
	s.cscs, s.layers = map[string]*codeSigningConfig{}, map[string]*layer{}
	s.allocated = 0

	return out
}

// next is the State's next sequence number. The caller holds the lock.
func (s *State) next() uint64 {
	s.seq++

	return s.seq
}

// ordered is the State's functions in the order they were created. The
// caller holds the lock.
func (s *State) ordered() []*function {
	out := slices.Collect(maps.Values(s.functions))
	slices.SortFunc(out, func(a, b *function) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}
