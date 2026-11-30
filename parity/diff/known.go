package main

import (
	"bytes"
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

// Known is one entry of known/<service>.yaml: a call, by ID, whose answers
// differ for a stated reason.
type Known struct {
	ID       string `json:"id"                 yaml:"id"`
	Reason   string `json:"reason"             yaml:"reason"`
	Document string `json:"document,omitempty" yaml:"document,omitempty"`
	Note     string `json:"note,omitempty"     yaml:"note,omitempty"`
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
		case e.Reason == reasonAWSDocumented && e.Document == "":
			return nil, fmt.Errorf("entry %s: reason %s needs a document", e.ID, e.Reason)
		case e.Reason != reasonAWSDocumented && e.Reason != reasonLocalStackCrash && e.Reason != reasonUnbuilt:
			return nil, fmt.Errorf("entry %s: reason %q is not %s, %s or %s",
				e.ID, e.Reason, reasonAWSDocumented, reasonLocalStackCrash, reasonUnbuilt)
		}
	}

	return entries, nil
}

// verdict sorts a run's differences against the known list. New holds the
// differences not listed; Stale the listed entries of cases that ran whose
// call no longer differs.
type verdict struct {
	New   []*Difference
	Known []*Difference
	Stale []*Known
}

func (v *verdict) failed() bool { return len(v.New) > 0 || len(v.Stale) > 0 }

func judge(diffs []Difference, known map[string]*Known, ran map[string]bool) *verdict {
	v := &verdict{}
	seen := map[string]bool{}

	for i := range diffs {
		d := &diffs[i]
		if k, ok := known[d.ID]; ok {
			d.Known = k
			seen[d.ID] = true
			v.Known = append(v.Known, d)

			continue
		}

		v.New = append(v.New, d)
	}

	for id, k := range known {
		caseName, _, _ := strings.Cut(id, "#")
		if ran[caseName] && !seen[id] {
			v.Stale = append(v.Stale, k)
		}
	}

	return v
}
