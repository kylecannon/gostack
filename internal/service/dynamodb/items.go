package dynamodb

import (
	"context"
	"fmt"
	"sync"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/kylecannon/gostack/internal/service/dynamodb/expression"
	"github.com/kylecannon/gostack/internal/service/dynamodb/table"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

const (
	msgNullItem        = "Item to put in PutItem cannot be null"
	msgNullKey         = "Cannot have null key for GetItem, DeleteItem, or UpdateItem"
	msgConditionFailed = "The conditional request failed"
)

// The ReturnValues PutItem and DeleteItem take, and the
// ReturnValuesOnConditionCheckFailure values.
const (
	returnNone   = "NONE"
	returnAllOld = "ALL_OLD"
)

// The ReturnConsumedCapacity values that ask for it.
const (
	consumedTotal   = "TOTAL"
	consumedIndexes = "INDEXES"
)

// Capacity unit sizes, in bytes.
const (
	readUnitBytes  = 4096
	writeUnitBytes = 1024
)

// PutItem stores an item, replacing the one with its key, when its
// ConditionExpression, or the legacy Expected and ConditionalOperator, hold.
func (p *Provider) PutItem(ctx context.Context, in *api.PutItemInput) (*api.PutItemOutput, error) {
	// The request's item is read before anything else, where decoding the
	// request would have read it. packed is the item when it is packed from
	// its json; item is what the typed path decodes of it.
	item, packed, err := putItem(in)
	if err != nil {
		return nil, err
	}

	name, e, err := p.lookupHome(p.caller(ctx), in.TableName)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	returnOld, err := returnValues(in.ReturnValues)
	if err != nil {
		return nil, err
	}

	if item == nil && packed == "" {
		return nil, value.Invalid(msgNullItem)
	}

	w := &putWrite{item: item, packed: packed}

	err = w.check(e)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	guard, err := putGuard(originOf(ctx), in)
	if err == nil {
		err = guard.checkNested(e)
	}

	if err != nil {
		return nil, err
	}

	change, err := w.write(e, guard)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	used := putCapacity(e, change)
	out := &api.PutItemOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, name)}

	if returnOld {
		out.Attributes = value.Unpack(change.OldPacked)
	}

	return out, nil
}

// putWrite is the item of a PutItem as one of its two forms: packed from the
// request's json, with the key attributes check read from it, or decoded.
type putWrite struct {
	item   value.Item
	packed value.Packed
	keys   value.Item
}

// check is the item's validation and its table's checks, which give the errors
// DynamoDB gives in the order it gives them.
func (w *putWrite) check(e *tableEntry) error {
	if w.packed != "" {
		var err error

		w.keys, err = e.data.CheckPacked(w.packed)

		return err //nolint:wrapcheck // PutItem wraps it
	}

	err := value.ValidateItem(w.item)
	if err == nil {
		err = e.data.CheckItem(w.item)
	}

	return err //nolint:wrapcheck // PutItem wraps it
}

// write stores the item, when the guard's condition holds.
func (w *putWrite) write(e *tableEntry, guard *writeGuard) (table.Change, error) {
	if w.packed != "" {
		//nolint:wrapcheck // PutItem wraps it
		return e.data.WritePackedKeys(w.keys, func(old value.Packed) (value.Item, value.Packed, error) {
			return w.keys, w.packed, guard.checkPacked(old)
		})
	}

	packed := prepack(w.item)

	//nolint:wrapcheck // PutItem wraps it
	return e.data.WritePacked(w.item, func(old value.Packed) (value.Item, value.Packed, error) {
		return w.item, packed, guard.checkPacked(old)
	})
}

// requestPackers keep the scratch of the packers that pack a request's item.
var requestPackers = sync.Pool{New: func() any { return new(value.JSONPacker) }}

