package lambda

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
)

// snapshotVersion is the version of the snapshot envelope: {"v":1,"data":...}.
// Restore refuses any other.
const snapshotVersion = 1

// snapshotOptions are the json settings of a snapshot, on both sides of it. A
// map is written in key order, so the same state gives the same bytes.
var snapshotOptions = json.JoinOptions(
	json.Deterministic(true),
	jsontext.AllowInvalidUTF8(true),
)

var errSnapshot = errors.New("lambda snapshot")

type snapshotFile struct {
	Version int          `json:"v"`
	Data    snapshotData `json:"data"`
}

type snapshotData struct {
	States []stateData `json:"states"`
}

// stateData is the functions of one account and region. Seq is the State's
// sequence, above every function's and alias's.
type stateData struct {
	Account   string         `json:"account"`
	Region    string         `json:"region"`
	Seq       uint64         `json:"seq"`
	Functions []functionData `json:"functions"`
	// Mappings are the event source mappings in the order they were created.
	Mappings []*mapping `json:"mappings,omitzero"`
	// CodeSigningConfigs are the code signing configurations in the order
	// they were created.
	CodeSigningConfigs []*codeSigningConfig `json:"codeSigningConfigs,omitzero"`
	// Layers are the layers in the order they were created.
	Layers []*layer `json:"layers,omitzero"`
}

// functionData is a function with its versions by qualifier and its aliases
// by name. Versions published from $LATEST share its package, by id.
type functionData struct {
	Name        string            `json:"name"`
	Seq         uint64            `json:"seq"`
	NextVersion int               `json:"nextVersion"`
	Tags        map[string]string `json:"tags,omitzero"`
	Versions    []*version        `json:"versions"`
	Aliases     []*alias          `json:"aliases,omitzero"`
	// InvokeConfigs are the FunctionEventInvokeConfigs in the order they
	// were first put.
	InvokeConfigs []*invokeConfig `json:"invokeConfigs,omitzero"`
	Reserved      *int32          `json:"reservedConcurrency,omitzero"`
	// Policies are the resource-based policies' statements by qualifier.
	Policies map[string][]*statement `json:"policies,omitzero"`
	// Extras are written as members of the function itself. They sit behind
	// one pointer, nil for a function that has none of them, so a saved
	// function costs no more for settings most functions never have.
	Extras *functionExtras `json:",embed"` //nolint:revive // struct-tag: revive does not know json/v2's embed
}

// functionExtras are the settings of a saved function that most functions
// do not have.
type functionExtras struct {
	// URLs are the function URLs in the order they were created.
	URLs []*urlConfig `json:"urls,omitzero"`
	// CodeSigning is the ARN of the code signing configuration it names.
	CodeSigning string `json:"codeSigningConfigArn,omitzero"`
	// Recursion is its RecursiveLoop.
	Recursion string `json:"recursiveLoop,omitzero"`
	// Runtimes are its runtime management configurations by qualifier.
	Runtimes map[string]*runtimeManagement `json:"runtimeManagement,omitzero"`
	// Provisioned are its provisioned concurrency configs by qualifier.
	Provisioned map[string]provisioned `json:"provisionedConcurrency,omitzero"`
}

