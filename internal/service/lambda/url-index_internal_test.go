package lambda

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// sharedID is the id the URLs of TestURLIndexSharedID share.
const sharedID = "shared"

// TestURLIndexSharedID: of the URLs that share an id, find answers the one
// LocalStack's router keeps, the last it walks to: by account, then by the
// order the functions and URLs were created. Removing it falls back to the
// next; ids match without regard to case, and only in their own region.
func TestURLIndexSharedID(t *testing.T) {
	x := newURLIndex()

	older := &function{Seq: 1}
	newer := &function{Seq: 5}

	x.add("000000000000", "us-east-1", newer, &urlConfig{ID: "Shared", Seq: 6, FunctionARN: "newer"})
	x.add("000000000000", "us-east-1", older, &urlConfig{ID: sharedID, Seq: 9, FunctionARN: "older-alias"})
	x.add("000000000000", "us-east-1", older, &urlConfig{ID: sharedID, Seq: 2, FunctionARN: "older"})

	assert.Equal(t, "newer", x.find("us-east-1", "SHARED"), "the function created last wins")
	assert.Empty(t, x.find("eu-west-1", sharedID))

	x.add("111111111111", "us-east-1", older, &urlConfig{ID: sharedID, Seq: 2, FunctionARN: "account"})
	assert.Equal(t, "account", x.find("us-east-1", sharedID), "the account walked last wins")

	x.remove("111111111111", "us-east-1", &urlConfig{ID: sharedID, FunctionARN: "account"})
	x.remove("000000000000", "us-east-1", &urlConfig{ID: sharedID, FunctionARN: "newer"})
	assert.Equal(t, "older-alias", x.find("us-east-1", sharedID), "of one function, the URL created last wins")

	x.removeFunction("000000000000", "us-east-1", &function{URLs: map[string]*urlConfig{
		latest: {ID: sharedID, FunctionARN: "older"}, "live": {ID: sharedID, FunctionARN: "older-alias"},
	}})
	assert.Empty(t, x.find("us-east-1", sharedID))
	assert.Empty(t, x.byID, "an id nothing claims is dropped")
}
