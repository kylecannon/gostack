package stepfunctions

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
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

var errSnapshot = errors.New("stepfunctions snapshot")

type snapshotFile struct {
	Version int          `json:"v"`
	Data    snapshotData `json:"data"`
}

type snapshotData struct {
	States []stateData `json:"states"`
}

// stateData is one account and region: its machines, versions and aliases,
// each in ARN order.
type stateData struct {
	Account  string     `json:"account"`
	Region   string     `json:"region"`
	Machines []*machine `json:"machines"`
	Versions []*version `json:"versions"`
	Aliases  []*alias   `json:"aliases"`
	// Activities are in the order they were created, which ListActivities
	// keeps.
	Activities []*activity `json:"activities,omitzero"`
}

// Snapshot writes the state of every account and region to w as json. It
// implements persist.Snapshotter. Each State is copied under its lock, then
// encoded with no lock held.
func (p *Provider) Snapshot(w io.Writer) error {
	file := snapshotFile{Version: snapshotVersion, Data: snapshotData{States: []stateData{}}}

	p.states.Range(func(account, region string, s *State) bool {
		saved := s.save(account, region)
		if len(saved.Machines)+len(saved.Versions)+len(saved.Aliases)+len(saved.Activities) > 0 {
			file.Data.States = append(file.Data.States, saved)
		}

		return true
	})

	slices.SortFunc(file.Data.States, func(a, b stateData) int {
		return cmp.Or(strings.Compare(a.Account, b.Account), strings.Compare(a.Region, b.Region))
	})

	err := json.MarshalEncode(jsontext.NewEncoder(w, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return fmt.Errorf("write stepfunctions snapshot: %w", err)
	}

	return nil
}

// save copies one State.
func (s *State) save(account, region string) stateData {
	s.mu.Lock()
	defer s.mu.Unlock()

	saved := stateData{
		Account: account, Region: region, Machines: make([]*machine, 0, len(s.machines)),
		Versions: make([]*version, 0, len(s.versions)), Aliases: make([]*alias, 0, len(s.aliases)),
	}

	for _, arn := range slices.Sorted(maps.Keys(s.machines)) {
		m := *s.machines[arn]
		m.body = m.clone()
		m.Tags = slices.Clone(m.Tags)
		m.Published = maps.Clone(m.Published)
		saved.Machines = append(saved.Machines, &m)
	}

	for _, arn := range slices.Sorted(maps.Keys(s.versions)) {
		v := *s.versions[arn]
		v.body = v.clone()
		saved.Versions = append(saved.Versions, &v)
	}

	for _, arn := range slices.Sorted(maps.Keys(s.aliases)) {
		a := *s.aliases[arn]
		a.Routing = slices.Clone(a.Routing)
		saved.Aliases = append(saved.Aliases, &a)
	}

	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	for _, arn := range s.activityOrder {
		a := s.activities[arn]
		saved.Activities = append(saved.Activities, &activity{ARN: a.ARN, Name: a.Name, Created: a.Created})
	}

	return saved
}

// clone is b with nothing shared with it that can change: its references
// are shared, as they are read once and never written after.
func (b *body) clone() body {
	c := *b
	c.Logging.Destinations = slices.Clone(b.Logging.Destinations)

	if b.Tracing != nil {
		c.Tracing = new(*b.Tracing)
	}

	if b.Encryption != nil {
		e := *b.Encryption
		c.Encryption = &e
	}

	return c
}

// Restore replaces the state of every account and region with what r holds. It
// implements persist.Snapshotter. The snapshot is read and checked whole before
// anything changes; one that is not valid leaves Step Functions empty. A bad
// alias is not a bad snapshot: buildState leaves it out and keeps the rest.
func (p *Provider) Restore(r io.Reader) error {
	built, err := readSnapshot(r)

	// Reset stops the runs and signals the pollers of every activity it drops;
	// a poller of an ARN the snapshot holds waits on the restored activity.
	p.states.Reset("", "")

	if err != nil {
		return err
	}

	for _, b := range built {
		s := p.states.Get(b.account, b.region)

		s.mu.Lock()
		s.machines, s.versions, s.aliases = b.state.machines, b.state.versions, b.state.aliases
		s.mu.Unlock()

		s.taskMu.Lock()
		s.activities, s.activityOrder = b.state.activities, b.state.activityOrder
		s.taskMu.Unlock()
	}

	return nil
}

// builtState is a State read from a snapshot, before it is put in place.
type builtState struct {
	account, region string
	state           *State
}

// readSnapshot decodes a snapshot and checks it, and builds the States it holds.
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
		if places[place] {
			return nil, fmt.Errorf("%w: account %q region %q appears twice", errSnapshot, saved.Account, saved.Region)
		}

		places[place] = true

		s, err := buildState(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		built = append(built, builtState{account: saved.Account, region: saved.Region, state: s})
	}

	return built, nil
}