// Snapshot writes every function to w as json. It implements
// persist.Snapshotter. Each State is copied under its lock and encoded with no
// lock held: a version is never changed in place once a copy names it, but
// its status and revision are, so each is copied.
func (p *Provider) Snapshot(w io.Writer) error {
	file := snapshotFile{Version: snapshotVersion, Data: snapshotData{States: []stateData{}}}

	p.states.Range(func(account, region string, s *State) bool {
		if saved := s.save(account, region); !saved.empty() {
			file.Data.States = append(file.Data.States, saved)
		}

		return true
	})

	slices.SortFunc(file.Data.States, func(a, b stateData) int {
		return cmp.Or(strings.Compare(a.Account, b.Account), strings.Compare(a.Region, b.Region))
	})

	err := json.MarshalEncode(jsontext.NewEncoder(w, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return fmt.Errorf("write lambda snapshot: %w", err)
	}

	return nil
}

// empty reports whether the State holds nothing to save.
func (d *stateData) empty() bool {
	return len(d.Functions) == 0 && len(d.Mappings) == 0 && len(d.CodeSigningConfigs) == 0 && len(d.Layers) == 0
}

// hasExtras reports whether f has a setting functionExtras saves. A map is
// saved when it is not nil, as omitzero writes it.
func (f *function) hasExtras() bool {
	return len(f.URLs) > 0 || f.CodeSigning != "" || f.Recursion != "" || f.Runtimes != nil || f.Provisioned != nil
}

// extrasOf is an empty slice with room for the extras of every function of
// functions that has them. The saved functions' extras share it, so no
// append may move it.
func extrasOf(functions []*function) []functionExtras {
	var n int

	for _, fn := range functions {
		if fn.hasExtras() {
			n++
		}
	}

	return make([]functionExtras, 0, n)
}

// saveExtras copies the settings functionExtras saves of f. The caller holds
// the lock.
func (f *function) saveExtras() functionExtras {
	e := functionExtras{
		CodeSigning: f.CodeSigning, Recursion: f.Recursion, Runtimes: maps.Clone(f.Runtimes),
		Provisioned: maps.Clone(f.Provisioned),
	}

	for _, u := range f.orderedURLs() {
		copied := *u
		e.URLs = append(e.URLs, &copied)
	}

	return e
}

// save copies one State.
func (s *State) save(account, region string) stateData {
	s.mu.RLock()
	defer s.mu.RUnlock()

	saved := stateData{Account: account, Region: region, Seq: s.seq, Functions: make([]functionData, 0, len(s.functions))}
	ordered := s.ordered()
	extras := extrasOf(ordered)

	for _, fn := range ordered {
		one := functionData{
			Name: fn.Name, Seq: fn.Seq, NextVersion: fn.NextVersion, Tags: maps.Clone(fn.Tags), Reserved: fn.Reserved,
			Policies: maps.Clone(fn.Policies),
			Versions: make([]*version, 0, len(fn.Versions)), Aliases: make([]*alias, 0, len(fn.Aliases)),
		}

		if fn.hasExtras() {
			extras = append(extras, fn.saveExtras())
			one.Extras = &extras[len(extras)-1]
		}

		for _, v := range fn.orderedVersions() {
			one.Versions = append(one.Versions, v.clone())
		}

		for _, a := range fn.orderedAliases() {
			copied := *a
			copied.Weights = maps.Clone(a.Weights)
			one.Aliases = append(one.Aliases, &copied)
		}

		for _, ic := range fn.orderedInvokeConfigs() {
			copied := *ic
			one.InvokeConfigs = append(one.InvokeConfigs, &copied)
		}

		saved.Functions = append(saved.Functions, one)
	}

	for _, m := range s.orderedMappings() {
		saved.Mappings = append(saved.Mappings, &mapping{
			Config: m.out(), Enabled: m.Enabled, Tags: maps.Clone(m.Tags), Seq: m.Seq,
		})
	}

	for _, csc := range s.orderedCSCs() {
		copied := *csc
		saved.CodeSigningConfigs = append(saved.CodeSigningConfigs, &copied)
	}

	for _, l := range s.orderedLayers() {
		saved.Layers = append(saved.Layers, l.clone())
	}

	return saved
}

// builtState is a State read from a snapshot, before it is put in place.
type builtState struct {
	account, region string
	seq             uint64
	functions       map[string]*function
	mappings        map[string]*mapping
	cscs            map[string]*codeSigningConfig
	layers          map[string]*layer
}

// Restore replaces every function with what r holds. It implements
// persist.Snapshotter. The snapshot is read and checked whole before anything
// is replaced, and one that is not valid leaves Lambda empty. A version a
// snapshot caught Pending or InProgress is restored so, and its transition
// starts again.
//
// It holds the transfer lock, so no call changes a State meanwhile. The
// packages the replaced functions named that the restored ones do not are
// removed, unless the snapshot did not load: the engine sets that file aside,
// and it may name them.
func (p *Provider) Restore(r io.Reader) error {
	built, err := readSnapshot(r)

	keep := map[string]struct{}{}

	for i := range built {
		for blob := range blobsOf(built[i].functions, built[i].layers) {
			keep[blob] = struct{}{}
		}
	}

	p.transfer.Lock()
	defer p.transfer.Unlock()

	var replaced []taken

	p.states.Range(func(a, r string, s *State) bool {
		gone := s.take()
		replaced = append(replaced, gone)

		for _, fn := range gone.functions {
			p.urls.removeFunction(a, r, fn)
		}

		for _, m := range gone.mappings {
			p.disarm(m)
		}

		return true
	})

	for i := range built {
		p.install(&built[i])
	}

	p.retire(context.Background(), "")

	p.restored = slices.Sorted(maps.Keys(keep))

	if err == nil {
		for _, gone := range replaced {
			for blob := range blobsOf(gone.functions, gone.layers) {
				if _, named := keep[blob]; !named {
					_ = p.blobs.Remove(blob)
				}
			}
		}
	}

	return err
}

// blobsOf is the blob of every package the functions and layers name: their
// versions' code, the layer versions they name, and the layers' versions.
func blobsOf(functions map[string]*function, layers map[string]*layer) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, fn := range functions {
			for _, v := range fn.Versions {
				if v.Code != nil && !yield(v.Code.Blob) {
					return
				}

				for _, ref := range v.Layers {
					if !yield(ref.Code.Blob) {
						return
					}
				}
			}
		}

		for _, l := range layers {
			for _, lv := range l.Versions {
				if !yield(lv.Code.Blob) {
					return
				}
			}
		}
	}
}