// putItem is the item of a PutItem: the one the request decoded, or else, for
// an item the reader left as json (api.PutItemInput.ItemJSON), the item packed
// from that json, when it is json PackRequest takes, and otherwise the item
// decoded from it as decoding the request would have. A packed item is the one
// copy of the item a put holds, besides the request's body. An error is the
// one a request that does not decode gives.
func putItem(in *api.PutItemInput) (value.Item, value.Packed, error) {
	if in.ItemJSON == nil {
		return in.Item, "", nil
	}

	k, _ := requestPackers.Get().(*value.JSONPacker)
	packed, ok := k.PackRequest(in.ItemJSON)

	requestPackers.Put(k)

	if ok {
		return nil, packed, nil
	}

	item, err := awsjson.DecodeMember[value.Item](in.ItemJSON)
	if err != nil {
		return nil, "", err
	}

	return item, "", nil
}

// putCapacity is the capacity a put used: writeCapacity for the item it
// stored, which a put that packed its item has only as packed.
func putCapacity(e *tableEntry, change table.Change) consumption {
	if !change.NewKeys {
		return writeCapacity(e, change.OldPacked, change.New)
	}

	if len(e.indexSpecs()) == 0 {
		return consumption{table: sizeUnits(max(change.OldPacked.Size(), change.NewPacked.Size()))}
	}

	return writeCapacity(e, change.OldPacked, value.Unpack(change.NewPacked))
}

// prepack is a put's item packed before the table's lock is taken, so the
// write under the lock stores the bytes rather than encoding them there. A put
// whose condition fails throws them away. An item Pack refuses gives "": the
// write packs it again and returns the error where it always has, after the
// condition.
func prepack(item value.Item) value.Packed {
	packed, err := value.Pack(item)
	if err != nil {
		return ""
	}

	return packed
}

// GetItem reads the item with a key, projected by its ProjectionExpression
// or the legacy AttributesToGet.
func (p *Provider) GetItem(ctx context.Context, in *api.GetItemInput) (*api.GetItemOutput, error) {
	// DynamoDB Local refuses AttributesToGet, and names with no expression,
	// before it looks for the table, here alone.
	err := checkMixed(in.AttributesToGet, namedExpr{paramProjection, in.ProjectionExpression})
	if err != nil {
		return nil, err
	}

	legacy, err := attributesToGet(in.AttributesToGet, sameNameTwice)
	if err != nil {
		return nil, err
	}

	x, err := newExprs(originOf(ctx), in.ExpressionAttributeNames, nil, in.ProjectionExpression != nil, false, "")
	if err != nil {
		return nil, err
	}

	name, e, err := p.lookupHome(p.caller(ctx), in.TableName)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	err = checkKey(e, in.Key)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	projection, err := x.projection(in.ProjectionExpression)
	if err == nil {
		err = x.done()
	}

	if err == nil {
		err = x.checkNested(e.data)
	}

	if projection == nil {
		projection = legacy
	}

	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	stored := e.data.GetPacked(in.Key)
	used := consumption{table: readUnits(stored.Size(), in.ConsistentRead)}
	out := &api.GetItemOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, name)}

	// An item with nothing to project goes out as it is stored.
	switch {
	case stored == "":
	case projection != nil:
		pj := newProjector(projection)
		out.Item = pj.applyStored(stored)
	default:
		out.ItemJSON = stored.Encoded()
	}

	return out, nil
}

// DeleteItem removes the item with a key, if there is one, when its
// ConditionExpression, or the legacy Expected and ConditionalOperator, hold.
func (p *Provider) DeleteItem(ctx context.Context, in *api.DeleteItemInput) (*api.DeleteItemOutput, error) {
	name, e, err := p.lookupHome(p.caller(ctx), in.TableName)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	guard, returnOld, err := deleteGuard(originOf(ctx), e, in)
	if err != nil {
		return nil, err
	}

	change, err := e.data.Write(in.Key, func(old value.Packed) (value.Item, error) {
		// nil deletes, as Write takes it.
		return nil, guard.checkPacked(old)
	})
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	used := writeCapacity(e, change.OldPacked, nil)
	out := &api.DeleteItemOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, name)}

	if returnOld {
		out.Attributes = value.Unpack(change.OldPacked)
	}

	return out, nil
}

// writeGuard is what may stop a PutItem or DeleteItem: its condition, nil for
// none, and whether a failed one reports the item stored.
type writeGuard struct {
	cond      expression.Condition
	returnOld bool
	// nested is the top-level names the write's expressions reach below.
	nested []string
}

