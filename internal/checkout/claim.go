package checkout

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
)

// claimPrefix starts the value of a key a request holds; the request's
// own token follows. A settled key holds anything else.
const claimPrefix = "inflight:"

// claimScript gives KEYS[1] to the marker ARGV[1] for ARGV[2] ms when
// nothing holds the key, and returns what the key holds then. go-redis
// sends a command again when its reply was lost: the second run finds
// the first one's marker, which its caller knows as its own.
var claimScript = redis.NewScript(`
redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2])
return redis.call('GET', KEYS[1])
`)

// The answers of settleScript.
const (
	settleOthers = iota
	settleHeld
	settleNoRoom
	settleTooMany
)

// settleScript puts ARGV[2] in KEYS[1] for ARGV[3] ms while the key
// holds the marker ARGV[1], or nothing: a claim that lapsed with no one
// after it. It returns 1 when the key holds ARGV[2] (from this run, from
// one whose reply was lost, or settled alike by another request), and 0
// when the key is another request's and holds something else.
//
// KEYS[3] on are the ledgers of the Account the value carries, with the limit
// of each from ARGV[5] on. The value is then stored only while they have room
// for it (else 2, and the ms until they do) and while KEYS[2], which counts
// such values and ends with the last of them, is under ARGV[4] (else 3): then
// nothing is written. An empty KEYS[2] counts none. A value that takes the
// place of this claim's earlier one is the same one.
var settleScript = redis.NewScript(room.Lua + `
local held = redis.call('GET', KEYS[1])
if held == ARGV[2] then
  return {1}
end
if held and held ~= ARGV[1] then
  return {0}
end
local accounts, limits = {}, {}
for i = 3, #KEYS do
  accounts[i - 2], limits[i - 2] = KEYS[i], tonumber(ARGV[i + 2])
end
if #accounts == 0 then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
  return {1}
end
local had, from, has = 0, 0, room_cost(ARGV[2])
if held and string.sub(held, 1, 1) == '{' then
  had, from = room_had(held), room_slot(KEYS[1])
elseif KEYS[2] ~= '' and
    tonumber(redis.call('GET', KEYS[2]) or '0') >= tonumber(ARGV[4]) then
  return {3}
end
if has > had then
  local wait = room_wait(accounts, limits, has - had)
  if wait > 0 then
    return {2, wait}
  end
end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
room_move(accounts, from, had, room_slot(KEYS[1]), has)
if KEYS[2] ~= '' then
  if had == 0 then
    redis.call('INCR', KEYS[2])
  end
  redis.call('PEXPIRE', KEYS[2], ARGV[3])
end
return {1}
`)

// releaseScript deletes KEYS[1] while it holds the marker ARGV[1].
var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// Claim is a Redis key one request holds while it works: a session's
// lock, or an idempotency key. The claim expires by itself, so its
// request can outlive it and another request can hold the key by then.
// Settle and Release therefore act only on a key that is still this
// claim's, never on the next holder's.
type Claim struct {
	rdb    *redis.Client
	key    string
	marker string
}

// Claim takes an idempotency key for one request. It returns the claim
// when the request holds the key, the value the key was settled with
// when an earlier request finished with it, and neither while another
// request holds it.
func (st *Store) Claim(
	ctx context.Context, key string,
) (claim *Claim, settled string, err error) {
	return st.claim(ctx, key, st.claimTTL)
}

func (st *Store) claim(
	ctx context.Context, key string, ttl time.Duration,
) (*Claim, string, error) {
	c := &Claim{
		rdb: st.rdb, key: key, marker: claimPrefix + uuid.NewString(),
	}
	held, err := claimScript.Run(ctx, st.rdb, []string{key},
		c.marker, ttl.Milliseconds()).Text()
	switch {
	case err != nil:
		return nil, "", err
	case held == c.marker:
		return c, "", nil
	case strings.HasPrefix(held, claimPrefix):
		return nil, "", nil
	}
	return nil, held, nil
}

// ErrClaimLapsed marks a claim whose request outlived it: another request
// holds the key, or has settled it, and nothing was written.
var ErrClaimLapsed = errors.New(
	"checkout: the claim lapsed and another request has the key")

// ErrNotKept marks a value there is no room to keep: its Account's is taken, or
// as many are kept as may be. Nothing was written, and the claim is held still.
var ErrNotKept = errors.New("checkout: no room to keep the answer")

// counted is what a settled value is counted in.
type counted struct {
	// ledgers are its Account's, and limits what each may hold: none for a
	// value that is not counted.
	ledgers []string
	limits  []any
	// tally counts the values settled like it, of which there may be most:
	// empty for a value there may be any number of.
	tally string
	most  int
}

// Settle replaces what the claim holds with value, kept for ttl. It is nil
// when the key holds value, and ErrClaimLapsed when another request has the
// key.
func (c *Claim) Settle(
	ctx context.Context, value string, ttl time.Duration,
) error {
	_, err := c.settle(ctx, value, ttl, counted{})
	return err
}

// settle is Settle for a value counted in in: ErrNotKept when as many are kept
// as may be. The script's wait says until when the ledgers have no room
// (settleNoRoom), for its caller to count the refusal.
func (c *Claim) settle(
	ctx context.Context, value string, ttl time.Duration, in counted,
) (wait int64, err error) {
	answer, err := settleScript.Run(ctx, c.rdb,
		append([]string{c.key, in.tally}, in.ledgers...),
		append([]any{c.marker, value, ttl.Milliseconds(), in.most},
			in.limits...)...).Int64Slice()
	if err != nil {
		return 0, err
	}
	switch answer[0] {
	case settleOthers:
		return 0, ErrClaimLapsed
	case settleNoRoom:
		return answer[1], nil
	case settleTooMany:
		return 0, ErrNotKept
	}
	c.marker = value
	return 0, nil
}

// Release frees the key for the next request, if the claim still holds
// it.
func (c *Claim) Release(ctx context.Context) error {
	return releaseScript.Run(ctx, c.rdb, []string{c.key}, c.marker).Err()
}