// install puts a State read from a snapshot in place, and starts again the
// transitions of its versions that were in one. The caller holds the
// transfer lock.
func (p *Provider) install(b *builtState) {
	s := p.states.Get(b.account, b.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.functions, s.mappings, s.cscs, s.layers, s.seq = b.functions, b.mappings, b.cscs, b.layers, b.seq
	s.recount()

	for _, fn := range s.functions {
		p.urls.addFunction(b.account, b.region, fn)
	}

	for _, fn := range s.functions {
		for _, v := range fn.Versions {
			if v.Status.settling() {
				p.start(s, fn, v)
			}
		}
	}

	for _, m := range s.orderedMappings() {
		if m.Enabled {
			p.arm(s, b.account, b.region, m)
		}
	}
}

// References returns the blob id of every package a function version or a
// layer version names. It implements persist.Referencer.
func (p *Provider) References() iter.Seq[string] {
	var ids []string

	p.states.Range(func(_, _ string, s *State) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()

		ids = slices.AppendSeq(ids, blobsOf(s.functions, s.layers))

		return true
	})

	return slices.Values(ids)
}

// Restored returns the blob ids the snapshot the last Restore read names, and
// forgets them. It implements persist.Referencer.
func (p *Provider) Restored() iter.Seq[string] {
	p.transfer.Lock()
	ids := p.restored
	p.restored = nil
	p.transfer.Unlock()

	return slices.Values(ids)
}

// SnapshotVersion implements persist.Versioned: Load leaves a file of a later
// version where it is, and never gives it to Restore.
func (*Provider) SnapshotVersion() int {
	return snapshotVersion
}

