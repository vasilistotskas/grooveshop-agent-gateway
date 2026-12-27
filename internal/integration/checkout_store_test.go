//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
)

// testRoom is the room of the stores the tests make, as in production
// (REDIS_ROOM_BYTES).
const testRoom = 20 << 20

func testLedger(rdb *redis.Client) *room.Ledger {
	return room.New(rdb, testRoom, nil)
}

// storeTimeout is the upstream timeout the store tests size their locks
// and claims from.
const storeTimeout = 5 * time.Second

func startStore(t *testing.T) (*checkout.Store, *redis.Client) {
	t.Helper()
	rdb := startRedis(t)
	return checkout.NewStore(rdb, storeTimeout, testLedger(rdb)), rdb
}

// newSession is a session on a cart of its own.
func newSession() *checkout.Session {
	return checkout.NewSession("demostore", "shop.test",
		checkout.ProtocolUCP, uuid.NewString())
}

// sentTwice, while on, makes Redis run each script twice and hands back
// the second reply: what a caller reads when the first reply was lost
// and go-redis sent the command again. A script Redis does not know yet
// (the error to EVALSHA that makes go-redis send EVAL) ran no time, and
// is not run again.
type sentTwice struct {
	on atomic.Bool
	// scripts counts the scripts that ran twice.
	scripts atomic.Int32
}

func (*sentTwice) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *sentTwice) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		script := cmd.Name() == "evalsha" || cmd.Name() == "eval"
		if !script || !h.on.Load() {
			return next(ctx, cmd)
		}
		if err := next(ctx, cmd); err != nil {
			return err
		}
		h.scripts.Add(1)
		return next(ctx, cmd)
	}
}

func (*sentTwice) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

// during runs one store call with its script sent twice.
func (h *sentTwice) during(t *testing.T, call func()) {
	t.Helper()
	before := h.scripts.Load()
	h.on.Store(true)
	call()
	h.on.Store(false)
	require.Equal(t, before+1, h.scripts.Load(),
		"the call's script must have run twice")
}

// A caller touching an unpaid placed checkout must not keep it alive: it reads
// its order past the limit on a guest's uuid.
func TestPlacedSessionCannotBeKeptAlive(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)

	s := newSession()
	s.Status = checkout.StatusRequiresEscalation
	// Placed a day ago, less five minutes: the expiry it published
	// then has passed with it.
	s.PlacedAt = time.Now().Add(-24*time.Hour + 5*time.Minute)
	s.ExpiresAt = s.PlacedAt
	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
	ttl, err := rdb.TTL(ctx, sessionRedisKey(s.ID)).Result()
	require.NoError(t, err)
	assert.Positive(t, ttl)
	assert.LessOrEqual(t, ttl, 5*time.Minute)

	s.PlacedAt = time.Now().Add(-24 * time.Hour)
	s.ExpiresAt = s.PlacedAt
	require.NoError(t, store.Save(ctx, s))
	_, err = store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	assert.ErrorIs(t, err, checkout.ErrNotFound)
}

// The save that ends a placed session past its day is a save like any
// other: it deletes only the session its caller read. A request that
// holds an earlier revision, and whose clock says the day has passed,
// deletes nothing of what another request stored since.
func TestAnEndedSessionIsDeletedOnlyOverTheSessionItsCallerRead(
	t *testing.T,
) {
	ctx := t.Context()
	store, _ := startStore(t)
	s := newSession()
	s.Status = checkout.StatusRequiresEscalation
	s.PlacedAt = time.Now().Add(-23 * time.Hour)
	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
	stale, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	current, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	current.Status = checkout.StatusCompleted
	require.NoError(t, store.Save(ctx, current))

	stale.PlacedAt = time.Now().Add(-25 * time.Hour)
	require.ErrorIs(t, store.Save(ctx, stale), checkout.ErrSessionChanged)
	kept, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	assert.Equal(t, checkout.StatusCompleted, kept.Status)
	assert.Equal(t, current.Revision, kept.Revision)

	current.PlacedAt = time.Now().Add(-25 * time.Hour)
	current.ExpiresAt = current.PlacedAt
	require.NoError(t, store.Save(ctx, current))
	_, err = store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	assert.ErrorIs(t, err, checkout.ErrNotFound)
}

