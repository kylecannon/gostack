package table

import (
	"errors"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

// Key size limits, in bytes of the value.
const (
	maxHashKeyBytes  = 2048
	maxRangeKeyBytes = 1024
)

// The messages DynamoDB Local answers for a key or item it refuses, as
// LocalStack's image returns them.
const (
	msgKeyCount         = "The number of conditions on the keys is invalid"
	msgKeyMissing       = "One of the required keys was not given a value"
	msgKeyNotScalar     = "Invalid attribute value type"
	msgKeyTypeMismatch  = "One or more parameter values were invalid: Type mismatch for key"
	msgIndexKeyMismatch = "One or more parameter values were invalid: Type mismatch for Index Key"
	msgKeyTooLong       = "Hash primary key values must be under 2048 bytes, " +
		"and range primary key values must be under 1024 bytes"
	msgItemTooLarge   = "Item size has exceeded the maximum allowed size"
	msgEmptyKeyPrefix = "One or more parameter values are not valid. "
	msgEmptyIndexKey  = "A value specified for a secondary index key is not supported. "
)

// KeyTypeMismatch returns the message of CheckKey's or CheckItem's refusal of
// a table or index key value whose type is not the key attribute's, which a
// transaction reports as one action's cancellation reason rather than
// refusing the request, or "" when err is another error.
func KeyTypeMismatch(err error) string {
	var e *awserr.Error
	if errors.As(err, &e) && (e.Message == msgKeyTypeMismatch || e.Message == msgIndexKeyMismatch) {
		return e.Message
	}

	return ""
}

// CheckKey checks that key names exactly the table's key attributes, each with
// a value of its type, as GetItem and DeleteItem take it. The values must have
// passed value.Validate.
func (t *Table) CheckKey(key value.Item) error {
	want := 1
	if t.key.HasRange() {
		want = 2
	}

	if len(key) != want {
		return value.Invalid(msgKeyCount)
	}

	for _, attr := range t.keyAttributes() {
		v, ok := key[attr.Name]
		if !ok {
			return value.Invalid(msgKeyMissing)
		}

		if t := value.Type(&v); t != value.TypeS && t != value.TypeN && t != value.TypeB {
			return value.Invalid(msgKeyNotScalar)
		}
	}

	return t.checkKeyValues(key)
}

// CheckItem checks a whole item before it is stored: every key attribute of
// the table present with its type and a value DynamoDB accepts, every index key
// attribute it carries of the index's type and not empty, and the item's size.
// The values must have passed value.Validate. It reads the published index
// list and takes no lock, so it is safe with or without the table's lock held
// while UpdateTable adds and drops indexes.
func (t *Table) CheckItem(item value.Item) error {
	err := t.checkStored(item)
	if err != nil {
		return err
	}

	for _, idx := range t.indexList() {
		err := checkIndexKey(&idx.spec, item)
		if err != nil {
			return err
		}
	}

	return nil
}

// checkStored is what every stored item meets: the table's key attributes
// present with values DynamoDB accepts, and the item's size. A restore meets
// the same in checkLoaded, which reads the keys from the packed item. It
// leaves out the index keys, since an index added over stored items leaves out
// the ones its key does not fit (indexed) and keeps them in the table.
func (t *Table) checkStored(item value.Item) error {
	return t.checkStoredSize(item, value.ItemSize(item))
}

// checkStoredSize is checkStored for an item of size bytes, which item need
// not hold whole.
func (t *Table) checkStoredSize(item value.Item, size int) error {
	for _, attr := range t.keyAttributes() {
		if _, ok := item[attr.Name]; !ok {
			return value.Invalid(msgKeyMissing)
		}
	}

	err := t.checkKeyValues(item)
	if err != nil {
		return err
	}

	if size > value.MaxItemSize {
		return value.Invalid(msgItemTooLarge)
	}

	return nil
}

// CheckPacked is CheckItem for an item given packed, which ValidateItem has
// accepted: it reads the key attributes of the table and of its indexes from
// the item in place, checks them as CheckItem does, and returns them as an
// item of their own. That item is what WritePackedKeys takes, and it holds no
// byte of p.
func (t *Table) CheckPacked(p value.Packed) (value.Item, error) {
	list := t.indexList()
	names := keyNames(t.key, specsOf(list))

	keys := p.Attrs(names)

	err := t.checkStoredSize(keys, p.Size())
	if err != nil {
		return nil, err
	}

	for _, idx := range list {
		err := checkIndexKey(&idx.spec, keys)
		if err != nil {
			return nil, err
		}
	}

	return cloneItem(keys), nil
}

// cloneItem is item with strings and bytes of their own, for one whose
// strings are views of a packed item that it must not pin.
func cloneItem(item value.Item) value.Item {
	out := make(value.Item, len(item))

	for name, v := range item {
		out[strings.Clone(name)] = cloneAttribute(v)
	}

	return out
}

// cloneAttribute is v, a key attribute, a string, number or binary, with
// bytes of its own.
func cloneAttribute(v api.AttributeValue) api.AttributeValue {
	var out api.AttributeValue

	if v.S != nil {
		out.S = new(strings.Clone(*v.S))
	}

	if v.N != nil {
		out.N = new(strings.Clone(*v.N))
	}

	if v.B != nil {
		out.B = slices.Clone(v.B)
	}

	return out
}

func (t *Table) keyAttributes() []KeyAttribute {
	if t.key.HasRange() {
		return []KeyAttribute{t.key.Hash, t.key.Range}
	}

	return []KeyAttribute{t.key.Hash}
}

// checkKeyValues checks the type, emptiness and length of each key value in
// item, all of which are present.
func (t *Table) checkKeyValues(item value.Item) error {
	for i, attr := range t.keyAttributes() {
		v := item[attr.Name]
		if value.Type(&v) != attr.Type {
			return value.Invalid(msgKeyTypeMismatch)
		}

		if msg := EmptyKeyMessage(nil, attr.Name, &v); msg != "" {
			return value.Invalid(msg)
		}

		limit := maxHashKeyBytes
		if i == 1 {
			limit = maxRangeKeyBytes
		}

		if value.Size(&v) > limit {
			return value.Invalid(msgKeyTooLong)
		}
	}

	return nil
}

// checkIndexKey checks the index key attributes item carries: an item without
// them is simply not in the index.
func checkIndexKey(spec *IndexSpec, item value.Item) error {
	for _, attr := range []KeyAttribute{spec.Key.Hash, spec.Key.Range} {
		v, ok := item[attr.Name]
		if attr.Name == "" || !ok {
			continue
		}

		if value.Type(&v) != attr.Type {
			return value.Invalid(msgIndexKeyMismatch)
		}

		if msg := EmptyKeyMessage(spec, attr.Name, &v); msg != "" {
			return value.Invalid(msg)
		}
	}

	return nil
}

// indexed reports whether item is in the index spec: it carries each of the
// index's key attributes, of the attribute's type and not an empty string or
// binary. A write never stores an item the index's key does not fit
// (checkIndexKey), but an index added over stored items, as UpdateTable adds
// one, leaves such an item out and keeps it in the table, as a backfill on
// DynamoDB does; a restore leaves it out again. This is the one test of
// membership, so storing, removing, backfilling and loading agree.
func indexed(spec *IndexSpec, item value.Item) bool {
	for _, attr := range []KeyAttribute{spec.Key.Hash, spec.Key.Range} {
		if attr.Name == "" {
			continue
		}

		v, ok := item[attr.Name]
		if !ok || value.Type(&v) != attr.Type || emptyKind(&v) != "" {
			return false
		}
	}

	return true
}

// EmptyKeyMessage is DynamoDB Local's message for v, the value of key
// attribute attr, when it is an empty string or binary: for an attribute of
// the table (spec nil), or of the index spec. It returns "" for any other
// value. A write, a key condition and an exclusive start key all refuse an
// empty key value with it.
func EmptyKeyMessage(spec *IndexSpec, attr string, v *api.AttributeValue) string {
	empty := emptyKind(v)
	if empty == "" {
		return ""
	}

	const refused = "The AttributeValue for a key attribute cannot contain an empty "

	if spec == nil {
		return msgEmptyKeyPrefix + refused + empty + " value. Key: " + attr
	}

	return msgEmptyKeyPrefix + msgEmptyIndexKey + refused + empty + " value. IndexName: " + spec.Name +
		", IndexKey: " + attr
}

// emptyKind names the kind of an empty string or binary key value, or returns
// "" for a value that is not empty.
func emptyKind(v *api.AttributeValue) string {
	switch {
	case v.S != nil && *v.S == "":
		return "string"
	case v.B != nil && len(v.B) == 0:
		return "binary"
	default:
		return ""
	}
}
