package stepfunctions_test

import (
	"encoding/base64"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

const (
	kReverseOrder     = "reverseOrder"
	codeInvalidToken  = "InvalidToken"
	badToken          = "Invalid Token: 'Invalid token'"
	mapOfPassesEvents = 6
)

// mapOfPasses is an inline Map of one Pass state, whose history has four events
// for each item and mapOfPassesEvents around them.
const mapOfPasses = `{"StartAt":"M","States":{"M":{"Type":"Map","MaxConcurrency":1,"End":true,
	"ItemProcessor":{"StartAt":"I","States":{"I":{"Type":"Pass","End":true}}}}}}`

// ended starts an execution of machine, which waits for nothing, with input and
// returns its ARN once it has succeeded.
func (l *local) ended(machine, input string) string {
	l.t.Helper()

	exec := l.start(machine, input, nil)
	synctest.Wait()
	require.Equal(l.t, statusDone, l.ok(opDescribeExec, obj{kExecutionArn: exec})[kStatus])

	return exec
}

// pageOf is the ids of the events GetExecutionHistory answers for exec with the
// other members of the request, and the token of the next page, "" for none.
func (l *local) pageOf(exec string, request obj) ([]int, string) {
	l.t.Helper()

	body := maps.Clone(request)
	body[kExecutionArn] = exec

	out := l.ok(opHistory, body)
	events := list(l.t, out, kEvents)
	ids := make([]int, len(events))

	for i, ev := range events {
		id, ok := ev["id"].(float64)
		require.True(l.t, ok)

		ids[i] = int(id)
	}

	next, _ := out[kNextToken].(string)

	return ids, next
}

// ids are the numbers from first to last, down when last is the smaller.
func ids(first, last int) []int {
	if last < first {
		down := ids(last, first)
		slices.Reverse(down)

		return down
	}

	all := make([]int, 0, last-first+1)
	for id := first; id <= last; id++ {
		all = append(all, id)
	}

	return all
}

// TestGetExecutionHistoryPages walks the history of an execution that has ended
// with several page sizes in both orders: every page but the last is full, and
// together they are the history, each event once and in order.
func TestGetExecutionHistoryPages(t *testing.T) {
	const events = 4 + mapOfPassesEvents

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.ended(l.machine("m", mapOfPasses, nil), `[1]`)

		for _, reverse := range []bool{false, true} {
			want := ids(1, events)
			if reverse {
				want = ids(events, 1)
			}

			for _, size := range []int{1, 3, events - 1, events, events + 1, 1000} {
				request := obj{kMaxResults: size, kReverseOrder: reverse}

				var pages [][]int

				for {
					page, next := l.pageOf(exec, request)
					pages = append(pages, page)

					if next == "" {
						break
					}

					require.LessOrEqual(t, len(pages), events, "the pages do not end")

					request[kNextToken] = next
				}

				require.Equal(t, slices.Collect(slices.Chunk(want, size)), pages, "reverse %t, %d a page", reverse, size)
			}
		}
	})
}

// TestGetExecutionHistoryPageSize reads the first page of a history longer than
// the largest page. A request that names no size gets every event in one
// answer, as LocalStack's tests read it, and 0 is AWS's default of 100.
func TestGetExecutionHistoryPageSize(t *testing.T) {
	const (
		items  = 300
		events = 4*items + mapOfPassesEvents
	)

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.ended(l.machine("m", mapOfPasses, nil), numbers(items))

		tests := []struct {
			name     string
			give     obj
			want     []int
			wantMore bool
		}{
			{"none named", obj{}, ids(1, events), false},
			{"none named, reversed", obj{kReverseOrder: true}, ids(events, 1), false},
			{"0", obj{kMaxResults: 0}, ids(1, 100), true},
			{"below 0", obj{kMaxResults: -1}, ids(1, 100), true},
			{"0, reversed", obj{kMaxResults: 0, kReverseOrder: true}, ids(events, events-99), true},
			{"the largest", obj{kMaxResults: 1000}, ids(1, 1000), true},
		}

		for _, tt := range tests {
			got, next := l.pageOf(exec, tt.give)
			require.Equal(t, tt.want, got, tt.name)
			require.Equal(t, tt.wantMore, next != "", tt.name)
		}

		// A token goes on where its page ended, with another size and with none.
		_, next := l.pageOf(exec, obj{kMaxResults: 1000})

		got, more := l.pageOf(exec, obj{kNextToken: next, kMaxResults: 2})
		require.Equal(t, ids(1001, 1002), got)
		require.NotEmpty(t, more)

		got, more = l.pageOf(exec, obj{kNextToken: next})
		require.Equal(t, ids(1001, events), got)
		require.Empty(t, more)
	})
}

