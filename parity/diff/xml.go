package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

// The query protocol (SNS) answers in XML. xmlTree turns such a body into the
// same plain data a JSON body decodes to, so the wire comparison, the
// normalization rules and the known entries read both alike.
//
// An element with child elements becomes an object of its children by local
// name; a name that repeats becomes a list in document order. An element with
// text only becomes its text, an empty one "". An attribute becomes a member
// "@<name>", so a root's xmlns is compared; text beside child elements, if
// any, is "#text". Whitespace between elements is not compared. A map the
// query protocol writes as <entry><key/><value/></entry> elements becomes an
// object keyed by each key, as the SDK decodes it: the protocol documents no
// order for a map. The XML declaration and comments are not compared.

// xmlEntry, xmlKey and xmlValue are the query protocol's map elements.
const (
	xmlEntry = "entry"
	xmlKey   = "key"
	xmlValue = "value"
	xmlText  = "#text"
)

var errXMLBody = errors.New("XML body")

// xmlTree decodes an XML document into a tree: an object holding its root
// element by name.
func xmlTree(body []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: no root element", errXMLBody)
		}

		if err != nil {
			return nil, fmt.Errorf("%w: %w", errXMLBody, err)
		}

		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		root, err := xmlElement(dec, start)
		if err != nil {
			return nil, err
		}

		return map[string]any{start.Name.Local: root}, nil
	}
}

// xmlElement reads the rest of the element start opened.
func xmlElement(dec *xml.Decoder, start xml.StartElement) (any, error) {
	var (
		children = map[string]any{}
		order    []string
		text     strings.Builder
	)

	for _, a := range start.Attr {
		name := a.Name.Local
		if a.Name.Space != "" {
			name = a.Name.Space + ":" + name
		}

		children["@"+name] = a.Value
	}

	attrs := len(children)

	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: in <%s>: %w", errXMLBody, start.Name.Local, err)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			child, err := xmlElement(dec, t)
			if err != nil {
				return nil, err
			}

			order = addChild(children, order, t.Name.Local, child)
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			return xmlValueOf(children, order, attrs, text.String()), nil
		default:
		}
	}
}

// addChild adds a child element under its name, turning a repeated name into
// a list. order records the child names in their first appearance.
func addChild(children map[string]any, order []string, name string, child any) []string {
	prev, seen := children[name]

	switch {
	case !seen:
		children[name] = child

		return append(order, name)
	case isRepeated(prev):
		children[name] = append(prev.(repeated), child) //nolint:forcetypeassert // isRepeated checked it
	default:
		children[name] = repeated{prev, child}
	}

	return order
}

// repeated is the list a repeated child name builds while its element is
// read; xmlValueOf turns it into a plain list.
type repeated []any

func isRepeated(v any) bool {
	_, ok := v.(repeated)

	return ok
}

// xmlValueOf is the tree of an element read whole: its text when it has no
// child elements and no attributes, else the object of its children.
func xmlValueOf(children map[string]any, order []string, attrs int, text string) any {
	if len(order) == 0 && attrs == 0 {
		return text
	}

	for _, name := range order {
		if r, ok := children[name].(repeated); ok {
			children[name] = []any(r)
		}
	}

	if strings.TrimSpace(text) != "" {
		children[xmlText] = text
	}

	if m, ok := entryMap(children, order, attrs); ok {
		return m
	}

	return children
}

// entryMap folds an element whose only children are <entry> elements, each
// one <key> and one <value>, into an object keyed by the keys. ok is false
// for any other element, or for a key that repeats.
func entryMap(children map[string]any, order []string, attrs int) (map[string]any, bool) {
	if attrs != 0 || len(order) != 1 || order[0] != xmlEntry {
		return nil, false
	}

	entries, isList := children[xmlEntry].([]any)
	if !isList {
		entries = []any{children[xmlEntry]}
	}

	out := make(map[string]any, len(entries))

	for _, e := range entries {
		m, isMap := e.(map[string]any)
		if !isMap || len(m) != 2 {
			return nil, false
		}

		k, isKey := m[xmlKey].(string)
		v, hasValue := m[xmlValue]

		if _, dup := out[k]; !isKey || !hasValue || dup {
			return nil, false
		}

		out[k] = v
	}

	return out, true
}
