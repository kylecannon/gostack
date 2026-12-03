package awsjson

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
)

// DecodeRawWithin is DecodeWithin for a body whose member pick names is not
// decoded: pick returns the member of the T being decoded, and the field the
// member's json is left in. The json is a view of body, with no copy, valid
// json and valid UTF-8 as the decoder read it; its types are not checked, and
// the caller reads it with Unmarshal when it needs them. A member that is
// absent or null leaves both the member and the field nil, and a member given
// twice keeps the last, as decoding does. A V that another member of the T
// holds is decoded as it always is.
//
// The decoding of the member's json is what a large member costs, so a caller
// that packs it from the json holds the body and one copy, and not a decoded
// one beside them.
func DecodeRawWithin[T, V any](
	body []byte, budget int64, hold protocol.DecodeHolder, pick func(*T) (*V, *[]byte),
) (*T, bool, *awserr.Error) {
	return decodeCharged(body, budget, hold, func(body []byte) (*T, bool, *awserr.Error) {
		return decodeRaw(body, pick)
	})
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

// decodeRaw is DecodeLenient with the member pick names left as json.
func decodeRaw[T, V any](body []byte, pick func(*T) (*V, *[]byte)) (*T, bool, *awserr.Error) {
	v := new(T)
	if len(bytes.TrimSpace(body)) == 0 {
		return v, false, nil
	}

	if unmarshalRaw(body, v, strict, nil, pick) == nil {
		return v, false, nil
	}

	v = new(T)
	if unmarshalRaw(body, v, lenient, lenientReaders, pick) != nil {
		return nil, true, errSerialization()
	}

	return v, true, nil
}

// rawDecoders keep the decoders unmarshalRaw reads a body with, whose buffer a
// new one allocates, as json.Unmarshal keeps its own.
var rawDecoders = sync.Pool{New: func() any { return jsontext.NewDecoder(bytes.NewBuffer(nil)) }}

// unmarshalRaw reads body into v with opts, which hold readers, if any, as
// their own unmarshalers, and leaves the member pick names as json. A
// *bytes.Buffer is read in place, so what the decoder returns for the member
// is a view of body.
func unmarshalRaw[T, V any](
	body []byte, v *T, opts json.Options, readers *json.Unmarshalers, pick func(*T) (*V, *[]byte),
) error {
	member, field := pick(v)

	capture := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, m *V) error {
		if m != member {
			return errors.ErrUnsupported
		}

		*field = nil

		raw, err := dec.ReadValue()
		if err != nil {
			return err //nolint:wrapcheck // an unmarshaler returns the decoder's error as is
		}

		if raw.Kind() != 'n' {
			*field = raw
		}

		return nil
	})

	if readers != nil {
		capture = json.JoinUnmarshalers(capture, readers)
	}

	dec, _ := rawDecoders.Get().(*jsontext.Decoder)
	dec.Reset(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true))

	defer func() {
		// The decoder keeps no view of the body while it waits.
		dec.Reset(bytes.NewBuffer(nil))
		rawDecoders.Put(dec)
	}()

	err := json.UnmarshalDecode(dec, v, opts, json.WithUnmarshalers(capture))
	if err != nil {
		return err //nolint:wrapcheck // decodeRaw answers it
	}

	// Unmarshal refuses what follows the value, and so does this.
	_, err = dec.ReadToken()
	if !errors.Is(err, io.EOF) {
		return errors.New("json: data after the top-level value")
	}

	return nil
}
