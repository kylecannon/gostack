package asl

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The machines of Test_redriveAnywhere: a Map of more items than a turn runs
// states, each a Parallel state of a Map, a task and a chain that assigns
// variables, with variables of the machine, the item and the branches.
const (
	pathNest = `{"StartAt":"Set","States":{
	"Set":{"Type":"Pass","Assign":{"base":{"b":[1.0,"x"]}},"Next":"M"},
	"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":LIMIT,"Next":"Last","ItemProcessor":{"StartAt":"I",
		"States":{"I":{"Type":"Pass","Assign":{"item.$":"$","n":0},"Next":"P"},
		"P":{"Type":"Parallel","Assign":{"got.$":"$[1].v"},"Next":"Out",RETRY,"Branches":[
			{"StartAt":"N","States":{"N":{"Type":"Map","ItemsPath":"$.sub","End":true,"MaxConcurrency":1,
				"ItemProcessor":{"StartAt":"N1","States":{"N1":{"Type":"Pass","Assign":{"s.$":"$"},"Next":"N2"},
				"N2":{"Type":"Pass","Parameters":{"s.$":"$s","item.$":"$item.id","base.$":"$base"},"End":true}}}}}},
			{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Parameters":{"id.$":"$item.id","s.$":"$.s","v.$":"$item.sub"},"End":true}}},
			{"StartAt":"C1","States":{"C1":{"Type":"Pass","Assign":{"c.$":"$.id"},"Next":"C2"},
				"C2":{"Type":"Choice","Choices":[{"Variable":"$.id","NumericLessThan":3,"Next":"C3"}],"Default":"C4"},
				"C3":{"Type":"Pass","Assign":{"c":"low"},"Next":"C4"},
				"C4":{"Type":"Pass","Parameters":{"c.$":"$c","n.$":"$n"},"End":true}}}]},
		"Out":{"Type":"Pass","Parameters":{"got.$":"$got","item.$":"$item","all.$":"$"},"End":true}}}},
	"Last":{"Type":"Pass","Parameters":{"base.$":"$base","all.$":"$"},"End":true}}}`

	queryNest = `{"QueryLanguage":"JSONata","StartAt":"Set","States":{
	"Set":{"Type":"Pass","Assign":{"base":{"b":[1.5,"x"]}},"Next":"M"},
	"M":{"Type":"Map","Items":"{% $states.input.items %}","MaxConcurrency":LIMIT,"Next":"Last",
		"ItemProcessor":{"StartAt":"I","States":{
		"I":{"Type":"Pass","Assign":{"item":"{% $states.input %}","n":0},"Next":"P"},
		"P":{"Type":"Parallel","Assign":{"got":"{% $states.result[1].v %}"},"Next":"Out",RETRY,
			"Arguments":"{% $states.input %}","Branches":[
			{"StartAt":"N","States":{"N":{"Type":"Map","Items":"{% $states.input.sub %}","End":true,"MaxConcurrency":1,
				"ItemProcessor":{"StartAt":"N1","States":{
				"N1":{"Type":"Pass","Assign":{"s":"{% $states.input %}"},"Next":"N2"},
				"N2":{"Type":"Pass","Output":{"s":"{% $s %}","item":"{% $item.id %}","base":"{% $base %}"},"End":true}}}}}},
			{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Arguments":{"id":"{% $item.id %}","s":"{% $states.input.s %}","v":"{% $item.sub %}"},"End":true}}},
			{"StartAt":"C1","States":{"C1":{"Type":"Pass","Assign":{"c":"{% $states.input.id %}"},"Next":"C2"},
				"C2":{"Type":"Choice","Choices":[{"Condition":"{% $states.input.id < 3 %}","Next":"C3"}],"Default":"C4"},
				"C3":{"Type":"Pass","Assign":{"c":"low"},"Next":"C4"},
				"C4":{"Type":"Pass","Output":{"c":"{% $c %}","n":"{% $n %}"},"End":true}}}]},
		"Out":{"Type":"Pass","Output":{"got":"{% $got %}","item":"{% $item %}","all":"{% $states.input %}"},
			"End":true}}}},
	"Last":{"Type":"Pass","Output":{"base":"{% $base %}","all":"{% $states.input %}"},"End":true}}}`

	// nestRetry retries P for as long as a task in it fails.
	nestRetry = `"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":1,"MaxAttempts":1000,"BackoffRate":1}]`

	// nestItems is more than a turn runs states.
	nestItems = stepBudget + 6
	// maxCuts is how often an execution is stopped before it may finish.
	maxCuts = 25
)

func nestInput() string {
	items := make([]string, nestItems)
	for i := range items {
		id := strconv.Itoa(i)
		items[i] = `{"id":` + id + `,"s":0.` + strconv.Itoa(i%7+1) + `,"sub":[` + id + `,"b",{"c":null}]}`
	}

	return `{"items":[` + strings.Join(items, ",") + `]}`
}

// dice are the random draws of one test, of a generator of its own, so that a
// failure can be told from the seed. Goroutines share them.
type dice struct {
	mu   sync.Mutex
	rand *rand.Rand
}

