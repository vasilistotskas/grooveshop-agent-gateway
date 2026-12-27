// Package room keeps what callers leave in the gateway's Redis inside a
// limit. That Redis drops nothing to make room (maxmemory-policy noeviction),
// so a value a caller can cause is counted, from the write that stores it to
// the end of its life, against the room of its caller, of its store and of
// every value of its kind (Account). docs/redis-room.md says what is counted
// and how the pools are sized.
//
// The count is kept by the script that writes the value, in the same step
// (Lua): every pod counts in one place, and no failure comes between the two.
package room

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// Pool is a kind of value with room of its own, which the others cannot take.
type Pool string

const (
	// Guests holds the checkouts of callers without a sign-in.
	Guests Pool = "guests"
	// Customers holds the checkouts of the store's signed-in customers.
	Customers Pool = "customers"
	// Chat holds the conversations of the stores' chat.
	Chat Pool = "chat"
	// Answers holds what the idempotency keys of guests and customers keep. It
	// is kept a day and an open checkout half an hour, so in one pool with the
	// checkouts a day's answers would hold up new ones.
	Answers Pool = "answers"
)

// Account is whose room a value takes. A counted value is a JSON object that
// carries its own as the member `account` (Lua reads it there), so whoever
// writes it next takes it off the right one. The zero value is a value that is
// not counted.
type Account struct {
	Pool Pool `json:"pool"`
	// Caller is who made the value, as httpmw.ClientFrom names it.
	Caller string `json:"caller"`
}

// The shares of a pool's room: one store takes half of it at most, one caller
// a sixth. A caller is an AI app's servers as often as a person.
const (
	storeShare  = 2
	callerShare = 6
)

const (
	// slot is how finely a ledger tells when room comes back: what ends
	// inside one is counted to its end.
	slot = 5 * time.Minute
	// entryOverhead is what a value takes in Redis beside its own bytes: its
	// key and expiry, a checkout's cart record (both about 280 bytes by
	// MEMORY USAGE), and the rounding of its allocations.
	entryOverhead = 384
)

// FullError refuses a value its Account has no room for now. Nothing was
// written.
type FullError struct {
	// RetryAfter is when enough of what the account holds has ended.
	RetryAfter time.Duration
}

func (e *FullError) Error() string {
	return "room: none left now, retry in " + e.RetryAfter.String()
}

// Lua is the ledger, for the scripts that write a counted value to begin with.
// An account's key is a hash of slot (the end of a stretch of slot ms) to the
// bytes that end in it.
//
//   - room_cost(raw): what a value of these bytes is counted as;
//   - room_had(stored): what a stored value, or none, is counted as now;
//   - room_slot(key): the slot in which a key ends;
//   - room_move(accounts, from, had, to, has): counts what was had in slot
//     from as has in slot to, in each account;
//   - room_wait(accounts, limits, grow): 0 when every account has room for
//     grow more bytes, else the ms until it does (a slot, for more than an
//     account ever holds).
//
// Redis's own clock tells the time, so the pods need not agree on it.
var Lua = fmt.Sprintf(`
local SLOT, OVERHEAD = %d, %d
local function room_cost(raw)
  return #raw + OVERHEAD
end
local function room_had(stored)
  if stored and cjson.decode(stored).account then
    return room_cost(stored)
  end
  return 0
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
`, slot.Milliseconds(), entryOverhead)

// Keys are the ledgers a's values are counted in: its caller's, over all
// stores, its store's and its pool's. None for the zero Account.
func (a Account) Keys(schema string) []string {
	if a == (Account{}) {
		return nil
	}
	pool := "ag:room:" + string(a.Pool)
	return []string{
		pool + ":" + a.Caller, "ag:" + schema + ":room:" + string(a.Pool), pool,
	}
}

// Ledger judges values by the room their accounts have left.
type Ledger struct {
	rdb *redis.Client
	// bytes is how much each Pool may hold.
	bytes   int64
	metrics *obs.Metrics
}

// New is the ledger of pools of bytes each. Every pool's refusals are exported
// from the start, at zero, or the first ones would be no increase.
func New(rdb *redis.Client, bytes int64, metrics *obs.Metrics) *Ledger {
	if metrics != nil {
		for _, pool := range []Pool{Guests, Customers, Chat, Answers} {
			metrics.RoomRefusals.WithLabelValues(string(pool))
		}
	}
	return &Ledger{rdb: rdb, bytes: bytes, metrics: metrics}
}

// Limits are the bytes each of an Account's Keys may hold, for a script.
func (l *Ledger) Limits() []any {
	return []any{l.bytes / callerShare, l.bytes / storeShare, l.bytes}
}