// Current tells a request whether the session it holds is still the
// stored one, before it acts elsewhere on the session's behalf.
func TestCurrentIsTheStoredRevision(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	s := newSession()
	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
	held, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	require.NoError(t, store.Current(ctx, held))

	require.NoError(t, store.Save(ctx, s))
	require.ErrorIs(t, store.Current(ctx, held), checkout.ErrSessionChanged)
	require.NoError(t, store.Current(ctx, s))

	require.NoError(t, rdb.Del(ctx, sessionRedisKey(s.ID)).Err())
	assert.ErrorIs(t, store.Current(ctx, s), checkout.ErrSessionChanged)
}

// A save writes only over the session its caller read. Two requests that
// read one session cannot both store it, whatever became of the lock:
// the second is refused, and its session is left as it was.
func TestSaveWritesOnlyOverTheSessionItRead(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	load := func(t *testing.T, s *checkout.Session) *checkout.Session {
		t.Helper()
		got, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
		require.NoError(t, err)
		return got
	}

	t.Run("the second of two saves is refused", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		first, second := load(t, s), load(t, s)
		first.Buyer.Email = "first@example.test"
		require.NoError(t, store.Save(ctx, first))

		second.Buyer.Email = "second@example.test"
		stale := *second
		require.ErrorIs(t, store.Save(ctx, second),
			checkout.ErrSessionChanged)

		assert.Equal(t, stale, *second, "a refused save changes nothing")
		assert.Equal(t, "first@example.test", load(t, s).Buyer.Email)
		// The winner keeps writing, each save over its own last one.
		first.Buyer.Phone = "+306900000000"
		require.NoError(t, store.Save(ctx, first))
		assert.Equal(t, first.Revision, load(t, s).Revision)
	})

	// Saves in one clock tick, or stamped by two pods' clocks, would look
	// alike by time. The revision tells them apart.
	t.Run("a session is told apart by its revision, not its time",
		func(t *testing.T) {
			s := newSession()
			require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
			stale := load(t, s)
			require.NoError(t, store.Save(ctx, load(t, s)))
			// The later save, stamped with the stale one's time.
			stored := load(t, s)
			require.NotEqual(t, stale.Revision, stored.Revision)
			stored.UpdatedAt = stale.UpdatedAt
			raw, err := json.Marshal(stored)
			require.NoError(t, err)
			require.NoError(t, rdb.Set(ctx, sessionRedisKey(s.ID), raw,
				redis.KeepTTL).Err())

			assert.ErrorIs(t, store.Save(ctx, stale),
				checkout.ErrSessionChanged)
		})

	t.Run("a session that is gone is not stored again", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		require.NoError(t, rdb.Del(ctx, sessionRedisKey(s.ID)).Err())

		require.ErrorIs(t, store.Save(ctx, s), checkout.ErrSessionChanged)

		_, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
		assert.ErrorIs(t, err, checkout.ErrNotFound)
	})

	t.Run("a stored session is not created again", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		again := *s
		again.Buyer.Email = "again@example.test"

		require.ErrorIs(t, store.Create(ctx, &again, checkout.CartHolder{}),
			checkout.ErrSessionChanged)

		assert.Empty(t, load(t, s).Buyer.Email)
	})

	t.Run("a discarded session is gone", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		require.NoError(t, store.Discard(ctx, s))
		_, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
		assert.ErrorIs(t, err, checkout.ErrNotFound)
	})
}