// readSnapshot decodes a snapshot, checks it and builds the States it holds.
func readSnapshot(r io.Reader) ([]builtState, error) {
	var file snapshotFile

	err := json.UnmarshalDecode(jsontext.NewDecoder(r, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshot, err)
	}

	if file.Version != snapshotVersion {
		return nil, fmt.Errorf("%w: version %d is not %d", errSnapshot, file.Version, snapshotVersion)
	}

	places := map[[2]string]bool{}
	built := make([]builtState, 0, len(file.Data.States))

	for i := range file.Data.States {
		saved := &file.Data.States[i]

		place := [2]string{saved.Account, saved.Region}
		if saved.Account == "" || saved.Region == "" || places[place] {
			return nil, fmt.Errorf("%w: account %q region %q is empty or appears twice",
				errSnapshot, saved.Account, saved.Region)
		}

		places[place] = true

		functions, err := buildFunctions(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		mappings, err := buildMappings(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		cscs, layers, err := buildExtras(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		built = append(built, builtState{
			account: saved.Account, region: saved.Region, seq: saved.Seq, functions: functions, mappings: mappings,
			cscs: cscs, layers: layers,
		})
	}

	return built, nil
}

// buildExtras checks the saved code signing configurations and layers of one
// State and builds them.
func buildExtras(saved *stateData) (map[string]*codeSigningConfig, map[string]*layer, error) {
	cscs := make(map[string]*codeSigningConfig, len(saved.CodeSigningConfigs))

	for _, csc := range saved.CodeSigningConfigs {
		if csc == nil || csc.ARN == "" || cscs[csc.ARN] != nil || csc.Seq > saved.Seq {
			return nil, nil, errors.New("a code signing configuration is not valid or appears twice")
		}

		cscs[csc.ARN] = csc
	}

	layers := make(map[string]*layer, len(saved.Layers))

	for _, l := range saved.Layers {
		if l == nil || l.Name == "" || layers[l.Name] != nil || l.Seq > saved.Seq || !l.valid() {
			return nil, nil, errors.New("a layer is not valid or appears twice")
		}

		layers[l.Name] = l
	}

	return cscs, layers, nil
}

// buildMappings checks the saved mappings of one State and builds them. A
// mapping comes back in the state its being enabled says, Creating until its
// poller starts or Disabled: one saved Deleting was already gone.
func buildMappings(saved *stateData) (map[string]*mapping, error) {
	mappings := make(map[string]*mapping, len(saved.Mappings))

	for _, m := range saved.Mappings {
		if m == nil || m.Config == nil || m.uuid() == "" || mappings[m.uuid()] != nil || m.Seq > saved.Seq {
			return nil, errors.New("an event source mapping is not valid or appears twice")
		}

		state := mappingDisabled
		if m.Enabled {
			state = mappingCreating
		}

		m.Config.State = new(state)
		mappings[m.uuid()] = m
	}

	return mappings, nil
}

// buildFunctions checks the saved functions of one State and builds them.
func buildFunctions(saved *stateData) (map[string]*function, error) {
	functions := make(map[string]*function, len(saved.Functions))

	for i := range saved.Functions {
		data := &saved.Functions[i]

		if data.Name == "" || functions[data.Name] != nil {
			return nil, fmt.Errorf("function %q has no name or appears twice", data.Name)
		}

		if data.Seq > saved.Seq || data.NextVersion < 1 {
			return nil, fmt.Errorf("function %q: sequence or next version out of range", data.Name)
		}

		fn := &function{
			Name: data.Name, Seq: data.Seq, NextVersion: data.NextVersion, Tags: data.Tags, Reserved: data.Reserved,
			Policies: data.Policies,
			Versions: make(map[string]*version, len(data.Versions)), Aliases: make(map[string]*alias, len(data.Aliases)),
		}

		var urls []*urlConfig

		if e := data.Extras; e != nil {
			fn.CodeSigning, fn.Recursion, fn.Runtimes, fn.Provisioned = e.CodeSigning, e.Recursion, e.Runtimes, e.Provisioned
			urls = e.URLs
		}

		if fn.Tags == nil {
			fn.Tags = map[string]string{}
		}

		err := fn.buildVersions(data.Versions)
		if err != nil {
			return nil, err
		}

		for _, a := range data.Aliases {
			if a == nil || !isAlias(a.Name) || fn.Aliases[a.Name] != nil || a.Seq > saved.Seq {
				return nil, fmt.Errorf("function %q: an alias is not valid or appears twice", data.Name)
			}

			fn.Aliases[a.Name] = a
		}

		err = fn.buildInvokeConfigs(data.InvokeConfigs, saved.Seq)
		if err != nil {
			return nil, err
		}

		err = fn.buildURLs(urls, saved.Seq)
		if err != nil {
			return nil, err
		}

		functions[fn.Name] = fn
	}

	return functions, nil
}

// buildInvokeConfigs checks the saved FunctionEventInvokeConfigs of fn and
// puts them in it.
func (f *function) buildInvokeConfigs(saved []*invokeConfig, seq uint64) error {
	for _, ic := range saved {
		if ic == nil || ic.Qualifier == "" || ic.Seq > seq || f.InvokeConfigs[ic.Qualifier] != nil {
			return fmt.Errorf("function %q: an event invoke config is not valid or appears twice", f.Name)
		}

		if f.InvokeConfigs == nil {
			f.InvokeConfigs = map[string]*invokeConfig{}
		}

		f.InvokeConfigs[ic.Qualifier] = ic
	}

	return nil
}

// buildVersions checks the saved versions of fn and puts them in it.
func (f *function) buildVersions(saved []*version) error {
	for _, v := range saved {
		if v == nil || (v.Qualifier != latest && !isVersion(v.Qualifier)) || f.Versions[v.Qualifier] != nil {
			return fmt.Errorf("function %q: a version is not valid or appears twice", f.Name)
		}

		if v.Code != nil && v.Code.Blob == "" {
			return fmt.Errorf("function %q version %s: its package has no blob", f.Name, v.Qualifier)
		}

		if slices.ContainsFunc(v.Layers, func(ref layerRef) bool { return ref.ARN == "" || !ref.Code.valid() }) {
			return fmt.Errorf("function %q version %s: a layer is not valid", f.Name, v.Qualifier)
		}

		f.Versions[v.Qualifier] = v
	}

	if f.Versions[latest] == nil {
		return fmt.Errorf("function %q has no $LATEST", f.Name)
	}

	return nil
}

// buildURLs checks the saved function URLs of f and puts them in it.
func (f *function) buildURLs(saved []*urlConfig, seq uint64) error {
	for _, u := range saved {
		if u == nil || u.Qualifier == "" || u.ID == "" || u.Seq > seq || f.URLs[u.Qualifier] != nil {
			return fmt.Errorf("function %q: a function URL is not valid or appears twice", f.Name)
		}

		if f.URLs == nil {
			f.URLs = map[string]*urlConfig{}
		}

		f.URLs[u.Qualifier] = u
	}

	return nil
}
