package asl

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// redrivableItems is how many items the Maps of BenchmarkRedrivable and
// BenchmarkRedrivableDistributed run.
const redrivableItems = 100

// BenchmarkRedrivable runs an execution of a STANDARD machine to its end on the
// interpreter alone: an inline Map of 100 items, each of which assigns its input
// to a variable. Such an execution keeps, as it runs, what a redrive would need
// if it failed. The machines of BenchmarkStartSyncExecution are EXPRESS ones,
// which keep nothing. The item axis is how many numbers each item is an array of.
// For example
//
//	BenchmarkRedrivable/item=200
func BenchmarkRedrivable(b *testing.B) {
	benchRedrivable(b, "")
}

// BenchmarkRedrivableDistributed runs the same Map as a distributed one with
// children of type STANDARD. Its history has nothing of them, and the map run
// notes what became of each. For example
//
//	BenchmarkRedrivableDistributed/item=200
func BenchmarkRedrivableDistributed(b *testing.B) {
	benchRedrivable(b, `"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},`)
}

// benchRedrivable runs the Map whose ItemProcessor has the members processor,
// each with its comma, for each size of an item.
func benchRedrivable(b *testing.B, processor string) {
	b.Helper()

	for _, size := range []int{1, 200} {
		b.Run(fmt.Sprintf("item=%d", size), func(b *testing.B) {
			item := "[" + strings.TrimSuffix(strings.Repeat("1,", size), ",") + "]"
			input := "[" + strings.TrimSuffix(strings.Repeat(item+",", redrivableItems), ",") + "]"

			prog, err := ParseProgram(`{"StartAt":"M","States":{"M":{"Type":"Map","ResultPath":null,"End":true,
				"ItemProcessor":{` + processor + `"StartAt":"I","States":{
				"I":{"Type":"Pass","Assign":{"v.$":"$"},"End":true}}}}}}`)
			require.NoError(b, err)

			in, err := ParseJSON(input)
			require.NoError(b, err)

			cfg := Config{Program: prog, Host: newWorkHost(), Input: in, Start: time.Now(), Redrivable: true}

			b.SetBytes(int64(len(input)))
			b.ReportAllocs()

			for b.Loop() {
				x := Start(cfg)
				<-x.Done()
				require.Equal(b, StatusSucceeded, x.Result().Status)
			}
		})
	}
}