// A save recognises its own earlier run by the revision that run stored,
// and by nothing else. Another request that read the same state and
// saves the same content in the same instant writes the same bytes but
// for its revision: finding those stored is not finding one's own write.
func TestSaveDoesNotTakeAnotherWritersTwinForItsOwn(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	s := newSession()
	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
	key := sessionRedisKey(s.ID)
	twinned := false
	rdb.AddHook(redisStep(func(cmd redis.Cmder) error {
		if twinned || !savesKey(cmd, key) {
			return nil
		}
		twinned = true
		mine := scriptArg(cmd, saveRevision).(string)
		session := string(scriptArg(cmd, saveSession).([]byte))
		twin := strings.Replace(session, mine, uuid.NewString(), 1)
		require.NotEqual(t, session, twin)
		return rdb.Set(ctx, key, twin, redis.KeepTTL).Err()
	}))

	s.Status = checkout.StatusCompleteInProgress
	require.ErrorIs(t, store.Save(ctx, s), checkout.ErrSessionChanged)
	require.True(t, twinned)
}

// How long a stored session lives, by what it is. An open one lives half
// an hour from each save, and so does one canceled without an order. One
// that may have an order is
// kept a day: while it is held a caller is told what became of the
// checkout and a payment event finds it, and once it is gone its id is
// only "not found". A placed one ends a day after it was placed.
func TestSessionLifetimeByStatus(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	const day, halfHour = 24 * time.Hour, 30 * time.Minute
	for status, want := range map[checkout.Status]time.Duration{
		checkout.StatusIncomplete:         halfHour,
		checkout.StatusReadyForComplete:   halfHour,
		checkout.StatusCompleteInProgress: halfHour,
		checkout.StatusRequiresEscalation: day - time.Hour,
		checkout.StatusCompleted:          day - time.Hour,
		checkout.StatusCanceled:           halfHour,
	} {
		t.Run(string(status), func(t *testing.T) {
			s := newSession()
			require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
			s.Status = status
			if status == checkout.StatusRequiresEscalation ||
				status == checkout.StatusCompleted {
				s.PlacedAt = time.Now().Add(-time.Hour)
			}
			require.NoError(t, store.Save(ctx, s))
			ttl, err := rdb.PTTL(ctx, sessionRedisKey(s.ID)).Result()
			require.NoError(t, err)
			assert.InDelta(t, want.Seconds(), ttl.Seconds(), 5)
		})
	}

	// A session just marked in progress has an open one's half hour:
	// nothing was sent for it yet. Once its order went unanswered, an
	// order may exist, and it is kept the day.
	t.Run("an order that went unanswered", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		s.Status = checkout.StatusCompleteInProgress
		s.Unconfirmed = true
		require.NoError(t, store.Save(ctx, s))
		ttl, err := rdb.PTTL(ctx, sessionRedisKey(s.ID)).Result()
		require.NoError(t, err)
		assert.InDelta(t, day.Seconds(), ttl.Seconds(), 5)
	})
}

// A session an older release stored lives under that release's key.
// This one neither reads it nor writes it: the two never share a
// session.
func TestSessionUnderTheOldKeyIsNotThisStores(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	s := newSession()
	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
	raw, err := rdb.Get(ctx, sessionRedisKey(s.ID)).Result()
	require.NoError(t, err)
	oldKey := "ag:demostore:cs:" + s.ID
	require.NoError(t, rdb.Rename(ctx, sessionRedisKey(s.ID), oldKey).Err())

	_, err = store.LoadAnyProtocol(ctx, s.Schema, s.ID)
	require.ErrorIs(t, err, checkout.ErrNotFound)
	require.ErrorIs(t, store.Save(ctx, s), checkout.ErrSessionChanged)
	kept, err := rdb.Get(ctx, oldKey).Result()
	require.NoError(t, err)
	assert.Equal(t, raw, kept)
}

