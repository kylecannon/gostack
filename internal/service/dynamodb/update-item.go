package dynamodb

import (
	"context"
	"fmt"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/expression"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

const msgUpdateNull = "UpdateExpression and ConditionExpression are null"

// UpdateItem applies an UpdateExpression to the item with a key, creating it
// from the key when there is none, when its ConditionExpression, or the legacy
// Expected and ConditionalOperator, hold. With no UpdateExpression it stores
// the key alone if nothing is there. The legacy AttributeUpdates are translated
// into the same update, and checked as DynamoDB Local does: once the condition
// holds, so a failed condition answers before an entry that is refused.
func (p *Provider) UpdateItem(ctx context.Context, in *api.UpdateItemInput) (*api.UpdateItemOutput, error) {
	name, e, err := p.lookupHome(p.caller(ctx), in.TableName)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	plan, err := planUpdate(originOf(ctx), e, in)
	if err != nil {
		return nil, err
	}

	change, err := e.data.WritePacked(in.Key, func(stored value.Packed) (value.Item, value.Packed, error) {
		// The item stored is unpacked once, for the condition and the legacy
		// AttributeUpdates that read it, and the update writes into it. The
		// attributes it writes are spliced into the stored item's bytes, so
		// the ones it leaves are not packed again.
		read := func(old value.Item) (*expression.UpdateExpr, error) {
			failed := plan.check(e, old)
			if failed != nil {
				return nil, failed
			}

			if len(in.AttributeUpdates) > 0 {
				update, legacyErr := legacyUpdate(in.AttributeUpdates, in.Key, old)
				if legacyErr != nil {
					return nil, legacyErr
				}

				plan.update = update
			}

			return plan.update, nil
		}

		updated, packed, applyErr := expression.ApplyStoredPacked(in.Key, stored, read)
		if applyErr != nil {
			return nil, "", fmt.Errorf("update: %w", applyErr)
		}

		return updated, packed, nil
	})
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	var paths []expression.Path
	if plan.update != nil {
		paths = plan.update.Paths()
	}

	used := writeCapacity(e, change.OldPacked, change.New)

	// change.New may be the item the update unpacked and wrote into, so the
	// old item is unpacked again from what was stored, and only for the
	// ReturnValues that answer it.
	var old value.Item
	if plan.mode == expression.ReturnAllOld || plan.mode == expression.ReturnUpdatedOld {
		old = value.Unpack(change.OldPacked)
	}

	return &api.UpdateItemOutput{
		Attributes:       expression.ReturnValues(plan.mode, paths, old, change.New),
		ConsumedCapacity: used.report(in.ReturnConsumedCapacity, name),
	}, nil
}

// updatePlan is what an UpdateItem has checked before it writes: the update
// its UpdateExpression parsed to, nil with none or with AttributeUpdates,
// which are checked once the condition holds; the condition; and what
// ReturnValues asks to answer. updateNested is the top-level names the update
// reaches below, which are checked against the keys once the condition holds;
// the guard's are the condition's, checked before.
type updatePlan struct {
	update       *expression.UpdateExpr
	updateNested []string
	guard        writeGuard
	mode         string
}

// check checks the item old the update reads against the condition, then
// makes the checks DynamoDB Local makes of an UpdateExpression once the
// condition holds: an update of a key attribute or of a path below one, then a
// path of the update below a key attribute of e or of one of its indexes
// (UpdateItemFunction$1, SQ-248 parity-diff r8).
func (p *updatePlan) check(e *tableEntry, old value.Item) error {
	err := p.guard.check(old)
	if err != nil || p.update == nil {
		return err
	}

	schema := e.data.Key()

	err = p.update.CheckKeySchema(schema.Hash.Name, schema.Range.Name)
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}

	return nestedKeyError(p.updateNested, e.data)
}

// planUpdate checks an UpdateItem's parameters in the order DynamoDB Local
// does: the entries of Expected, ReturnValues, the mix with expressions,
// placeholders no expression uses, the key, the ConditionalOperator, the
// expressions, and last the enum of ReturnValuesOnConditionCheckFailure.
func planUpdate(from origin, e *tableEntry, in *api.UpdateItemInput) (*updatePlan, error) {
	tests, err := expectedTests(in.Expected)
	if err != nil {
		return nil, err
	}

	plan := &updatePlan{}

	plan.mode, err = updateReturnValues(in.ReturnValues)
	if err != nil {
		return nil, err
	}

	err = checkWriteMixed(len(in.AttributeUpdates), in.Expected, in.ConditionalOperator,
		namedExpr{paramUpdate, in.UpdateExpression}, namedExpr{paramCondition, in.ConditionExpression})
	if err != nil {
		return nil, err
	}

	hasExpr := in.UpdateExpression != nil || in.ConditionExpression != nil

	err = checkUsable(in.ExpressionAttributeNames, in.ExpressionAttributeValues, hasExpr, hasExpr, msgUpdateNull)
	if err != nil {
		return nil, err
	}

	err = checkKey(e, in.Key)
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}

	exprPlan, err := updateExpressions(from, in, tests)
	if err != nil {
		return nil, err
	}

	plan.update, plan.updateNested, plan.guard = exprPlan.update, exprPlan.updateNested, exprPlan.guard

	plan.guard.returnOld, err = returnOnConditionFailure(in.ReturnValuesOnConditionCheckFailure)
	if err != nil {
		return nil, err
	}

	err = plan.guard.checkNested(e)
	if err != nil {
		return nil, err
	}

	return plan, nil
}

// updateExpressions checks an UpdateItem's ConditionalOperator against the
// tests of its Expected, then parses its UpdateExpression and its
// ConditionExpression and checks their placeholders, as DynamoDB Local orders
// them. It returns the plan's update, the top-level names the update reaches
// below, and its guard: the condition and the names the condition reaches
// below.
func updateExpressions(
	from origin, in *api.UpdateItemInput, tests []expression.LegacyTest,
) (updatePlan, error) {
	legacy, err := expectedCondition(tests, in.ConditionalOperator)
	if err != nil {
		return updatePlan{}, err
	}

	hasExpr := in.UpdateExpression != nil || in.ConditionExpression != nil

	x, err := newExprs(from, in.ExpressionAttributeNames, in.ExpressionAttributeValues, hasExpr, hasExpr, msgUpdateNull)
	if err != nil {
		return updatePlan{}, err
	}

	update, err := x.update(in.UpdateExpression)
	if err != nil {
		return updatePlan{}, fmt.Errorf("update: %w", err)
	}

	updateNested, mark := x.nestedSince(0), len(x.nested)

	cond, err := x.condition(expression.ConditionExpression, in.ConditionExpression)
	if err == nil {
		err = x.done()
	}

	if err != nil {
		return updatePlan{}, fmt.Errorf("update: %w", err)
	}

	guard := writeGuard{cond: cond, nested: x.nestedSince(mark)}
	if legacy != nil {
		guard = writeGuard{cond: legacy}
	}

	return updatePlan{update: update, updateNested: updateNested, guard: guard}, nil
}

// updateReturnValues checks UpdateItem's ReturnValues, any of the five.
func updateReturnValues(v *string) (string, error) {
	if v == nil {
		return expression.ReturnNone, nil
	}

	switch *v {
	case expression.ReturnNone, expression.ReturnAllOld, expression.ReturnUpdatedOld,
		expression.ReturnAllNew, expression.ReturnUpdatedNew:
		return *v, nil
	default:
		return "", value.Invalid(msgReturnValues)
	}
}
