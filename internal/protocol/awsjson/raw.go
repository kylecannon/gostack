package awsjson

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
)

// RawMember is a member of a request that its reader leaves as json: a field
// of this type, in a struct the reader decodes in place of the input, takes the
// member's json in place of the input's own field, by Go's rule that the field
// nearer the top wins (DecodeRawWithin).
type RawMember struct {
	// JSON is the member's json, a view of the body with no copy, valid json
	// and valid UTF-8 as the decoder read it; its types are not checked. It is
	// nil for a member that is absent or null.
	JSON []byte
	// repeated marks a member given twice, both times not null, which
	// decoding the whole body would merge.
	repeated bool
}

// UnmarshalJSONFrom takes the member's json as the decoder has it. The body
// is decoded from a []byte, so the value is a view of it.
func (r *RawMember) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err //nolint:wrapcheck // an unmarshaler returns the decoder's error as is
	}

	if raw.Kind() == 'n' {
		// A null sets the member to nil, and a later one starts afresh.
		r.JSON, r.repeated = nil, false

		return nil
	}

	if r.JSON != nil {
		r.repeated = true
	}

	r.JSON = raw

	return nil
}

// DecodeRawWithin is DecodeWithin for an input T with one member left as
// json: the body is decoded into a W, a struct that embeds T and holds a
// RawMember of the same json name, and split returns the T, the RawMember and
// the field of T the member's json goes to. The member of T stays nil.
//
// A body that gives the member twice, both times not null, is decoded whole
// as DecodeWithin decodes it, since decoding merges the two, and the field is
// left nil: the input is then the decoded one.
//
// The decoding of the member's json is what a large member costs, so a caller
// that packs it from the json holds the body and one copy, and not a decoded
// one beside them.
func DecodeRawWithin[T, W any](
	body []byte, budget int64, hold protocol.DecodeHolder, split func(*W) (*T, *RawMember, *[]byte),
) (*T, bool, *awserr.Error) {
	return decodeCharged(body, budget, hold, func(body []byte) (*T, bool, *awserr.Error) {
		return decodeRaw(body, split)
	})
}

// decodeRaw is DecodeLenient with the member split names left as json.
func decodeRaw[T, W any](body []byte, split func(*W) (*T, *RawMember, *[]byte)) (*T, bool, *awserr.Error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return new(T), false, nil
	}

	usedLenient := false

	w := new(W)
	if json.Unmarshal(body, w, strict) != nil {
		// What the strict pass set is dropped: it can have stopped part way.
		usedLenient = true
		w = new(W)

		if json.Unmarshal(body, w, lenient) != nil {
			return nil, true, errSerialization()
		}
	}

	in, member, field := split(w)
	if member.repeated {
		return DecodeLenient[T](body)
	}

	*field = member.JSON

	return in, usedLenient, nil
}

// DecodeMember reads the json of a member DecodeRawWithin left, into a V, as
// decoding the whole body would have: the strict reading, then the lenient. An
// error is the one a body that does not decode gives.
func DecodeMember[V any](raw []byte) (V, *awserr.Error) {
	var v V

	err := Unmarshal(raw, &v)
	if err != nil {
		var zero V

		return zero, errSerialization()
	}

	return v, nil
}

// errSerialization is the answer to a body that does not decode.
func errSerialization() *awserr.Error {
	return &awserr.Error{
		Code:       codeSerialization,
		Message:    "Start of structure or map found where not expected.",
		StatusCode: http.StatusBadRequest,
		Fault:      awserr.FaultSender,
	}
}