// Refusal is a script's room_wait as an error: nil for none, else a
// *FullError, which is counted.
func (l *Ledger) Refusal(a Account, wait int64) error {
	if wait <= 0 {
		return nil
	}
	if l.metrics != nil {
		l.metrics.RoomRefusals.WithLabelValues(string(a.Pool)).Inc()
	}
	return &FullError{RetryAfter: time.Duration(wait) * time.Millisecond}
}

// reserveScript answers room_wait for ARGV[1] in place of the value in KEYS[1],
// whose accounts the keys from the third on are, with the limit of each from
// ARGV[3] on. When there is room it counts what the value grows by at once, and
// notes that in KEYS[2] for ARGV[2] ms. A run whose reply was lost finds its
// note, and counts nothing twice.
var reserveScript = redis.NewScript(Lua + `
if redis.call('EXISTS', KEYS[2]) == 1 then
  return 0
end
local accounts, limits = {}, {}
for i = 3, #KEYS do
  accounts[i - 2], limits[i - 2] = KEYS[i], tonumber(ARGV[i])
end
local grow = room_cost(ARGV[1]) - room_had(redis.call('GET', KEYS[1]))
if grow <= 0 then
  return 0
end
local wait = room_wait(accounts, limits, grow)
if wait > 0 then
  return wait
end
redis.call('SET', KEYS[2], grow, 'PX', ARGV[2])
room_move(accounts, 0, 0, room_slot(KEYS[2]), grow)
return 0
`)

// releaseScript takes what KEYS[1] notes as reserved off the accounts the
// other keys are.
var releaseScript = redis.NewScript(Lua + `
local held = redis.call('GET', KEYS[1])
if not held then
  return 0
end
local accounts = {}
for i = 2, #KEYS do
  accounts[i - 1] = KEYS[i]
end
room_move(accounts, room_slot(KEYS[1]), tonumber(held), 0, 0)
redis.call('DEL', KEYS[1])
return 1
`)

// Reservation is room kept for a value while its caller does the work it is
// the result of. The value is then written, which counts it and is never
// refused, and the reservation released.
type Reservation struct {
	rdb  *redis.Client
	keys []string
}

// Reserve keeps room in a for value under key, in place of what key holds, for
// ttl at most; without room it is a *FullError. It judges a value
// that is stored only after other work, before anything of that is done: a call
// refused for room leaves nothing behind, and calls at the same moment never
// share the same room.
func (l *Ledger) Reserve(
	ctx context.Context, a Account, schema, key string, value []byte,
	ttl time.Duration,
) (*Reservation, error) {
	accounts := a.Keys(schema)
	if accounts == nil {
		return &Reservation{}, nil
	}
	note := "ag:room:reserved:" + uuid.NewString()
	wait, err := reserveScript.Run(ctx, l.rdb,
		append([]string{key, note}, accounts...),
		append([]any{value, ttl.Milliseconds()}, l.Limits()...)...).Int64()
	if err != nil {
		return nil, fmt.Errorf("room: reserve: %w", err)
	}
	if err := l.Refusal(a, wait); err != nil {
		return nil, err
	}
	return &Reservation{rdb: l.rdb, keys: append([]string{note}, accounts...)},
		nil
}

// Release gives the room back. One never released is given back at the end of
// its ttl's slot.
func (r *Reservation) Release(ctx context.Context) error {
	if r.keys == nil {
		return nil
	}
	if err := releaseScript.Run(ctx, r.rdb, r.keys).Err(); err != nil {
		return fmt.Errorf("room: release: %w", err)
	}
	return nil
}

// setScript stores ARGV[1] in KEYS[1] for ARGV[2] ms and counts it in the
// accounts the other keys are.
var setScript = redis.NewScript(Lua + `
local accounts = {}
for i = 2, #KEYS do
  accounts[i - 1] = KEYS[i]
end
local had, from = room_had(redis.call('GET', KEYS[1])), 0
if had > 0 then
  from = room_slot(KEYS[1])
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
room_move(accounts, from, had, room_slot(KEYS[1]), room_cost(ARGV[1]))
return 1
`)

// Set stores value, which carries a, under key for ttl and counts it. It
// judges nothing: Reserve did, before the work the value is the result of.
func (l *Ledger) Set(
	ctx context.Context, a Account, schema, key string, value []byte,
	ttl time.Duration,
) error {
	if err := setScript.Run(ctx, l.rdb,
		append([]string{key}, a.Keys(schema)...), value, ttl.Milliseconds(),
	).Err(); err != nil {
		return fmt.Errorf("room: set: %w", err)
	}
	return nil
}
