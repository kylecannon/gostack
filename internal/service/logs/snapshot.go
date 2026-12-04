package logs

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
// map is written in key order, so the same state gives the same bytes. No
// string in the state is invalid UTF-8, since the json codec refuses a request
// that holds one; were one there, it would be written with each bad byte as
// U+FFFD rather than fail the snapshot.
var snapshotOptions = json.JoinOptions(
	json.Deterministic(true),
	jsontext.AllowInvalidUTF8(true),
)

var errSnapshot = errors.New("logs snapshot")

type snapshotFile struct {
	Version int          `json:"v"`
	Data    snapshotData `json:"data"`
}

type snapshotData struct {
	States []stateData `json:"states"`
}

// stateData is one account and region: its groups by name.
type stateData struct {
	Account string      `json:"account"`
	Region  string      `json:"region"`
	Groups  []groupData `json:"groups"`
}

// groupData is a group with its streams by name. NextSeq is the Seq its next
// event takes, above every Seq it holds.
type groupData struct {
	Name      string            `json:"name"`
	Created   int64             `json:"created"`
	Retention *int32            `json:"retention,omitempty"`
	KMSKeyID  *string           `json:"kmsKeyId,omitempty"`
	Class     string            `json:"class"`
	Tags      map[string]string `json:"tags,omitempty"`
	NextSeq   uint64            `json:"nextSeq"`
	Streams   []streamData      `json:"streams"`
}

// streamData is a stream with its events in (Timestamp, Seq) order. Its stored
// bytes are not written: they are the length of its messages.
type streamData struct {
	Name          string  `json:"name"`
	Created       int64   `json:"created"`
	Uploads       int64   `json:"uploads"`
	LastIngestion int64   `json:"lastIngestion"`
	Events        []event `json:"events"`
}

// Snapshot writes the state of every account and region to w as json. It
// implements persist.Snapshotter. Each State is copied under its locks, then
// encoded with no lock held: the event slices it keeps are never written once
// read.
func (p *Provider) Snapshot(w io.Writer) error {
	file := snapshotFile{Version: snapshotVersion, Data: snapshotData{States: []stateData{}}}

	p.states.Range(func(account, region string, s *State) bool {
		if saved := s.save(account, region); len(saved.Groups) > 0 {
			file.Data.States = append(file.Data.States, saved)
		}

		return true
	})

	slices.SortFunc(file.Data.States, func(a, b stateData) int {
		return cmp.Or(strings.Compare(a.Account, b.Account), strings.Compare(a.Region, b.Region))
	})

	err := json.MarshalEncode(jsontext.NewEncoder(w, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return fmt.Errorf("write logs snapshot: %w", err)
	}

	return nil
}

// save copies one State.
func (s *State) save(account, region string) stateData {
	s.mu.RLock()
	defer s.mu.RUnlock()

	saved := stateData{Account: account, Region: region, Groups: make([]groupData, 0, len(s.groups))}

	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		g := s.groups[name]
		one := groupData{
			Name: g.name, Created: g.created, Retention: g.retention, KMSKeyID: g.kmsKeyID, Class: g.class,
			Tags: maps.Clone(g.tags), Streams: make([]streamData, 0, len(g.streams)),
		}

		for _, streamName := range slices.Sorted(maps.Keys(g.streams)) {
			one.Streams = append(one.Streams, g.streams[streamName].save())
		}

		// Read after the streams: a put that ran meanwhile took its Seq before
		// it stored its events, so NextSeq stays above every Seq saved.
		one.NextSeq = g.nextSeq.Load()
		saved.Groups = append(saved.Groups, one)
	}

	return saved
}

// save copies one stream under its lock.
func (s *stream) save() streamData {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return streamData{
		Name: s.name, Created: s.created, Uploads: s.uploads, LastIngestion: s.lastIngestion,
		Events: slices.Clip(s.events),
	}
}

// Restore replaces the state of every account and region with what r holds. It
// implements persist.Snapshotter. The snapshot is read and checked whole before
// anything changes; one that is not valid leaves Logs empty.
func (p *Provider) Restore(r io.Reader) error {
	built, err := readSnapshot(r)

	p.states.Reset("", "")

	if err != nil {
		return err
	}

	for i := range built {
		p.states.Get(built[i].account, built[i].region).replace(built[i].groups)
	}

	return nil
}

// replace puts groups in place of the State's own.
func (s *State) replace(groups map[string]*group) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.groups = groups
}

// builtState is a State read from a snapshot, before it is put in place.
type builtState struct {
	account, region string
	groups          map[string]*group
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

		groups, err := buildGroups(saved.Groups)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		built = append(built, builtState{account: saved.Account, region: saved.Region, groups: groups})
	}

	return built, nil
}

// buildGroups checks the saved groups of one State and builds them.
func buildGroups(saved []groupData) (map[string]*group, error) {
	groups := make(map[string]*group, len(saved))

	for i := range saved {
		data := &saved[i]

		if data.Name == "" || groups[data.Name] != nil {
			return nil, fmt.Errorf("group %q has no name or appears twice", data.Name)
		}

		g := &group{
			name: data.Name, created: data.Created, retention: data.Retention, kmsKeyID: data.KMSKeyID,
			class: cmp.Or(data.Class, classStandard), tags: data.Tags, streams: make(map[string]*stream, len(data.Streams)),
		}
		g.nextSeq.Store(data.NextSeq)

		seen := map[uint64]bool{}

		for j := range data.Streams {
			st, err := buildStream(&data.Streams[j], data.NextSeq, seen)
			if err != nil {
				return nil, fmt.Errorf("group %q: %w", data.Name, err)
			}

			if g.streams[st.name] != nil {
				return nil, fmt.Errorf("group %q: stream %q appears twice", data.Name, st.name)
			}

			g.streams[st.name] = st
		}

		groups[g.name] = g
	}

	return groups, nil
}

// buildStream checks one saved stream: its events in (Timestamp, Seq) order,
// each Seq below the group's next and used once in the group.
func buildStream(data *streamData, nextSeq uint64, seen map[uint64]bool) (*stream, error) {
	if data.Name == "" {
		return nil, errors.New("a stream has no name")
	}

	st := &stream{
		name: data.Name, created: data.Created, uploads: data.Uploads, lastIngestion: data.LastIngestion,
		events: data.Events,
	}

	var bytes int64

	for i := range data.Events {
		e := &data.Events[i]

		switch {
		case e.Seq >= nextSeq || seen[e.Seq]:
			return nil, fmt.Errorf("stream %q: event %d is numbered %d twice or past the group's next", data.Name, i, e.Seq)
		case i > 0 && !data.Events[i-1].before(e.Timestamp, e.Seq):
			return nil, fmt.Errorf("stream %q: event %d is out of order", data.Name, i)
		}

		seen[e.Seq] = true
		bytes += int64(len(e.Message))
	}

	st.storedBytes.Store(bytes)

	return st, nil
}

// SnapshotVersion implements persist.Versioned: Load leaves a file of a later
// version where it is, and never gives it to Restore.
func (*Provider) SnapshotVersion() int {
	return snapshotVersion
}