func newDice(t *testing.T) *dice {
	t.Helper()

	seed := rand.Uint64()
	t.Logf("the seed of the draws is %d", seed)

	return &dice{rand: rand.New(rand.NewPCG(seed, 0))}
}

// intN is a draw from 0 up to n, n left out.
func (d *dice) intN(n int) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.rand.IntN(n)
}

// cutter stops the run of an execution that is current at random: between two
// turns of it, at a random time, and before its first turn.
type cutter struct {
	*dice

	mu   sync.Mutex
	run  *Execution
	cuts int
}

// betweenTurns is an OnEvents, which a run calls with no lock held after a turn
// that recorded events. It halts the run there now and then.
func (c *cutter) betweenTurns([]*sfnapi.HistoryEvent) {
	c.mu.Lock()
	x := c.run
	cut := c.cuts < maxCuts && c.intN(12) == 0

	if cut {
		c.cuts++
	}
	c.mu.Unlock()

	if !cut {
		return
	}

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		x.Stop(nil, nil, time.Now())
	}()

	// Stop waits for this function once it has halted x, unless x had ended.
	for {
		x.mu.Lock()
		over := x.finished || x.halt != haltNone
		x.mu.Unlock()

		if over {
			return
		}

		select {
		case <-stopped:
			return
		default:
			runtime.Gosched()
		}
	}
}

// next makes the run that start returns the current one.
func (c *cutter) next(start func() *Execution) *Execution {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.run = start()

	return c.run
}

// An execution stopped wherever chance has it, over and over, comes to what one
// that nothing interrupted comes to: no item is lost and nothing that succeeded
// runs again. Unlike Test_redriveComesToTheSame it stops between the turns of a
// Map with more items than one turn runs, and before a redriven run's first turn.
// With tasks that fail by chance and a state that tries them again, only the
// output can be compared.
func Test_redriveAnywhere(t *testing.T) {
	for _, tt := range []anywhere{
		{JSONPath, pathNest, 0, false},
		{JSONPath, pathNest, 1, false},
		{JSONPath, pathNest, 3, true},
		{JSONata, queryNest, 0, false},
		{JSONata, queryNest, 1, true},
		{JSONata, queryNest, 3, false},
	} {
		t.Run(fmt.Sprintf("%s/limit=%d/failing=%v", tt.language, tt.limit, tt.failing), func(t *testing.T) {
			tt.definition = strings.NewReplacer("LIMIT", strconv.Itoa(tt.limit), "RETRY", nestRetry).Replace(tt.definition)
			tt.test(t)
		})
	}
}

// anywhere is a case of Test_redriveAnywhere.
type anywhere struct {
	language, definition string
	// limit is the MaxConcurrency of the outer Map.
	limit int
	// failing makes one task call in five fail.
	failing bool
}

func (tt anywhere) test(t *testing.T) {
	t.Helper()

	var (
		want          Result
		events, calls map[string]int
	)

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		x := startRedrivable(t, tt.definition, nestInput(), h)
		<-x.Done()

		want, events, calls = x.Result(), countOnce(x), h.finished()
		require.Equal(t, StatusSucceeded, want.Status, "%v", want.Cause)
	})

	synctest.Test(t, func(t *testing.T) {
		h, c := newWorkHost(), &cutter{dice: newDice(t)}
		if tt.failing {
			h.answer = func(n int, params *Object) (any, *Failure) {
				if c.intN(5) == 0 {
					return failCall(n)(n, params)
				}

				return nil, nil
			}
		}

		cfg := redrivable(t, tt.definition, nestInput(), h)
		cfg.OnEvents = c.betweenTurns
		x := c.next(func() *Execution { return Start(cfg) })

		for {
			switch c.intN(4) {
			case 0:
				x.Stop(nil, nil, time.Now())
			case 1:
				time.Sleep(time.Duration(c.intN(400)) * time.Millisecond)
				// Not as a task ends, whose answer the stop may be faster than.
				time.Sleep(time.Millisecond / 2)
				synctest.Wait()
				x.Stop(nil, nil, time.Now())
			default:
			}

			<-x.Done()

			if x.Result().Status == StatusSucceeded {
				break
			}

			require.Equal(t, StatusAborted, x.Result().Status, "%v", x.Result().Cause)

			x = c.next(func() *Execution { return redrive(t, x) })
		}

		require.Equal(t, Compact(want.Output), Compact(x.Result().Output))

		if !tt.failing {
			require.Equal(t, events, countOnce(x))
		}

		// A stop can cut the Assign of a JSONata state short once its branches
		// have succeeded: the redrive runs it again and records that again.
		if !tt.failing && tt.language == JSONPath {
			types := strings.Join(eventTypes(x), " ")
			require.Equal(t, nestItems, strings.Count(types, "ParallelStateSucceeded"))
		}

		for i, ev := range x.History() {
			require.Equal(t, int64(i+1), *ev.Id)
			require.Less(t, *ev.PreviousEventId, *ev.Id)
		}

		// A task that had finished as the run was stopped between turns runs
		// again, as its answer had not reached the run.
		got := h.finished()
		for params, n := range calls {
			require.GreaterOrEqual(t, got[params], n, params)
		}

		t.Logf("%d redrives, %d stops between turns", x.Result().Redrives, c.cuts)
	})
}
