package lambda

import (
	"cmp"
	"slices"
	"strings"
	"sync"
)

// urlIndex finds a function URL by the id its host starts with, in the
// host's region, without a walk of the functions.
//
// Lock order: a State's lock, then urlIndex.mu. Every change to a function's
// URLs changes the index under the State's lock.
type urlIndex struct {
	mu sync.RWMutex
	// byID is the URLs by region and id in lower case, as hosts are matched.
	byID map[string][]urlClaim
}

// urlClaim is a URL that has an id: two functions can be given the same one
// with the _custom_id_ tag.
type urlClaim struct {
	account string
	// fnSeq and seq are the function's and the URL's place in their State's
	// order of creation.
	fnSeq, seq uint64
	arn        string
}

func newURLIndex() *urlIndex {
	return &urlIndex{byID: map[string][]urlClaim{}}
}

// urlKey is the key of the id in region.
func urlKey(region, id string) string {
	return region + "/" + strings.ToLower(id)
}

// add indexes u, a URL of fn in account and region.
func (x *urlIndex) add(account, region string, fn *function, u *urlConfig) {
	x.mu.Lock()
	defer x.mu.Unlock()

	key := urlKey(region, u.ID)
	x.byID[key] = append(x.byID[key], urlClaim{account: account, fnSeq: fn.Seq, seq: u.Seq, arn: u.FunctionARN})
}

// addFunction indexes every URL of fn.
func (x *urlIndex) addFunction(account, region string, fn *function) {
	for _, u := range fn.URLs {
		x.add(account, region, fn, u)
	}
}

// remove drops u, a URL in account and region, from the index.
func (x *urlIndex) remove(account, region string, u *urlConfig) {
	x.mu.Lock()
	defer x.mu.Unlock()

	key := urlKey(region, u.ID)

	claims := slices.DeleteFunc(x.byID[key], func(c urlClaim) bool {
		return c.account == account && c.arn == u.FunctionARN
	})
	if len(claims) == 0 {
		delete(x.byID, key)

		return
	}

	x.byID[key] = claims
}

// removeFunction drops every URL of fn.
func (x *urlIndex) removeFunction(account, region string, fn *function) {
	for _, u := range fn.URLs {
		x.remove(account, region, u)
	}
}

// find is the ARN the URL with id in region invokes, empty when there is
// none. Of URLs that share the id, the one LocalStack's FunctionUrlRouter
// lands on wins: it walks the accounts, each one's functions in the order
// they were created and their URLs in turn, and keeps the last match
// (urlrouter.py handle_lambda_url_invocation). gostack orders the accounts
// by id.
func (x *urlIndex) find(region, id string) string {
	x.mu.RLock()
	defer x.mu.RUnlock()

	claims := x.byID[urlKey(region, id)]
	if len(claims) == 0 {
		return ""
	}

	return slices.MaxFunc(claims, func(a, b urlClaim) int {
		return cmp.Or(strings.Compare(a.account, b.account), cmp.Compare(a.fnSeq, b.fnSeq), cmp.Compare(a.seq, b.seq))
	}).arn
}
