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
// any, is "#text", and such an element stays an object. Whitespace between
// elements is not compared. A list the query protocol writes as a wrapper of
// <member> elements becomes a list of them, as the SDK decodes it, so a path
// below <Op>Response.<Op>Result is the decoded answer's path; an empty
// wrapper becomes an empty list where the decoded answer holds one
// (emptyLists), since XML alone cannot tell it from an empty string. A map
// written as <entry><key/><value/></entry> elements becomes an object keyed
// by each key, as the SDK decodes it: the protocol documents no order for a
// map. The XML declaration and comments are not compared; anything else after
// the root element is a malformed body.

// xmlEntry, xmlKey and xmlValue are the query protocol's map elements, and
// xmlMember its list element.
const (
	xmlEntry  = "entry"
	xmlKey    = "key"
	xmlValue  = "value"
	xmlMember = "member"
	xmlText   = "#text"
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

		if text, isText := tok.(xml.CharData); isText && len(bytes.TrimSpace(text)) != 0 {
			return nil, fmt.Errorf("%w: text before the root element", errXMLBody)
		}

		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		root, err := xmlElement(dec, start)
		if err != nil {
			return nil, err
		}

		err = xmlEnd(dec)
		if err != nil {
			return nil, err
		}

		return map[string]any{start.Name.Local: root}, nil
	}
}

// xmlEnd reads what follows the root element: whitespace, comments and
// processing instructions only, up to the end of the body.
func xmlEnd(dec *xml.Decoder) error {
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("%w: after the root element: %w", errXMLBody, err)
		}

		switch t := tok.(type) {
		case xml.Comment, xml.ProcInst:
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return fmt.Errorf("%w: text after the root element", errXMLBody)
			}
		default:
			return fmt.Errorf("%w: content after the root element", errXMLBody)
		}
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

	// A child is a list of its elements only when its name repeated: a single
	// <member> whose value is itself a list is one element holding a list.
	multi := map[string]bool{}

	for _, name := range order {
		if r, ok := children[name].(repeated); ok {
			children[name] = []any(r)
			multi[name] = true
		}
	}

	if strings.TrimSpace(text) != "" {
		children[xmlText] = text

		return children
	}

	if attrs == 0 && len(order) == 1 && order[0] == xmlMember {
		return elements(children, multi, xmlMember)
	}

	if m, ok := entryMap(children, order, attrs, multi); ok {
		return m
	}

	return children
}

// elements is the list of the elements children holds under name: the list
// its name built when it repeated (multi), or its one element.
func elements(children map[string]any, multi map[string]bool, name string) []any {
	if multi[name] {
		list, _ := children[name].([]any)

		return list
	}

	return []any{children[name]}
}

// emptyLists gives each empty element under resultPath(op) the empty list the
// SDK decoded it to. XML alone cannot tell an empty list wrapper (<Topics/>)
// from an empty string; the decoded answer can, so such an element compares
// as [] at the path its members would have. A result element is matched to
// its decoded member by the rules' wire names (<phoneNumbers> is
// PhoneNumbers), and an element below it by its own name. A body that is not
// a query protocol result, such as a JSON body, is left as it is.
func emptyLists(sr *serviceRules, op string, body map[string]any, decoded any) {
	result, ok := lookup(body, resultPath(op))
	if !ok {
		return
	}

	shapeEmpty(result, decoded, func(element string) string { return sr.decodedName(op, element) })
}

// shapeEmpty shapes the empty elements of wire after decoded. name maps an
// element of wire to its decoded member; below the top it is the element's
// own name.
func shapeEmpty(wire, decoded any, name func(string) string) {
	switch w := wire.(type) {
	case map[string]any:
		d, ok := decoded.(map[string]any)
		if !ok {
			return
		}

		for element, child := range w {
			dc := d[name(element)]
			text, isText := child.(string)

			if list, isList := dc.([]any); isList && len(list) == 0 && isText && strings.TrimSpace(text) == "" {
				w[element] = []any{}

				continue
			}

			shapeEmpty(child, dc, ownName)
		}
	case []any:
		d, ok := decoded.([]any)
		if !ok {
			return
		}

		for i := range min(len(w), len(d)) {
			shapeEmpty(w[i], d[i], name)
		}
	default:
	}
}

// ownName names a decoded member by its element's own name.
func ownName(element string) string { return element }

// entryMap folds an element whose only children are <entry> elements, each
// one <key> and one <value>, into an object keyed by the keys. ok is false
// for any other element, or for a key that repeats. The caller has already
// kept an element that holds text beside its children as an object.
func entryMap(children map[string]any, order []string, attrs int, multi map[string]bool) (map[string]any, bool) {
	if attrs != 0 || len(order) != 1 || order[0] != xmlEntry {
		return nil, false
	}

	entries := elements(children, multi, xmlEntry)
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
