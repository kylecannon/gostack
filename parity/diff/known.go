package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The reasons a difference may be listed as known.
const (
	// reasonAWSDocumented: gostack follows AWS and LocalStack does not. The
	// entry names the document in Document.
	reasonAWSDocumented = "aws-documented"
	// reasonLocalStackCrash: LocalStack answers a crash (a 500) or a stuck
	// state, which gostack does not copy (docs/architecture.md, "Parity oracle").
	reasonLocalStackCrash = "localstack-crash"
	// reasonUnbuilt: gostack does not implement the operation or option yet.
	reasonUnbuilt = "unbuilt"
)

// pinHashLen is how many hex digits of the answer's hash a pin keeps.
const pinHashLen = 12

// Known is one entry of known/<service>.yaml: a call, by ID, whose answers
// differ for a stated reason. Op and A pin the entry to the call's operation
// and to side a's whole answer, so a regression on side a, or a call that
// moved to another position, is a new difference and not a known one.
type Known struct {
	ID       string `json:"id"                 yaml:"id"`
	Op       string `json:"op"                 yaml:"op"`
	A        string `json:"a"                  yaml:"a"`
	Reason   string `json:"reason"             yaml:"reason"`
	Document string `json:"document,omitempty" yaml:"document,omitempty"`
	Note     string `json:"note,omitempty"     yaml:"note,omitempty"`
}

// pinOf names an answer for a known entry: its outcome (ok or the error
// code) and a hash of the whole normalized answer, wire included.
func pinOf(a *Answer) string {
	if a == nil {
		return "none"
	}

	sum := sha256.Sum256([]byte(canonical(a)))

	return outcome(a) + " " + hex.EncodeToString(sum[:])[:pinHashLen]
}

// loadKnown reads the known differences of the services from dir. A service
// without a file has none.
func loadKnown(dir string, services []string) (map[string]*Known, error) {
	known := map[string]*Known{}

	for _, svc := range services {
		path := filepath.Join(dir, svc+".yaml")

		data, err := os.ReadFile(path) //nolint:gosec // the path is the harness's own flag
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("read known differences: %w", err)
		}

		entries, err := parseKnown(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}

		for _, e := range entries {
			if _, dup := known[e.ID]; dup {
				return nil, fmt.Errorf("%s: %s is listed twice", path, e.ID)
			}

			known[e.ID] = e
		}
	}

	return known, nil
}

// parseKnown decodes and checks one file's entries.
func parseKnown(data []byte) ([]*Known, error) {
	var entries []*Known

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	err := dec.Decode(&entries)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode: %w", err)
	}

	for _, e := range entries {
		switch {
		case e.ID == "" || !strings.Contains(e.ID, "#"):
			return nil, fmt.Errorf("entry %q: id must be <case>#<call>", e.ID)
		case e.Op == "" || e.A == "":
			return nil, fmt.Errorf("entry %s: op and a must pin the call (the report prints both)", e.ID)
		case e.Reason == reasonAWSDocumented && e.Document == "":
			return nil, fmt.Errorf("entry %s: reason %s needs a document", e.ID, e.Reason)
		case e.Reason != reasonAWSDocumented && e.Reason != reasonLocalStackCrash && e.Reason != reasonUnbuilt:
			return nil, fmt.Errorf("entry %s: reason %q is not %s, %s or %s",
				e.ID, e.Reason, reasonAWSDocumented, reasonLocalStackCrash, reasonUnbuilt)
		}
	}

	return entries, nil
}

// staleEntry is a known entry that covers nothing in a run, and why.
type staleEntry struct {
	*Known

	Why string `json:"why"`
}

// verdict sorts a run's differences against the known list. New holds the
// differences not listed, or listed with another operation or pin; Stale
// the listed entries of cases that ran that cover no difference.
type verdict struct {
	New   []*Difference
	Known []*Difference
	Stale []*staleEntry
}

func (v *verdict) failed() bool { return len(v.New) > 0 || len(v.Stale) > 0 }

func judge(diffs []Difference, known map[string]*Known, ran map[string]bool) *verdict {
	v := &verdict{}
	seen := map[string]string{}

	for i := range diffs {
		d := &diffs[i]

		k, ok := known[d.ID]
		switch {
		case ok && k.Op == d.Op && k.A == d.Pin:
			d.Known = k
			seen[d.ID] = ""
			v.Known = append(v.Known, d)

			continue
		case ok:
			d.Mismatch = k
			seen[d.ID] = fmt.Sprintf("the call is now %s with a %q, the entry pins %s with a %q", d.Op, d.Pin, k.Op, k.A)
		default:
		}

		v.New = append(v.New, d)
	}

	for id, k := range known {
		caseName, _, _ := strings.Cut(id, "#")
		why, matched := seen[id]

		switch {
		case !ran[caseName]:
		case !matched:
			v.Stale = append(v.Stale, &staleEntry{Known: k, Why: "no longer differs"})
		case why != "":
			v.Stale = append(v.Stale, &staleEntry{Known: k, Why: why})
		default:
		}
	}

	return v
}