// go-redis sends a command again when its reply was lost. The first run
// did the work, so the second must report it done: a save answered
// "changed", or a lock answered "busy", by its own first run would fail
// a request that held everything it needed.
func TestACommandSentTwiceIsAnsweredAsDone(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	twice := new(sentTwice)
	rdb.AddHook(twice)

	t.Run("a save", func(t *testing.T) {
		s := newSession()
		var err error
		twice.during(t, func() {
			err = store.Create(ctx, s, checkout.CartHolder{})
		})
		require.NoError(t, err, "create")
		s.Buyer.Email = "saved@example.test"
		twice.during(t, func() { err = store.Save(ctx, s) })
		require.NoError(t, err, "save")
		stored, err := store.LoadAnyProtocol(ctx, s.Schema, s.ID)
		require.NoError(t, err)
		assert.Equal(t, s.Revision, stored.Revision)
		assert.Equal(t, "saved@example.test", stored.Buyer.Email)
	})

	// The save of a placed session past its day deletes it. Its second
	// run finds no session, which is what the first one left.
	t.Run("the save that ends a session", func(t *testing.T) {
		s := newSession()
		s.Status = checkout.StatusCompleted
		s.PlacedAt = time.Now().Add(-time.Hour)
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		s.PlacedAt = time.Now().Add(-25 * time.Hour)
		s.ExpiresAt = s.PlacedAt
		var err error
		twice.during(t, func() { err = store.Save(ctx, s) })
		require.NoError(t, err)
		_, err = store.LoadAnyProtocol(ctx, s.Schema, s.ID)
		assert.ErrorIs(t, err, checkout.ErrNotFound)
	})

	t.Run("a lock", func(t *testing.T) {
		s := newSession()
		var lock *checkout.SessionLock
		var err error
		twice.during(t, func() {
			lock, err = store.Lock(ctx, s.Schema, s.ID)
		})
		require.NoError(t, err)
		twice.during(t, lock.Release)
		held, err := rdb.Exists(ctx, lockRedisKey(s.ID)).Result()
		require.NoError(t, err)
		assert.Zero(t, held, "the lock was released")
	})

	t.Run("a claim", func(t *testing.T) {
		var claim *checkout.Claim
		var err error
		twice.during(t, func() {
			claim, _, err = store.Claim(ctx,
				"ag:demostore:acp:idem:test:claim-twice")
		})
		require.NoError(t, err)
		assert.NotNil(t, claim, "the claim's own first run held the key")
	})

	t.Run("a settled claim", func(t *testing.T) {
		claim, _, err := store.Claim(ctx,
			"ag:demostore:acp:idem:test:settle-twice")
		require.NoError(t, err)
		require.NotNil(t, claim)
		var recorded bool
		twice.during(t, func() {
			recorded, err = claim.Settle(ctx, "record", time.Minute)
		})
		require.NoError(t, err)
		assert.True(t, recorded)
	})
}

