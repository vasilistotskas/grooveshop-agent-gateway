package checkout

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// The gateway's Redis drops nothing to make room (maxmemory-policy
// noeviction), so what callers leave in it has a limit: a checkout is
// counted, from the save that stores it to the end of its life, against the
// room of its caller, of its store and of every caller of its kind
// (Account). A new checkout, or one a submission makes longer, is stored only
// while all three have room. A checkout that placed its order is counted no
// more: orders never wait for room.

// Pool is a kind of caller with room of its own, which the others cannot
// take.
type Pool string

const (
	// PoolGuests are the callers without a sign-in.
	PoolGuests Pool = "guests"
	// PoolCustomers are the store's signed-in customers.
	PoolCustomers Pool = "customers"
)

// Account is whose room a checkout takes: its creator's. The zero value takes
// none: a checkout of the store's own platform (ACP, which carries the
// store's token), and one that placed its order.
type Account struct {
	Pool Pool `json:"pool"`
	// Caller is the creator, as httpmw.ClientFrom names it.
	Caller string `json:"caller"`
}

// The shares of a pool's room: one store's checkouts take half of it at
// most, one caller's a sixth. A caller is an AI app's servers as often as a
// person (docs/checkout-room.md has the arithmetic).
const (
	storeShare  = 2
	callerShare = 6
)

const (
	// roomSlot is how finely the ledger tells when room comes back: what
	// ends inside one slot is counted to the slot's end.
	roomSlot = 5 * time.Minute
	// entryOverhead is what a checkout takes in Redis beside its session's
	// own bytes: the two keys, their expiry and its cart's record (about 280
	// bytes by MEMORY USAGE), and the rounding of its allocations.
	entryOverhead = 384
)

// NoRoomError refuses a checkout its Account has no room for now. Nothing
// was written.
type NoRoomError struct {
	// RetryAfter is when enough of what the account holds has ended.
	RetryAfter time.Duration
}

func (e *NoRoomError) Error() string {
	return "checkout: no room for another checkout now, retry in " +
		e.RetryAfter.String()
}

// roomLua is the ledger, shared by the scripts that write a session. An
// account's key is a hash of slot (the end of a stretch of roomSlot ms) to
// the bytes that end in it.
//
//   - room_cost(raw): what a stored session of these bytes is counted as;
//   - room_slot(key): the slot in which a key ends;
//   - room_move(accounts, from, had, to, has): counts what was had in slot
//     from as has in slot to, in each account;
//   - room_wait(accounts, limits, grow): 0 when every account has room for
//     grow more bytes, else the ms until it does (a slot, for more than an
//     account ever holds).
//
// Redis's own clock tells the time, so the pods need not agree on it.
var roomLua = fmt.Sprintf(`
local SLOT, OVERHEAD = %d, %d
local function room_cost(raw)
  return #raw + OVERHEAD
end
local function room_slot(key)
  return math.ceil(redis.call('PEXPIRETIME', key) / SLOT)
end
local function room_move(accounts, from, had, to, has)
  for _, account in ipairs(accounts) do
    if had > 0 and redis.call('HINCRBY', account, from, -had) <= 0 then
      redis.call('HDEL', account, from)
    end
    if has > 0 then
      redis.call('HINCRBY', account, to, has)
      if redis.call('PEXPIRETIME', account) < to * SLOT then
        redis.call('PEXPIREAT', account, to * SLOT)
      end
    end
  end
end
local function room_wait(accounts, limits, grow)
  local clock = redis.call('TIME')
  local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
  local wait = 0
  for i, account in ipairs(accounts) do
    local held, slots, bytes = 0, {}, redis.call('HGETALL', account)
    for j = 1, #bytes, 2 do
      local slot = tonumber(bytes[j])
      if slot * SLOT <= now then
        redis.call('HDEL', account, bytes[j])
      else
        held = held + bytes[j + 1]
        slots[#slots + 1] = {slot, tonumber(bytes[j + 1])}
      end
    end
    table.sort(slots, function(a, b) return a[1] < b[1] end)
    for _, slot in ipairs(slots) do
      if held + grow <= limits[i] then break end
      held = held - slot[2]
      wait = math.max(wait, slot[1] * SLOT - now)
    end
    if held + grow > limits[i] then
      wait = math.max(wait, SLOT)
    end
  end
  return wait
end
`, roomSlot.Milliseconds(), entryOverhead)

// roomKeys are the ledgers a's checkouts are counted in: its caller's, its
// store's and its pool's. None for the zero Account.
func (a Account) roomKeys(schema string) []string {
	if a == (Account{}) {
		return nil
	}
	pool := "ag:room:" + string(a.Pool)
	return []string{
		pool + ":" + a.Caller, "ag:" + schema + ":room:" + string(a.Pool), pool,
	}
}

// roomLimits are the bytes each of roomKeys may hold.
func (st *Store) roomLimits() []any {
	return []any{st.room / callerShare, st.room / storeShare, st.room}
}

// roomScript answers room_wait for a session of ARGV[1]'s bytes in place of
// the one in KEYS[1], whose accounts the other keys are.
var roomScript = redis.NewScript(roomLua + `
local accounts, limits = {}, {}
for i = 2, #KEYS do
  accounts[i - 1], limits[i - 1] = KEYS[i], tonumber(ARGV[i])
end
local stored = redis.call('GET', KEYS[1])
local grow = room_cost(ARGV[1])
if stored then
  grow = grow - room_cost(stored)
end
if grow <= 0 then
  return 0
end
return room_wait(accounts, limits, grow)
`)

// Room is nil while s, as it is now, could be stored, else a *NoRoomError. A
// surface asks before what it does elsewhere for a submission (a cart made
// or written in Django), so that a call refused for room leaves nothing
// behind; Create and SaveSubmitted then decide it as they store.
func (st *Store) Room(ctx context.Context, s *Session) error {
	accounts := s.Account.roomKeys(s.Schema)
	if accounts == nil {
		return nil
	}
	raw, err := encode(s)
	if err != nil {
		return err
	}
	wait, err := roomScript.Run(ctx, st.rdb,
		append([]string{sessionKey(s.Schema, s.ID)}, accounts...),
		append([]any{raw}, st.roomLimits()...)...).Int64()
	if err != nil {
		return fmt.Errorf("%w: room: %w", ErrUnavailable, err)
	}
	return noRoom(wait)
}

// noRoom is a script's wait in ms as an error, nil for none.
func noRoom(wait int64) error {
	if wait <= 0 {
		return nil
	}
	return &NoRoomError{RetryAfter: time.Duration(wait) * time.Millisecond}
}
