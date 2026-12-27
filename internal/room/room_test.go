package room

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A value is counted for its caller over all stores, its store and its pool;
// one without an account for none.
func TestAnAccountsKeys(t *testing.T) {
	assert.Nil(t, Account{}.Keys("alpha"))
	assert.Equal(t, []string{
		"ag:room:chat:203.0.113.7", "ag:alpha:room:chat", "ag:room:chat",
	}, Account{Pool: Chat, Caller: "203.0.113.7"}.Keys("alpha"))
}