// The lock makes requests on one session take turns. It expires by
// itself, and a request that outlived it must not release the lock of
// the request that took it next.
func TestLock(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	s := newSession()

	first, err := store.Lock(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	_, err = store.Lock(ctx, s.Schema, s.ID)
	require.ErrorIs(t, err, checkout.ErrLocked)

	// Eight upstream timeouts: what a completion does under it.
	ttl, err := rdb.PTTL(ctx, lockRedisKey(s.ID)).Result()
	require.NoError(t, err)
	assert.InDelta(t, (8 * storeTimeout).Seconds(), ttl.Seconds(), 2)

	// The lock lapses and another request takes it.
	require.NoError(t, rdb.Del(ctx, lockRedisKey(s.ID)).Err())
	next, err := store.Lock(ctx, s.Schema, s.ID)
	require.NoError(t, err)
	first.Release()
	_, err = store.Lock(ctx, s.Schema, s.ID)
	require.ErrorIs(t, err, checkout.ErrLocked,
		"the first holder released the next one's lock")

	next.Release()
	again, err := store.Lock(ctx, s.Schema, s.ID)
	require.NoError(t, err, "a released lock is free")
	again.Release()
}

// An idempotency key is held by one request at a time, and a request
// that ran past its claim neither settles nor releases the key of the
// request that holds it now.
func TestClaim(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	const prefix = "ag:demostore:acp:idem:test:"
	// held reports who has key: a claim, a settled value, or neither.
	held := func(t *testing.T, key string) (bool, string) {
		t.Helper()
		claim, settled, err := store.Claim(ctx, key)
		require.NoError(t, err)
		return claim != nil, settled
	}

	t.Run("one request holds a key until it settles it", func(t *testing.T) {
		key := prefix + "settled"
		claim, _, err := store.Claim(ctx, key)
		require.NoError(t, err)
		require.NotNil(t, claim)
		ttl, err := rdb.PTTL(ctx, key).Result()
		require.NoError(t, err)
		assert.InDelta(t, (9 * storeTimeout).Seconds(), ttl.Seconds(), 2)

		claimed, settled := held(t, key)
		assert.False(t, claimed, "a second request claimed a held key")
		assert.Empty(t, settled)

		recorded, err := claim.Settle(ctx, "record", time.Hour)
		require.NoError(t, err)
		assert.True(t, recorded)
		claimed, settled = held(t, key)
		assert.False(t, claimed)
		assert.Equal(t, "record", settled)
		ttl, err = rdb.PTTL(ctx, key).Result()
		require.NoError(t, err)
		assert.InDelta(t, time.Hour.Seconds(), ttl.Seconds(), 2)
	})

	t.Run("a released key is free", func(t *testing.T) {
		key := prefix + "released"
		claim, _, err := store.Claim(ctx, key)
		require.NoError(t, err)
		require.NoError(t, claim.Release(ctx))
		claimed, _ := held(t, key)
		assert.True(t, claimed)
	})

	t.Run("a lapsed claim does not settle the next holder's key",
		func(t *testing.T) {
			key := prefix + "settle-lost"
			lapsed, _, err := store.Claim(ctx, key)
			require.NoError(t, err)
			require.NoError(t, rdb.Del(ctx, key).Err())
			holder, _, err := store.Claim(ctx, key)
			require.NoError(t, err)
			require.NotNil(t, holder)

			recorded, err := lapsed.Settle(ctx, "lapsed", time.Hour)
			require.NoError(t, err)
			assert.False(t, recorded)
			claimed, settled := held(t, key)
			assert.False(t, claimed)
			assert.Empty(t, settled, "the holder's claim was written over")

			// Nor its record, once the holder settled.
			recorded, err = holder.Settle(ctx, "holder", time.Hour)
			require.NoError(t, err)
			require.True(t, recorded)
			recorded, err = lapsed.Settle(ctx, "lapsed", time.Hour)
			require.NoError(t, err)
			assert.False(t, recorded)
			require.NoError(t, lapsed.Release(ctx))
			_, settled = held(t, key)
			assert.Equal(t, "holder", settled)
		})

	t.Run("a lapsed claim does not release the next holder's key",
		func(t *testing.T) {
			key := prefix + "release-lost"
			lapsed, _, err := store.Claim(ctx, key)
			require.NoError(t, err)
			require.NoError(t, rdb.Del(ctx, key).Err())
			holder, _, err := store.Claim(ctx, key)
			require.NoError(t, err)
			require.NotNil(t, holder)

			require.NoError(t, lapsed.Release(ctx))

			claimed, _ := held(t, key)
			assert.False(t, claimed, "the holder's claim was released")
		})

	// What the request did still stands, and no one else has the key:
	// it is settled, so the next request with it is a replay.
	t.Run("a lapsed claim no one took is still settled", func(t *testing.T) {
		key := prefix + "settle-late"
		lapsed, _, err := store.Claim(ctx, key)
		require.NoError(t, err)
		require.NoError(t, rdb.Del(ctx, key).Err())

		recorded, err := lapsed.Settle(ctx, "late", time.Hour)
		require.NoError(t, err)
		assert.True(t, recorded)
		_, settled := held(t, key)
		assert.Equal(t, "late", settled)
	})
}

// A read stores the total it showed only under the free lock, over the
// state it read, and nothing but that total: a call holding the lock
// keeps it, and a session stored since is not written over.
func TestAReadStoresTheTotalItShowedOnlyUnderTheFreeLock(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	caller := checkout.Caller{Protocol: checkout.ProtocolUCP}
	stored := func(t *testing.T, s *checkout.Session) *checkout.Session {
		t.Helper()
		got, err := store.Load(ctx, s.Schema, caller, s.ID)
		require.NoError(t, err)
		return got
	}
	shown := &checkout.Shown{
		Total:      django.ExpectedTotal{Amount: 4200, Currency: "EUR"},
		CartDigest: "digest",
	}

	t.Run("free", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		read := stored(t, s)
		read.Shown = shown
		read.Buyer.FirstName = "not stored by a read"

		require.NoError(t, store.StoreShown(ctx, caller, read))

		got := stored(t, s)
		assert.Equal(t, shown, got.Shown)
		assert.Empty(t, got.Buyer.FirstName, "nothing but the total")
		_, err := store.Lock(ctx, s.Schema, s.ID)
		require.NoError(t, err, "the read released the lock")
	})

	t.Run("held by another call", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		read := stored(t, s)
		lock, err := store.Lock(ctx, s.Schema, s.ID)
		require.NoError(t, err)
		defer lock.Release()
		read.Shown = shown

		require.ErrorIs(t, store.StoreShown(ctx, caller, read),
			checkout.ErrLocked)
		assert.Nil(t, stored(t, s).Shown)
	})

	// A request stores under the lock it took, also once it lapsed, but
	// never over the request that has it by then: that one's save would
	// find the session changed.
	t.Run("by the request that took the lock", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		s, lock, err := store.LockSession(ctx, s.Schema, caller, s.ID)
		require.NoError(t, err)
		held := lock.Held(ctx)
		s.Shown = shown
		require.NoError(t, store.StoreShown(held, caller, s))
		assert.Equal(t, shown, stored(t, s).Shown)

		require.NoError(t, rdb.Del(ctx, lockRedisKey(s.ID)).Err())
		lapsed := *shown
		lapsed.CartDigest = "nobody has the lock"
		s.Shown = &lapsed
		require.NoError(t, store.StoreShown(held, caller, s))

		next, err := store.Lock(ctx, s.Schema, s.ID)
		require.NoError(t, err)
		defer next.Release()
		revision := stored(t, s).Revision
		s.Shown = shown
		require.ErrorIs(t, store.StoreShown(held, caller, s),
			checkout.ErrLocked)
		assert.Equal(t, revision, stored(t, s).Revision)
		assert.Equal(t, &lapsed, stored(t, s).Shown)
	})

	t.Run("stored since the read", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		read := stored(t, s)
		require.NoError(t, store.Save(ctx, stored(t, s)))
		read.Shown = shown

		require.ErrorIs(t, store.StoreShown(ctx, caller, read),
			checkout.ErrSessionChanged)
		assert.Nil(t, stored(t, s).Shown)
	})

	t.Run("stored since with the same total", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		first, second := stored(t, s), stored(t, s)
		first.Shown, second.Shown = shown, shown
		require.NoError(t, store.StoreShown(ctx, caller, first))

		require.NoError(t, store.StoreShown(ctx, caller, second),
			"another read stored the same total: nothing to refuse")
		assert.Equal(t, shown, stored(t, s).Shown)
	})

	t.Run("stored since with the same total of another cart", func(t *testing.T) {
		s := newSession()
		require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
		first, second := stored(t, s), stored(t, s)
		other := *shown
		other.CartDigest = "another cart"
		first.Shown, second.Shown = shown, &other
		require.NoError(t, store.StoreShown(ctx, caller, first))

		require.ErrorIs(t, store.StoreShown(ctx, caller, second),
			checkout.ErrSessionChanged,
			"the same total of another cart is not what was stored")
		assert.Equal(t, shown, stored(t, s).Shown)
	})
}