// TestGetExecutionHistoryPagesWhileRunning pages through a history that grows
// between two pages: forward the walk goes on into the new events, and in
// reverse it goes on down from where it was, with no event twice and none left
// out.
func TestGetExecutionHistoryPagesWhileRunning(t *testing.T) {
	const (
		size = 3
		// before are the events until the activity's task is scheduled, and
		// after those once it has ended.
		before, after = 5, 11

		definition = `{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"T"},
			"T":{"Type":"Task","Resource":"` + activityPrefix + activityWork + `","Next":"B"},
			"B":{"Type":"Pass","End":true}}}`
	)

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		l.ok("CreateActivity", obj{kName: activityWork})

		exec := l.start(l.machine("m", definition, nil), `{}`, nil)
		synctest.Wait()

		all, _ := l.pageOf(exec, obj{})
		require.Equal(t, ids(1, before), all)

		page, forward := l.pageOf(exec, obj{kMaxResults: size})
		require.Equal(t, ids(1, size), page)

		page, back := l.pageOf(exec, obj{kMaxResults: size, kReverseOrder: true})
		require.Equal(t, ids(before, before-size+1), page)

		task := l.ok(opGetTask, obj{kActivityArn: activityPrefix + activityWork})
		l.ok(opSendSuccess, obj{kTaskToken: task[kTaskToken], kOutput: `{}`})
		synctest.Wait()

		all, _ = l.pageOf(exec, obj{})
		require.Equal(t, ids(1, after), all)

		page, forward = l.pageOf(exec, obj{kMaxResults: size, kNextToken: forward})
		require.Equal(t, ids(size+1, 2*size), page)

		page, next := l.pageOf(exec, obj{kMaxResults: 1000, kNextToken: forward})
		require.Equal(t, ids(2*size+1, after), page)
		require.Empty(t, next)

		page, next = l.pageOf(exec, obj{kMaxResults: size, kNextToken: back, kReverseOrder: true})
		require.Equal(t, ids(before-size, 1), page)
		require.Empty(t, next)
	})
}

// TestGetExecutionHistoryPagingErrors refuses a page size or a token out of its
// bounds, and a token GetExecutionHistory did not answer for the same execution
// and order.
func TestGetExecutionHistoryPagingErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("m", mapOfPasses, nil)
		exec, other := l.ended(machine, `[1]`), l.ended(machine, `[1]`)

		_, token := l.pageOf(exec, obj{kMaxResults: 2})
		_, back := l.pageOf(exec, obj{kMaxResults: 2, kReverseOrder: true})
		_, elsewhere := l.pageOf(other, obj{kMaxResults: 2})
		listed := str(t, l.ok(opListExec, obj{kStateMachineArn: machine, kMaxResults: 1})[kNextToken])
		long := strings.Repeat("t", 1025)

		// forged is token with its event id replaced.
		forged := func(id string) string {
			text, err := base64.StdEncoding.DecodeString(token)
			require.NoError(t, err)

			edited := strings.Replace(string(text), ":3:", ":"+id+":", 1)
			require.NotEqual(t, string(text), edited)

			return base64.StdEncoding.EncodeToString([]byte(edited))
		}

		tests := []struct {
			name        string
			give        obj
			wantCode    string
			wantMessage string
		}{
			{
				"a size over 1000",
				obj{kMaxResults: 1001},
				codeValidation,
				"1 validation error detected: Value '1001' at 'maxResults' failed to satisfy constraint: " +
					"Member must have value less than or equal to 1000",
			},
			{
				"a token over 1024 characters",
				obj{kNextToken: long},
				codeValidation,
				"1 validation error detected: Value '" + long + "' at 'nextToken' failed to satisfy constraint: " +
					"Member must have length less than or equal to 1024",
			},
			{"a token that is no base64", obj{kNextToken: "not a token"}, codeInvalidToken, badToken},
			{"an empty token", obj{kNextToken: ""}, codeInvalidToken, badToken},
			{"a token of ListExecutions", obj{kNextToken: listed}, codeInvalidToken, badToken},
			{"a token of another execution", obj{kNextToken: elsewhere}, codeInvalidToken, badToken},
			{"a forward token, reversed", obj{kNextToken: token, kReverseOrder: true}, codeInvalidToken, badToken},
			{"a reversed token, forward", obj{kNextToken: back}, codeInvalidToken, badToken},
			{"an event before the first", obj{kNextToken: forged("0")}, codeInvalidToken, badToken},
			{"an event after the last", obj{kNextToken: forged("11")}, codeInvalidToken, badToken},
			{"an event past an int64", obj{kNextToken: forged("9223372036854775808")}, codeInvalidToken, badToken},
			{"an event that is no number", obj{kNextToken: forged("x")}, codeInvalidToken, badToken},
		}

		for _, tt := range tests {
			tt.give[kExecutionArn] = exec
			status, out := l.call(targetSFN, opHistory, tt.give)
			require.Equal(t, 400, status, "%s: %v", tt.name, out)
			require.Equal(t, tt.wantCode, out["__type"], tt.name)
			require.Equal(t, tt.wantMessage, out[kMessage], tt.name)
		}
	})
}
