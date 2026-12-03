package jsonata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// FuzzEvaluate runs arbitrary expressions against a fixed document under
// tight guardrails. Evaluation must end in a result or a catalogued error,
// and never panic: a recovered panic comes back as an error that is not an
// *Error, which fails the target.
func FuzzEvaluate(f *testing.F) {
	for _, s := range []string{
		"Account.Order.Product{Name: $sum(Price * Quantity)}",
		"a[$type($) = 'number'] ~> $map(function($v, $i){ $v * $i })",
		"$replace(s, /(l+)o/i, function($m){ $uppercase($m.groups[0]) })",
		"| Account.Order | {'n': $count(Product)}, ['OrderID'] |",
		"Account.Order@$o.Product#$i^(>Price).{'id': $o.OrderID, 'i': $i}",
		"$formatNumber(n, '#,##0.00;(#)') & $fromMillis(0, '[Y] [MNn] [D1o]')",
		"$eval('$string(a)') & $toMillis('2020-01-02', '[Y]-[M]-[D]')",
		"**.Price[$ > 30] ~> $sort() ~> $reverse()",
		`{} ~> |$|{"self": $}|`,
		"$formatInteger(1/0, 'w') & $formatBase(0/0) & $pad('a', 0/0)",
		"$fromMillis(0, '[MNn,1--3]') & $match('a b', /[\\s\\S]/).match",
		"($e := '$eval($e)'; $eval($e))",
		"$reduce([1..64], function($a, $v){ $a & $a }, 'x')",
		`$reduce([1..48], function($a, $v){ {"a": $a, "b": $a} }, 1)`,
		"$count($distinct([1..100000].{'a': $}))",
	} {
		f.Add(s)
	}
	input, err := DecodeJSON([]byte(`{"Account":{"Order":[
		{"OrderID":"o1","Product":[{"Price":34.45,"Quantity":2,"Name":"Hat"},{"Price":21.67,"Quantity":1}]},
		{"OrderID":"o2","Product":{"Price":107.99,"Quantity":3}}]},
		"a":[1,"two",null,true,{"b":[3,4]}],"s":"Hello, World","n":-1.5}`))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, src string) {
		e, err := Compile(src, Options{Timeout: 100 * time.Millisecond, MaxDepth: 300, MaxLength: 1 << 16})
		if err != nil {
			return
		}
		_, err = e.Evaluate(context.Background(), input, nil)
		if err == nil {
			return
		}
		var je *Error
		if !errors.As(err, &je) {
			t.Fatalf("Evaluate(%q) returned %T: %v", src, err, err)
		}
		if _, ok := errorCodes[je.Code]; !ok {
			t.Fatalf("Evaluate(%q) returned uncatalogued code %q", src, je.Code)
		}
	})
}
