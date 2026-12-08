package asl

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// retryFault is the ValueError LocalStack raises building the first retrier
// of state with a field out of its bounds, or "". Unbounded retry fields
// would let a retry loop run without ever waiting. A number the parser
// refuses never gets here: retryParseFaults reports it first.
func retryFault(state map[string]any) string {
	retry, _ := state["Retry"].([]any)

	for _, r := range retry {
		retrier, _ := r.(map[string]any)

		for _, l := range retryLimits {
			n, ok := retrier[l.field].(float64)
			if ok && (n < l.min || n > l.max) {
				return fmt.Sprintf(l.message, pyNumber(n))
			}
		}

		if rate, ok := retrier["BackoffRate"].(float64); ok && rate < 1 {
			return "The value of BackoffRate MUST be greater than or equal to 1.0, got '" + pyFloat(rate) + "'."
		}
	}

	return ""
}

// retryParseFaults finds the INT fields of the retriers of definition whose
// number the lexer reads as a NUMBER: one with a sign, a fraction or an
// exponent. The parser refuses each, naming the token as written and where it
// starts. They come in the order of the text, as LocalStack lists them.
//
// Only the grammar's structure is walked: a machine's States, each state's
// Retry, Branches, ItemProcessor and Iterator, and each retrier's fields.
// Everything else, payload templates among it, is skipped unread.
func retryParseFaults(definition string) []string {
	// A retrier sits under a member named Retry, spelled as is or with an
	// escape.
	if !strings.Contains(definition, `"Retry"`) && !strings.Contains(definition, `\`) {
		return nil
	}

	s, _ := retryScans.Get().(*retryScan)
	s.src.Reset(definition)
	s.dec.Reset(&s.src, jsontext.AllowDuplicateNames(true))
	s.definition = definition

	s.machine()

	faults := s.faults

	// The pooled scan keeps its buffers, not the definition.
	s.src.Reset("")
	s.definition, s.faults = "", nil
	retryScans.Put(s)

	return faults
}

// retryScans keeps a retryScan's decoder, with the buffer it grew, from one
// scan to the next: building one costs more allocations than a small
// definition's whole walk.
var retryScans = sync.Pool{New: func() any { return new(retryScan) }}

// aslName is a member name retryScan tells apart.
type aslName int

const (
	nameOther aslName = iota
	nameStates
	nameRetry
	nameBranches
	// nameProcessor is ItemProcessor or the older Iterator.
	nameProcessor
	// nameInt is a retrier field LocalStack's grammar types as INT:
	// IntervalSeconds, MaxAttempts or MaxDelaySeconds.
	nameInt
)

// nameOf is the aslName of raw, a member name as the text spells it, quotes
// included. Only a name with an escape is decoded.
func nameOf(raw jsontext.Value) aslName {
	name := raw[1 : len(raw)-1]

	if bytes.IndexByte(name, '\\') >= 0 {
		unquoted, err := jsontext.AppendUnquote(nil, raw)
		if err != nil {
			return nameOther
		}

		name = unquoted
	}

	switch string(name) {
	case "States":
		return nameStates
	case "Retry":
		return nameRetry
	case fieldBranches:
		return nameBranches
	case fieldItemProcessor, fieldIterator:
		return nameProcessor
	case "IntervalSeconds", "MaxAttempts", "MaxDelaySeconds":
		return nameInt
	default:
		return nameOther
	}
}

// retryScan walks a definition's text for retryParseFaults. A read that fails
// leaves the decoder failing, which ends the walk with the faults so far.
type retryScan struct {
	src        strings.Reader
	dec        jsontext.Decoder
	definition string
	faults     []string
}

// object reads the object that comes next, calling member with each name for
// it to read or skip the value. Any other value is skipped.
func (s *retryScan) object(member func(aslName)) {
	if s.dec.PeekKind() != '{' {
		_ = s.dec.SkipValue()

		return
	}

	// The token was just peeked; a failure would show at the next peek.
	_, _ = s.dec.ReadToken()

	for {
		switch s.dec.PeekKind() {
		case '}':
			_, _ = s.dec.ReadToken()

			return
		case '"':
			raw, err := s.dec.ReadValue()
			if err != nil {
				return
			}

			member(nameOf(raw))
		default:
			return
		}
	}
}

// array reads the array that comes next, calling element to read each value.
// Any other value is skipped.
func (s *retryScan) array(element func()) {
	if s.dec.PeekKind() != '[' {
		_ = s.dec.SkipValue()

		return
	}

	// The token was just peeked; a failure would show at the next peek.
	_, _ = s.dec.ReadToken()

	for {
		switch s.dec.PeekKind() {
		case ']':
			_, _ = s.dec.ReadToken()

			return
		case 0:
			return
		default:
			element()
		}
	}
}

// machine reads a state machine body: the definition, a Parallel branch or a
// Map's processor.
func (s *retryScan) machine() {
	s.object(func(name aslName) {
		if name != nameStates {
			_ = s.dec.SkipValue()

			return
		}

		s.object(func(aslName) { s.state() })
	})
}

// state reads a state for its retriers and the machines it holds.
func (s *retryScan) state() {
	s.object(func(name aslName) {
		switch name {
		case nameRetry:
			s.array(s.retrier)
		case nameBranches:
			s.array(s.machine)
		case nameProcessor:
			s.machine()
		default:
			_ = s.dec.SkipValue()
		}
	})
}

// retrier reads a retrier, checking the number of each INT field.
func (s *retryScan) retrier() {
	s.object(func(name aslName) {
		if name != nameInt || s.dec.PeekKind() != '0' {
			_ = s.dec.SkipValue()

			return
		}

		raw, err := s.dec.ReadValue()
		if err != nil || !bytes.ContainsAny(raw, "-.eE") {
			return
		}

		s.faults = append(s.faults, numberFault(s.definition, string(raw), int(s.dec.InputOffset())))
	})
}

// numberFault is the parser's message for the number text that ends at offset
// of definition where an INT is expected. The column counts characters.
func numberFault(definition, text string, offset int) string {
	before := definition[:offset-len(text)]
	line := 1 + strings.Count(before, "\n")
	column := utf8.RuneCountInString(before[strings.LastIndex(before, "\n")+1:])

	return "line " + strconv.Itoa(line) + ":" + strconv.Itoa(column) + ", at " + text +
		", mismatched input '" + text + "' expecting INT"
}

// parserErrorMessage is the InvalidDefinition message of LocalStack's parser
// refusing faults: the one error as it is, several as the Python list that
// holds them.
func parserErrorMessage(faults []string) string {
	if len(faults) == 1 {
		return "ASLParserException " + faults[0]
	}

	quoted := make([]string, len(faults))
	for i, f := range faults {
		quoted[i] = `"` + f + `"`
	}

	return "ASLParserException [" + strings.Join(quoted, ", ") + "]"
}