// buildState checks the saved machines and versions of one State and builds
// it: every ARN used once, every version of a machine there is, and every
// published version a version there is. An alias that does not route to
// versions of its own machine is left out.
func buildState(saved *stateData) (*State, error) {
	s := newState(saved.Account, saved.Region)
	place := call{account: saved.Account, region: saved.Region}
	// One allocation holds the references of every machine and version.
	refs := make([]references, len(saved.Machines)+len(saved.Versions))

	for _, m := range saved.Machines {
		if m == nil || m.Name == "" || m.ARN != place.machineARN(m.Name) || s.machines[m.ARN] != nil {
			return nil, errors.New("a state machine has no name, an ARN not its name's, or appears twice")
		}

		m.refs, refs = &refs[0], refs[1:]
		s.machines[m.ARN] = m
	}

	for _, v := range saved.Versions {
		if v == nil || v.ARN == "" || s.versions[v.ARN] != nil || s.machines[v.MachineARN] == nil {
			return nil, errors.New("a version has no ARN, appears twice or has no state machine")
		}

		if m := s.machines[v.MachineARN]; v.Number < 1 || v.Number > m.LastVersion {
			return nil, fmt.Errorf("version %q is numbered past its state machine's last", v.ARN)
		}

		v.refs, refs = &refs[0], refs[1:]
		s.versions[v.ARN] = v
	}

	for _, m := range s.machines {
		for _, arn := range m.Published {
			if v := s.versions[arn]; v == nil || v.MachineARN != m.ARN {
				return nil, fmt.Errorf("state machine %q names a version %q that is not its own", m.ARN, arn)
			}
		}
	}

	for _, a := range saved.Aliases {
		if s.restorable(a) {
			s.aliases[a.ARN] = a
		}
	}

	for _, a := range saved.Activities {
		if a == nil || !activityARNPattern.MatchString(a.ARN) || s.activities[a.ARN] != nil ||
			!strings.HasSuffix(a.ARN, ":activity:"+a.Name) {
			return nil, errors.New("an activity has an ARN not its name's, or appears twice")
		}

		a.wake = make(chan struct{})
		s.activities[a.ARN] = a
		s.activityOrder = append(s.activityOrder, a.ARN)
	}

	return s, nil
}

// restorable reports whether a saved alias can be put back: it has an ARN not
// used yet, its machine is there, and it routes to one or two versions of that
// machine. One that cannot is left out rather than failing the snapshot. An
// earlier build stored an alias routing to another machine's version, so a
// snapshot can hold one.
func (s *State) restorable(a *alias) bool {
	if a == nil || a.ARN == "" || s.aliases[a.ARN] != nil || s.machines[a.MachineARN] == nil ||
		len(a.Routing) < 1 || len(a.Routing) > maxRoutes {
		return false
	}

	for _, r := range a.Routing {
		if v := s.versions[r.VersionARN]; v == nil || v.MachineARN != a.MachineARN {
			return false
		}
	}

	return true
}

// SnapshotVersion implements persist.Versioned: Load leaves a file of a later
// version where it is, and never gives it to Restore.
func (*Provider) SnapshotVersion() int {
	return snapshotVersion
}
