//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
)

// The conversations Redis keeps have a limit, for one visitor and for a store
// and all stores together. A turn there is no room for is answered as every
// limit of the chat is, before the model is called or a turn is spent; another
// visitor's goes on, and so does the room of checkouts.
func TestTheChatsConversationsHaveALimit(t *testing.T) {
	const visitor, other = "198.51.100.1", "198.51.100.2"
	fake := &fakeChatAPI{answer: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(textTurnSSE("Ορίστε.")))
	}}
	gw, rdb := newChatGateway(t, fake, fakeDjangoMux(t), quietLogger(),
		func(cfg *config.Config) {
			cfg.RedisRoomBytes = 54_000
			cfg.ChatVisitorTurnsPerDay = 3
		})
	long := strings.Repeat("ώ", 1500) // 3,000 bytes, of a share of 9,000
	turn := func(address, conversation string) *http.Response {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"message": long, "conversationId": conversation,
		})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, gw.URL+"/chat",
			bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("X-Forwarded-For", address)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		// The turn is over, and its conversation stored, once its stream is.
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp
	}
	started := postChatAs(t, gw.URL,
		http.Header{"X-Forwarded-For": {visitor}},
		map[string]any{"message": long})
	id, _ := started[len(started)-1].data["conversationId"].(string)
	require.NotEmpty(t, id)
	// Continued from another address, it still takes the room of the visitor
	// who started it.
	require.Equal(t, http.StatusOK, turn(other, id).StatusCode)
	raw, err := rdb.Get(t.Context(), chatRedisKey(id)).Result()
	require.NoError(t, err)
	for _, key := range []string{"ag:room:chat:" + visitor,
		"ag:demostore:room:chat", "ag:room:chat"} {
		assert.EqualValues(t, len(raw)+384, ledger(t, rdb, key), key)
	}
	assert.Zero(t, ledger(t, rdb, "ag:room:chat:"+other))
	calls := fake.calls.Load()

	refused := turn(visitor, id)

	assert.Equal(t, http.StatusTooManyRequests, refused.StatusCode)
	wait, err := strconv.Atoi(refused.Header.Get("Retry-After"))
	require.NoError(t, err)
	assert.InDelta(t, time.Hour.Seconds(), wait, 360,
		"until the conversation ends")
	assert.Equal(t, calls, fake.calls.Load(), "the model is not asked")
	// Whichever day it is by now: a turn is counted on the day it ran.
	days, err := rdb.Keys(t.Context(),
		"ag:demostore:chat:quota:visitor:"+visitor+":*").Result()
	require.NoError(t, err)
	require.Len(t, days, 1)
	spent, err := rdb.Get(t.Context(), days[0]).Int()
	require.NoError(t, err)
	assert.Equal(t, 1, spent, "a refused turn is not spent")
	assert.Equal(t, http.StatusOK, turn(other, "").StatusCode)
}

// A conversation is stored as long as its messages are: no character of one
// is spelled longer, and a control character no one writes is not kept.
func TestAConversationIsStoredAsLongAsItsMessages(t *testing.T) {
	fake := &fakeChatAPI{answer: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(textTurnSSE("Ορίστε.")))
	}}
	gw, rdb := newChatGateway(t, fake, fakeDjangoMux(t), quietLogger())
	for name, tc := range map[string]struct{ sent, stored string }{
		"marks a page would escape": {
			strings.Repeat("<&>", 600), strings.Repeat("<&>", 600)},
		"control characters": {
			"μία\nσειρά\tκαι" + strings.Repeat("\x01\r", 900) + " άλλη",
			"μία\nσειρά\tκαι άλλη"},
		"line separators": {
			"μία" + strings.Repeat("\u2028\u2029", 900) + "άλλη",
			"μία" + strings.Repeat("\n", 1800) + "άλλη"},
	} {
		t.Run(name, func(t *testing.T) {
			events := postChatAs(t, gw.URL, http.Header{},
				map[string]any{"message": tc.sent})
			id, _ := events[len(events)-1].data["conversationId"].(string)
			require.NotEmpty(t, id)
			raw, err := rdb.Get(t.Context(), chatRedisKey(id)).Result()
			require.NoError(t, err)

			var stored struct{ Turns []struct{ Text string } }
			require.NoError(t, json.Unmarshal([]byte(raw), &stored))
			assert.Equal(t, tc.stored, stored.Turns[0].Text)
			assert.Less(t, len(raw), len(tc.stored)+
				strings.Count(tc.stored, "\n")+400, `a new line is "\n"`)
		})
	}
}

// Turns that run at the same moment never share the same room: of two whose
// messages do not fit together, one is refused, and what the other reserved is
// given back when it ends.
func TestTurnsAtTheSameMomentDoNotShareRoom(t *testing.T) {
	const visitor = "198.51.100.1"
	reached, open := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(open) })
	t.Cleanup(letGo)
	reach := sync.OnceFunc(func() { close(reached) })
	fake := &fakeChatAPI{answer: func(w http.ResponseWriter, _ *http.Request) {
		reach()
		<-open
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(textTurnSSE("Ορίστε.")))
	}}
	gw, rdb := newChatGateway(t, fake, fakeDjangoMux(t), quietLogger(),
		func(cfg *config.Config) { cfg.RedisRoomBytes = 36_000 })
	raw, err := json.Marshal(map[string]any{
		"message": strings.Repeat("ώ", 1700)}) // 3,400 bytes, of a share of 6,000
	require.NoError(t, err)
	turn := func() (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPost, gw.URL+"/chat",
			bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Forwarded-For", visitor)
		return http.DefaultClient.Do(req)
	}
	ended := make(chan string, 1)
	go func() {
		resp, err := turn()
		if err != nil {
			ended <- err.Error()
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ended <- string(body)
	}()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the first turn never reached the model")
	}

	time.AfterFunc(5*time.Second, letGo) // a second turn let in would wait too
	second, err := turn()
	letGo()
	require.NoError(t, err)
	require.NoError(t, second.Body.Close())

	assert.Equal(t, http.StatusTooManyRequests, second.StatusCode)
	assert.Contains(t, <-ended, "event: done")
	keys, err := rdb.Keys(t.Context(), chatRedisKey("*")).Result()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	stored, err := rdb.StrLen(t.Context(), keys[0]).Result()
	require.NoError(t, err)
	assert.Equal(t, stored+384, ledger(t, rdb, "ag:room:chat:"+visitor))
}

// A conversation a release before the accounts stored is not this one's: its
// id starts a fresh one, as an ended one's does.
func TestAConversationUnderTheOldKeyIsNotContinued(t *testing.T) {
	fake := &fakeChatAPI{answer: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(textTurnSSE("Ορίστε.")))
	}}
	gw, rdb := newChatGateway(t, fake, fakeDjangoMux(t), quietLogger())
	id := uuid.NewString()
	const old = `{"turns":[{"role":"user","text":"γεια"}]}`
	require.NoError(t, rdb.Set(t.Context(), "ag:demostore:chat:"+id, old,
		time.Hour).Err())

	events := postChatAs(t, gw.URL, http.Header{},
		map[string]any{"message": "κι άλλο", "conversationId": id})

	next, _ := events[len(events)-1].data["conversationId"].(string)
	require.NotEmpty(t, next)
	assert.NotEqual(t, id, next)
	kept, err := rdb.Get(t.Context(), "ag:demostore:chat:"+id).Result()
	require.NoError(t, err)
	assert.JSONEq(t, old, kept)
}