// checkNested refuses a write whose expressions reach below a key attribute
// of e or of one of its indexes, which DynamoDB Local checks before the
// condition (checkNested on exprs).
func (g *writeGuard) checkNested(e *tableEntry) error {
	return nestedKeyError(g.nested, e.data)
}

// check evaluates the condition on old, the item stored.
func (g *writeGuard) check(old value.Item) error {
	return checkCondition(g.cond, old, g.returnOld)
}

// checkPacked is check on the item stored as the table stores it, which is
// unpacked only when there is a condition to read it.
func (g *writeGuard) checkPacked(old value.Packed) error {
	if g.cond == nil {
		return nil
	}

	return g.check(value.Unpack(old))
}

// putGuard checks the condition parameters of a PutItem, in the order DynamoDB
// Local does: the mix of Expected with expressions, placeholders no expression
// uses, the entries of Expected, the enum of ReturnValuesOnConditionCheckFailure,
// and then the ConditionalOperator and the ConditionExpression.
func putGuard(from origin, in *api.PutItemInput) (*writeGuard, error) {
	err := checkWriteMixed(0, in.Expected, in.ConditionalOperator, namedExpr{paramCondition, in.ConditionExpression})
	if err == nil {
		err = checkConditionUsable(in.ConditionExpression, in.ExpressionAttributeNames, in.ExpressionAttributeValues)
	}

	if err != nil {
		return nil, err
	}

	tests, err := expectedTests(in.Expected)
	if err != nil {
		return nil, err
	}

	g := &writeGuard{}

	g.returnOld, err = returnOnConditionFailure(in.ReturnValuesOnConditionCheckFailure)
	if err != nil {
		return nil, err
	}

	return g, g.condition(from, tests, in.ConditionalOperator, in.ConditionExpression,
		in.ExpressionAttributeNames, in.ExpressionAttributeValues)
}

// deleteGuard checks the condition parameters of a DeleteItem, in the order
// DynamoDB Local does: the entries of Expected, ReturnValues, the mix with
// expressions, placeholders no expression uses, the enum of
// ReturnValuesOnConditionCheckFailure, the key, and then the
// ConditionalOperator and the ConditionExpression. It reports whether
// ReturnValues asks for the item deleted.
func deleteGuard(from origin, e *tableEntry, in *api.DeleteItemInput) (*writeGuard, bool, error) {
	tests, err := expectedTests(in.Expected)
	if err != nil {
		return nil, false, err
	}

	returnOld, err := returnValues(in.ReturnValues)
	if err != nil {
		return nil, false, err
	}

	err = checkWriteMixed(0, in.Expected, in.ConditionalOperator, namedExpr{paramCondition, in.ConditionExpression})
	if err == nil {
		err = checkConditionUsable(in.ConditionExpression, in.ExpressionAttributeNames, in.ExpressionAttributeValues)
	}

	if err != nil {
		return nil, false, err
	}

	g := &writeGuard{}

	g.returnOld, err = returnOnConditionFailure(in.ReturnValuesOnConditionCheckFailure)
	if err != nil {
		return nil, false, err
	}

	err = checkKey(e, in.Key)
	if err != nil {
		return nil, false, fmt.Errorf("item: %w", err)
	}

	err = g.condition(from, tests, in.ConditionalOperator, in.ConditionExpression,
		in.ExpressionAttributeNames, in.ExpressionAttributeValues)
	if err == nil {
		err = g.checkNested(e)
	}

	return g, returnOld, err
}

// condition sets the guard's condition: the legacy one made of the tests of
// Expected and the ConditionalOperator, or else the ConditionExpression.
func (g *writeGuard) condition(
	from origin, tests []expression.LegacyTest, op, src *string, names map[string]string,
	values map[string]api.AttributeValue,
) error {
	legacy, err := expectedCondition(tests, op)
	if err != nil {
		return err
	}

	g.cond, g.nested, err = writeCondition(from, src, names, values)
	if legacy != nil {
		g.cond = legacy
	}

	return err
}

