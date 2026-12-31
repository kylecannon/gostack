package stepfunctions_test

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jsonataProduct is the machine of AWS's guide to variables: a state assigns a
// variable from its input, and a later one reads it for its Output.
const jsonataProduct = `{"QueryLanguage":"JSONata","StartAt":"Store","States":{
	"Store":{"Type":"Pass","Assign":{"productName":"{% $states.input.product.name %}",
		"price":"{% $states.input.product.price %}","available":true},"Output":{"count":3},"Next":"Total"},
	"Total":{"Type":"Pass","Output":{"name":"{% $productName %}","available":"{% $available %}",
		"total":"{% $price * $states.input.count %}"},"End":true}}}`

func TestJSONata_assignAndOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("product", jsonataProduct, nil), `{"product":{"name":"product1","price":10.5}}`, nil)
		out := l.awaitEnd(exec)

		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, `{"name":"product1","available":true,"total":31.5}`, str(t, out[kOutput]))
		require.Equal(t, "1 0 ExecutionStarted\n2 0 PassStateEntered\n3 2 PassStateExited\n4 3 PassStateEntered\n"+
			"5 4 PassStateExited\n6 5 ExecutionSucceeded\n", l.chain(exec))
	})

	t.Run(express, func(t *testing.T) {
		l := newLocal(t)
		out := l.ok(opStartSync, obj{
			kStateMachineArn: l.machine("product", jsonataProduct, obj{kType: express}),
			kInput:           `{"product":{"name":"product1","price":10.5}}`,
		})

		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, `{"name":"product1","available":true,"total":31.5}`, str(t, out[kOutput]))
	})
}

// outputOf is a JSONata machine that ends with the result of expr.
func outputOf(expr string) string {
	return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Pass","Output":"{% ` + expr +
		` %}","End":true}}}`
}

// An execution runs the definition its machine has when it starts, and never
// the program compiled for an earlier one.
func TestJSONata_updatedDefinition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("updated", outputOf("$states.input.n + 1"), nil)
		require.Equal(t, `2`, l.awaitEnd(l.start(machine, `{"n":1}`, nil))[kOutput])

		l.ok(opUpdate, obj{kStateMachineArn: machine, kDefinition: outputOf("$states.input.n * 10")})
		require.Equal(t, `10`, l.awaitEnd(l.start(machine, `{"n":1}`, nil))[kOutput])
	})
}

// A machine that a snapshot brought back is compiled at its first start.
func TestJSONata_restoredMachine(t *testing.T) {
	p := stepfunctions.New(nil)
	saving := &local{t: t, h: handlerFor(t, p, nil)}
	machine := saving.machine("restored", outputOf("$states.input.n + 1"), obj{kType: express})
	call := obj{kStateMachineArn: machine, kInput: `{"n":4}`}
	require.Equal(t, `5`, saving.ok(opStartSync, call)[kOutput])

	var saved bytes.Buffer
	require.NoError(t, p.Snapshot(&saved))

	restored := stepfunctions.New(nil)
	require.NoError(t, restored.Restore(bytes.NewReader(saved.Bytes())))

	l := &local{t: t, h: handlerFor(t, restored, nil)}
	require.Equal(t, `5`, l.ok(opStartSync, call)[kOutput])
}

// Executions of one definition share its compiled expressions.
func TestJSONata_concurrentExecutions(t *testing.T) {
	l := &local{t: t, h: handlerFor(t, stepfunctions.New(nil), nil)}
	machine := l.machine("shared", `{"QueryLanguage":"JSONata","StartAt":"A","States":{
		"A":{"Type":"Pass","Assign":{"n":"{% $states.input.n %}","list":[1,"{% $states.input.n %}"]},"Next":"B"},
		"B":{"Type":"Pass","Output":"{% $sum($map($range(1, 50, 1), function($i){ $i * $n })) + $list[1] %}","End":true}}}`,
		obj{kType: express})

	var wg sync.WaitGroup

	for n := range 16 {
		wg.Go(func() {
			status, out := l.call(targetSFN, opStartSync, obj{kStateMachineArn: machine, kInput: fmt.Sprintf(`{"n":%d}`, n)})
			assert.Equal(t, http.StatusOK, status, "%v", out)
			assert.Equal(t, strconv.Itoa(n*1275+n), out[kOutput], "%v", out)
		})
	}

	wg.Wait()
}
