package asl

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"math/rand/v2"
	"strings"

	"github.com/kylecannon/gostack/internal/jsonata"
)

// queryFunction is a function Step Functions adds to JSONata.
type queryFunction struct {
	name string
	// signature is its parameters in JSONata's signature syntax.
	signature string
	call      func(ctx context.Context, args []any) (any, error)
}

// queryFunctions are the functions Step Functions adds to JSONata's own;
// $random replaces JSONata's, which takes no seed.
var queryFunctions = []queryFunction{
	{"partition", "<an:a>", queryPartition},
	{"range", "<nnn:x>", queryRange},
	{"hash", "<ss:s>", queryHash},
	{"random", "<n?:n>", queryRandom},
	{"uuid", "<:s>", func(context.Context, []any) (any, error) { return NewUUID(), nil }},
	{"parse", "<s:x>", queryParse},
}

// queryBuiltinsRefused are the functions of JSONata that Step Functions does
// not have.
var queryBuiltinsRefused = []string{"eval"}

// bindFunctions gives compiled the functions text names, and takes away those
// Step Functions refuses. An expression that names none is left as it is.
func bindFunctions(compiled *jsonata.Expression, text string) error {
	for _, fn := range queryFunctions {
		if strings.Contains(text, "$"+fn.name) {
			err := compiled.RegisterFunction(fn.name, fn.signature, fn.call)
			if err != nil {
				return err //nolint:wrapcheck // the signatures are constants, and the text is the failure's cause.
			}
		}
	}

	for _, name := range queryBuiltinsRefused {
		if strings.Contains(text, "$"+name) {
			compiled.Assign(name, nil)
		}
	}

	return nil
}

// checkEvery is how many items a function's loop works through between two
// looks at its context.
const checkEvery = 4096

// number is argument i, a number the signature has checked. ok is false when
// the call left it undefined.
func number(args []any, i int) (n float64, ok bool) {
	if i >= len(args) {
		return 0, false
	}

	n, ok = args[i].(float64)

	return n, ok
}

// queryPartition is $partition(array, size): array cut into arrays of size
// items, the last one shorter when they do not divide.
func queryPartition(ctx context.Context, args []any) (any, error) {
	list, _ := args[0].(*jsonata.Array)

	n, ok := number(args, 1)
	if list == nil || !ok {
		return nil, nil //nolint:nilnil // undefined, as a JSONata function answers an undefined argument.
	}

	n = math.Floor(n)
	if n < 1 {
		return nil, errors.New("the chunk size of $partition must be a positive integer")
	}

	size := len(list.Items)
	if n < float64(size) {
		size = int(n)
	}

	out := jsonata.NewArray()

	for start := 0; start < len(list.Items); start += size {
		if len(out.Items)%checkEvery == 0 && ctx.Err() != nil {
			return nil, ctx.Err() //nolint:wrapcheck // the engine reads its own timeout from it.
		}

		end := min(start+size, len(list.Items))
		out.Items = append(out.Items, jsonata.NewArray(list.Items[start:end:end]...))
	}

	return out, nil
}

// queryRange is $range(first, last, step): the numbers from first to last,
// step apart. One number comes back on its own, not in an array, as AWS's
// recorded answers show.
func queryRange(ctx context.Context, args []any) (any, error) {
	first, hasFirst := number(args, 0)
	last, hasLast := number(args, 1)
	step, hasStep := number(args, 2) //nolint:mnd // the third argument

	if !hasFirst || !hasLast || !hasStep {
		return nil, nil //nolint:nilnil // undefined, as a JSONata function answers an undefined argument.
	}

	first, last, step = math.Floor(first), math.Floor(last), math.Floor(step)
	if step == 0 {
		return nil, errors.New("the step of $range must not be 0")
	}

	count := math.Floor((last-first)/step) + 1

	switch {
	case count > queryMaxLength:
		return nil, errors.New("the array $range makes is too long")
	case count < 1:
		return jsonata.NewArray(), nil
	case count == 1:
		return first, nil
	}

	items := make([]any, int(count))
	for i := range items {
		if i%checkEvery == 0 && ctx.Err() != nil {
			return nil, ctx.Err() //nolint:wrapcheck // the engine reads its own timeout from it.
		}

		items[i] = first + float64(i)*step
	}

	return jsonata.NewArray(items...), nil
}

// queryHash is $hash(text, algorithm): the hash of text in hexadecimal.
func queryHash(_ context.Context, args []any) (any, error) {
	text, hasText := args[0].(string)
	name, hasName := args[1].(string)

	if !hasText || !hasName {
		return nil, nil //nolint:nilnil // undefined, as a JSONata function answers an undefined argument.
	}

	h := newHash(name)
	if h == nil {
		return nil, errors.New("the algorithm of $hash must be one of MD5, SHA-1, SHA-256, SHA-384 and SHA-512")
	}

	_, _ = h.Write([]byte(text))

	return hex.EncodeToString(h.Sum(nil)), nil
}

// queryRandom is $random(seed): a number from 0 up to 1, the same one for the
// same seed.
func queryRandom(_ context.Context, args []any) (any, error) {
	seed, ok := number(args, 0)
	if !ok {
		return rand.Float64(), nil //nolint:gosec // AWS documents $random as a plain random number.
	}

	//nolint:gosec // a seeded draw is the same one each time by design.
	return rand.New(rand.NewPCG(math.Float64bits(math.Floor(seed)), 0)).Float64(), nil
}

// queryParse is $parse(text): the value of the JSON text.
func queryParse(_ context.Context, args []any) (any, error) {
	text, ok := args[0].(string)
	if !ok {
		return nil, nil //nolint:nilnil // undefined, as a JSONata function answers an undefined argument.
	}

	return jsonata.DecodeJSON([]byte(text)) //nolint:wrapcheck // the text is the failure's cause.
}