const msgConditionNull = "ConditionExpression is null"

// checkConditionUsable refuses the placeholders of a PutItem or DeleteItem
// that gives no ConditionExpression to use them.
func checkConditionUsable(src *string, names map[string]string, values map[string]api.AttributeValue) error {
	return checkUsable(names, values, src != nil, src != nil, msgConditionNull)
}

// writeCondition parses the ConditionExpression of a PutItem or DeleteItem
// and checks its placeholders; nil means no condition. It also returns the
// top-level names the condition reaches below (writeGuard.nested).
//
//nolint:ireturn // the parsed form is the expression package's interface
func writeCondition(
	from origin, src *string, names map[string]string, values map[string]api.AttributeValue,
) (expression.Condition, []string, error) {
	x, err := newExprs(from, names, values, src != nil, src != nil, msgConditionNull)
	if err != nil {
		return nil, nil, err
	}

	cond, err := x.condition(expression.ConditionExpression, src)
	if err == nil {
		err = x.done()
	}

	if err != nil {
		return nil, nil, fmt.Errorf("condition: %w", err)
	}

	return cond, x.nestedSince(0), nil
}

// checkCondition evaluates a write's condition on the stored item, old, and
// refuses the write when it does not hold: with the stored item in the error
// when ReturnValuesOnConditionCheckFailure asked for it and there is one.
//
//nolint:revive // flag-parameter: what the request asked for, not a mode
func checkCondition(cond expression.Condition, old value.Item, returnOld bool) error {
	if cond == nil {
		return nil
	}

	ok, err := cond.Eval(old)
	if err != nil {
		return fmt.Errorf("condition: %w", err)
	}

	if ok {
		return nil
	}

	if returnOld && old != nil {
		err := (&api.ConditionalCheckFailedException{Item: old}).Err(msgConditionFailed)

		return &conditionFailedError{item: old, err: err}
	}

	return api.NewConditionalCheckFailedException(msgConditionFailed)
}

// returnOnConditionFailure reports whether ReturnValuesOnConditionCheckFailure
// asks for the stored item. Its enum is checked as the model checks it, before
// anything else.
func returnOnConditionFailure(v *string) (bool, error) {
	switch {
	case v == nil || *v == returnNone:
		return false, nil
	case *v == returnAllOld:
		return true, nil
	default:
		return false, enumError("returnValuesOnConditionCheckFailure", *v, "ALL_OLD, NONE")
	}
}

// checkKey checks a key given to GetItem, DeleteItem or UpdateItem: present,
// valid values, and the table's key attributes exactly.
func checkKey(e *tableEntry, key value.Item) error {
	if key == nil {
		return value.Invalid(msgNullKey)
	}

	err := value.ValidateItem(key)
	if err != nil {
		return fmt.Errorf("item key: %w", err)
	}

	err = e.data.CheckKey(key)
	if err != nil {
		return fmt.Errorf("item key: %w", err)
	}

	return nil
}

// returnValues reports whether ReturnValues asks for the old item: NONE and
// ALL_OLD are the values PutItem and DeleteItem take.
func returnValues(v *string) (bool, error) {
	switch {
	case v == nil || *v == returnNone:
		return false, nil
	case *v == returnAllOld:
		return true, nil
	default:
		return false, value.Invalid(msgReturnValues)
	}
}

// readUnits is what a read of size bytes costs: a unit per 4 KB begun, at
// least one, halved for an eventually consistent read.
func readUnits(size int, consistentRead *bool) float64 {
	units := float64(unitsOf(size, readUnitBytes))
	if consistentRead == nil || !*consistentRead {
		units /= 2
	}

	return units
}

// writeUnits is what a write costs: a unit per 1 KB begun of the larger of the
// old and the new item, at least one.
func writeUnits(old, updated value.Item) float64 {
	return sizeUnits(max(value.ItemSize(old), value.ItemSize(updated)))
}

// sizeUnits is what a write of an item of size bytes costs.
func sizeUnits(size int) float64 {
	return float64(unitsOf(size, writeUnitBytes))
}

func unitsOf(size, unit int) int {
	return max(1, (size+unit-1)/unit)
}
