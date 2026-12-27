package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
)

var (
	// ErrNotFound marks an unknown or expired checkout session.
	ErrNotFound = errors.New("checkout: session not found")
	// ErrLocked marks a session busy with a concurrent mutation.
	ErrLocked = errors.New("checkout: session is busy, retry shortly")
	// ErrUnavailable marks checkout records that could not be read or
	// written: Redis failed, or holds what cannot be decoded. It is the
	// gateway's own store, not the shop's backend, and callers say so.
	ErrUnavailable = errors.New("checkout: records unavailable")
	// ErrSessionChanged marks a save that Redis refused: the stored
	// session is no longer the one this request read (another request
	// stored it since, or it expired). Nothing was written, and what the
	// request holds is stale.
	ErrSessionChanged = errors.New(
		"checkout: this checkout was changed by another request while " +
			"this one ran; read it again before retrying")
	// ErrCartHeld marks a create that Redis refused: another checkout
	// holds the session's cart. Nothing was written.
	ErrCartHeld = errors.New(
		"checkout: the cart is held by another checkout")
	// ErrCompletionInProgress marks a duplicate complete while the first
	// is still running.
	ErrCompletionInProgress = errors.New(
		"checkout: a completion of this checkout is in progress or " +
			"unconfirmed; check its status shortly instead of starting " +
			"another")
	// ErrInvalidIdempotencyKey marks an idempotency key outside
	// ValidIdempotencyKey. Nothing was written.
	ErrInvalidIdempotencyKey = fmt.Errorf(
		"checkout: an idempotency key is 1 to %d visible ASCII "+
			"characters, such as a UUID", MaxIdempotencyKeyLen)
)

const (
	activeTTL   = 30 * time.Minute
	terminalTTL = 24 * time.Hour
	// The order link outlives the session it points at, and by a long
	// way: the UCP order object requires `checkout_id` for
	// reconciliation, and the store keeps sending order events (shipped,
	// delivered) long after the session's 24h. The link must survive for
	// as long as an agent might reasonably ask about an order. It is a
	// few short strings per order, so retention costs almost nothing.
	orderLinkTTL = 365 * 24 * time.Hour

	// lockSteps sizes the session lock, in upstream timeouts: the calls
	// a completion makes under it before its last write of the session.
	// The handler looks the payment up, Flow.admit prices the checkout
	// (its quote, its pay way), reads the pay ways and
	// reserves the stock, and then the completion's own budget runs. A
	// UCP complete that names a checkout's first method prices it once
	// more first (firstMethodFee), and a slow Django can outlast the lock
	// there too.
	// Django cuts each call at one timeout, so a request that holds the
	// lock longer has had a call retried (a GET, after a 5xx or a
	// dropped connection) or writes many cart lines. Its lock lapses
	// then, which costs nothing but the queueing: Save is what keeps a
	// session from being written by two requests.
	lockSteps = 3 + admitPricingSteps + completionSteps

	// admitPricingSteps are the calls Flow.admit's ComputePricing makes
	// for a checkout it admits: one quote (a refused choice quotes again,
	// and is refused), the pay way.
	admitPricingSteps = 2

	// claimDone is the value of a completion key whose order was placed,
	// kept for the session's terminal lifetime so a retried key renders
	// the final state instead of placing a second order.
	claimDone = "done"
)

// Store persists sessions in Redis. Checkout fails closed without Redis:
// correctness beats availability on the money path.
type Store struct {
	rdb *redis.Client
	// timeout is the Django client's, which sizes the lock and the
	// claims and bounds each settle step (Settling).
	timeout  time.Duration
	lockTTL  time.Duration
	claimTTL time.Duration
	// room judges what a caller's checkouts may hold in Redis.
	room *room.Ledger
}

// NewStore sizes the lock and the idempotency claims from the Django
// client's timeout: a claim covers what the lock covers and the write
// that settles it afterwards.
func NewStore(
	rdb *redis.Client, upstreamTimeout time.Duration, ledger *room.Ledger,
) *Store {
	lockTTL := lockSteps * upstreamTimeout
	return &Store{
		rdb: rdb, timeout: upstreamTimeout,
		lockTTL: lockTTL, claimTTL: lockTTL + upstreamTimeout, room: ledger,
	}
}

// sessionKey is versioned with how sessions are written: a pod that
// writes them another way must never share one with a pod of this
// release, so neither reads the other's.
//   - v2: sessions carry a revision and are stored only by
//     compare-and-set (v1 pods wrote them unconditionally).
//   - v3: a session is stored with its cart's record, and every save
//     keeps that record alive (a v2 pod's save would let it expire under
//     a session that still holds the cart).
//   - v4: a session keeps the platform that signed its creation, and
//     only that platform reaches it (a v3 pod knows nothing of that
//     platform, and its save drops it).
//   - v5: a session keeps the expires_at it published, which never
//     moves earlier (a v4 pod knows nothing of it, and its save drops
//     it).
//   - v6: a session keeps the total it showed, which its order is
//     placed at (a v5 pod knows nothing of it, and its save drops it).
//   - v7: every order a session sends names its checkout, which Django
//     answers a repeat with, and a complete resumes a session whose
//     order went unanswered (a v6 pod sends its order without the
//     checkout's id: a resume of its session would place a second one).
//   - v8: a session keeps the cart digest it showed with its total, and
//     its order is placed only from that cart; its delivery is one street
//     line with an address line 2, or a pickup point with no address (a
//     v7 pod knows nothing of the digest, the address line 2 or the
//     point's catalogue entry, and its save drops them, and it reads a
//     one-line street or a pickup without an address as incomplete).
//   - v9: a session keeps the versions of the terms and privacy policy
//     it linked with its total, and its order accepts only those (a v8
//     pod knows nothing of them, and its save drops them, so the session
//     would place no order until it is read again).
func sessionKey(schema, id string) string {
	return "ag:" + schema + ":cs:v9:" + id
}

func lockKey(schema, id string) string {
	return sessionKey(schema, id) + ":lock"
}

// cartKey holds the id of the session that holds a cart: a cart has one
// live checkout. It is a family of its own, outside ag:{schema}:cs:,
// whose keys all belong to one session. cartID is Django's spelling of
// the cart's UUID, the canonical one; an id a caller sent is put in that
// spelling first (CanonicalCartID), so one cart has one record.
func cartKey(schema, cartID string) string {
	return "ag:" + schema + ":checkoutcart:" + cartID
}

// CanonicalCartID is a caller's cart id in the spelling Django gives a
// cart, and false for what is not a UUID. Django reads any spelling of
// a UUID as the same cart.
func CanonicalCartID(id string) (string, bool) {
	u, err := uuid.Parse(id)
	if err != nil {
		return "", false
	}
	return u.String(), true
}

// MaxIdempotencyKeyLen bounds an idempotency key, which ends a Redis key.
// ACP's spec sets it ("max 255 characters"); UCP's sets no maximum.
const MaxIdempotencyKeyLen = 255

// ValidIdempotencyKey is the one rule for an idempotency key on both
// surfaces: 1 to MaxIdempotencyKeyLen visible US-ASCII characters (0x21
// to 0x7E). ACP's spec calls the key an "Opaque string" and recommends a
// UUID v4; UCP's asks for at least 128 bits of entropy, "e.g., UUID v4,
// 22+ char alphanumeric". Both carry it as an Idempotency-Key header.
func ValidIdempotencyKey(key string) bool {
	if key == "" || len(key) > MaxIdempotencyKeyLen {
		return false
	}
	for i := range len(key) {
		if key[i] < '!' || key[i] > '~' {
			return false
		}
	}
	return true
}

func idemKey(schema, id, key string) string {
	return "ag:" + schema + ":idem:" + id + ":" + key
}

func orderLinkKey(schema, orderUUID string) string {
	return "ag:" + schema + ":orderlink:" + orderUUID
}

func NewSession(schema, domain, protocol, cartID string) *Session {
	now := time.Now().UTC()
	return &Session{
		ID:        uuid.NewString(),
		Protocol:  protocol,
		Schema:    schema,
		Domain:    domain,
		Status:    StatusIncomplete,
		CartID:    cartID,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now.Add(activeTTL),
	}
}

// ValidID reports whether id can name a session. Sessions are minted
// with uuid.NewString and keyed by that string, so only that spelling
// can be stored: anything else, another spelling of a UUID included, is
// ErrNotFound before a Redis key is built from it.
func ValidID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// Load reads a session for caller. A session answers only on the
// surface that created it, and one a platform signed the creation of
// only to that platform (Session.Serves): any other is ErrNotFound, as a
// missing one is, and nothing about it is written.
func (st *Store) Load(
	ctx context.Context, schema string, caller Caller, id string,
) (*Session, error) {
	s, err := st.read(ctx, schema, id)
	if err != nil {
		return nil, err
	}
	if !s.Serves(caller) {
		return nil, ErrNotFound
	}
	st.touchCart(ctx, s)
	return s, nil
}

// LoadAnyProtocol reads a session whatever surface created it. It is for
// what reaches a session through a record of the gateway's own rather
// than a caller's id: an order event through its order link, a cart's
// holder through the cart's record.
func (st *Store) LoadAnyProtocol(
	ctx context.Context, schema, id string,
) (*Session, error) {
	s, err := st.read(ctx, schema, id)
	if err != nil {
		return nil, err
	}
	st.touchCart(ctx, s)
	return s, nil
}

func (st *Store) read(ctx context.Context, schema, id string) (*Session, error) {
	if !ValidID(id) {
		return nil, ErrNotFound
	}
	raw, err := st.rdb.Get(ctx, sessionKey(schema, id)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("%w: load: %w", ErrUnavailable, err)
	}
	var s Session
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("%w: corrupt session: %w", ErrUnavailable, err)
	}
	return &s, nil
}

// touchCart counts a read of s as one of its cart's record (TOUCH). A
// session is read by every call on it, its cart's record only by a
// create, so the record's last read follows its session's. The gateway's
// Redis does not evict (noeviction); a record is lost only to a flush or
// a restore, and the session's next save writes it again (saveScript).
// Best effort: the session was read.
func (st *Store) touchCart(ctx context.Context, s *Session) {
	_ = st.rdb.Touch(ctx, cartKey(s.Schema, s.CartID)).Err()
}

// The answers of saveScript.
const (
	saveChanged = iota
	saveStored
	saveCartHeld
	saveLocked
	saveNoRoom
)

// saveScript stores the session ARGV[3], whose id is ARGV[5] and whose
// revision is ARGV[2], in KEYS[1] for ARGV[4] ms while the stored
// session's revision is still ARGV[1], and returns 1. No stored session
// counts as revision "", which only a session never stored has.
// Otherwise it writes nothing and returns 0. It answers with a list: that
// number, and what the answer 4 adds.
//
// KEYS[2] names the session that holds the session's cart, and lives as
// long as that session. A create (ARGV[1] is "") takes it with the
// session, in this one step: when no session holds the cart, or the
// record still names ARGV[6], the holder its caller saw and may replace.
// A cart another session holds is not taken: nothing is written, and the
// answer is 2. A save keeps the record's lifetime the session's, and
// writes the record again where Redis holds none: a record lost on its
// own (a flush or a restore) would leave its session holding the cart
// against nobody.
//
// ARGV[7], when not "", is the marker of the session lock its caller took
// (Claim), whose key is KEYS[3]. While the key holds another's, nothing is
// written and the answer is 3. A lock that lapsed with no one after it does
// not stop the write.
//
// KEYS[4] on are the ledgers of the session's Account, and ARGV[8] is "1"
// while the session is to be counted in them. With ARGV[9] on, the limit of
// each, the session is stored only while they have room for what it grows
// by: else nothing is written, and the answer is 4 and the ms until it fits.
//
// A lifetime of 0 or less is a placed session whose day has passed: it
// is deleted, under the same check, and its cart's record with it.
//
// go-redis sends a command again when its reply was lost: the second run
// finds the revision the first one stored, which no other save can have
// written (or, after a delete, no session), and reports it done.
var saveScript = redis.NewScript(room.Lua + `
local stored = redis.call('GET', KEYS[1])
local holder = redis.call('GET', KEYS[2])
local ended = tonumber(ARGV[4]) <= 0
local revision = ''
local accounts, had, from = {}, 0, 0
for i = 4, #KEYS do
  accounts[i - 3] = KEYS[i]
end
if stored then
  revision = cjson.decode(stored).revision
  had = room_had(stored)
  if had > 0 then
    from = room_slot(KEYS[1])
  end
end
if revision == ARGV[2] then
  return {1}
end
if ended and not stored then
  if holder == ARGV[5] then
    redis.call('DEL', KEYS[2])
  end
  return {1}
end
if revision ~= ARGV[1] then
  return {0}
end
if ARGV[7] ~= '' then
  local lock = redis.call('GET', KEYS[3])
  if lock and lock ~= ARGV[7] then
    return {3}
  end
end
local create = ARGV[1] == ''
if create and holder and holder ~= ARGV[5] and holder ~= ARGV[6] then
  return {2}
end
if ended then
  redis.call('DEL', KEYS[1])
  if holder == ARGV[5] then
    redis.call('DEL', KEYS[2])
  end
  room_move(accounts, from, had, 0, 0)
  return {1}
end
local has = ARGV[8] == '1' and room_cost(ARGV[3]) or 0
if ARGV[9] and has > had then
  local limits = {}
  for i = 9, #ARGV do
    limits[i - 8] = tonumber(ARGV[i])
  end
  local wait = room_wait(accounts, limits, has - had)
  if wait > 0 then
    return {4, wait}
  end
end
redis.call('SET', KEYS[1], ARGV[3], 'PX', ARGV[4])
room_move(accounts, from, had, room_slot(KEYS[1]), has)
if create or not holder then
  redis.call('SET', KEYS[2], ARGV[5], 'PX', ARGV[4])
elseif holder == ARGV[5] then
  redis.call('PEXPIRE', KEYS[2], ARGV[4])
end
return {1}
`)

// CartHolder is who held a cart when HolderOf read it. The zero value
// is a cart no checkout holds.
type CartHolder struct {
	// Session is the checkout the cart's record names. It is nil for a
	// cart without a record, and for a record whose session this release
	// does not read (Unread).
	Session *Session
	// record is the record's value, which Create must still find to give
	// the cart to another session.
	record string
}

// Unread reports a cart whose record names a session that is not stored
// under this release's key while the record lives. That holder is
// unknown, not gone: a session under another key version (a pod of
// another release still serves it while a release that moves the key
// rolls out), or one Redis lost to a flush or a restore, may still place
// an order or have placed one. It holds the cart until the record ends
// with the lifetime its session gave it.
func (h CartHolder) Unread() bool {
	return h.Session == nil && h.record != ""
}

// Free reports whether another checkout may take the cart: no record
// names a holder, or the session it names is canceled or completed. An
// open session keeps its cart, and so does one whose order is being
// placed or awaits its payment, and one this release does not read
// (Unread).
func (h CartHolder) Free() bool {
	if h.Session == nil {
		return h.record == ""
	}
	return h.Session.Terminal()
}

// HolderOf reads the checkout that holds a cart. A record that names
// another session by the time it is read again, after the session it
// first named was not found, is ErrSessionChanged: another create took
// the cart meanwhile, and the caller decides again on it.
func (st *Store) HolderOf(
	ctx context.Context, schema, cartID string,
) (CartHolder, error) {
	key := cartKey(schema, cartID)
	id, err := st.rdb.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return CartHolder{}, nil
	}
	if err != nil {
		return CartHolder{},
			fmt.Errorf("%w: cart holder: %w", ErrUnavailable, err)
	}
	// A cart's holder may be of either protocol: the cart rule is the
	// same on both surfaces.
	s, err := st.LoadAnyProtocol(ctx, schema, id)
	switch {
	case errors.Is(err, ErrNotFound):
		// A session and its record end together (saveScript gives both
		// one lifetime, and every delete of a session takes its record):
		// a record that is gone now ended with its session between the
		// two reads.
		now, err := st.rdb.Get(ctx, key).Result()
		switch {
		case errors.Is(err, redis.Nil):
			return CartHolder{}, nil
		case err != nil:
			return CartHolder{},
				fmt.Errorf("%w: cart holder: %w", ErrUnavailable, err)
		case now != id:
			return CartHolder{}, ErrSessionChanged
		}
		return CartHolder{record: id}, nil
	case err != nil:
		return CartHolder{}, err
	}
	return CartHolder{Session: s, record: id}, nil
}

// Create stores a session that was never stored, and gives it its cart:
// a cart has one live checkout. seen is what the caller read for the
// cart (HolderOf), the zero value for a cart just made. The cart is
// taken only while it is as seen and free (CartHolder.Free); a cart
// another checkout holds, or took since, is ErrCartHeld, and one its Account
// has no room for a *room.FullError; nothing is written.
func (st *Store) Create(
	ctx context.Context, s *Session, seen CartHolder,
) error {
	if !seen.Free() {
		return ErrCartHeld
	}
	return st.store(ctx, s, save{
		write: newWrite(), holder: seen.record, judged: true,
	})
}

// write names one stored state of a session: its revision and the time
// it was stored. Sending one write twice is one write: a second run
// finds its revision stored and reports it done (saveScript).
type write struct {
	revision string
	at       time.Time
}

func newWrite() write {
	return write{revision: uuid.NewString(), at: time.Now().UTC()}
}

// Save stores s over the stored session it was loaded as, and only over
// that one: if another request has stored the session since, or it is
// gone, nothing is written, s is left as it was and the error is
// ErrSessionChanged. Whether the caller still holds the session lock
// plays no part.
func (st *Store) Save(ctx context.Context, s *Session) error {
	return st.put(ctx, s, s.Revision, newWrite())
}

// Room is nil while s, as it is now, could be stored, else a *room.FullError.
// A surface asks before what it does elsewhere for a submission (a cart made
// or written in Django); Create and SaveSubmitted then decide it as they
// store.
func (st *Store) Room(ctx context.Context, s *Session) error {
	raw, err := encode(s)
	if err != nil {
		return err
	}
	err = st.room.Ask(ctx, s.Account, s.Schema, sessionKey(s.Schema, s.ID), raw)
	if err != nil && !errors.As(err, new(*room.FullError)) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

// SaveSubmitted is Save for what a caller submitted, which can make the
// session longer: it is stored only while the session's Account has room, else
// it is a *room.FullError and nothing is written.
func (st *Store) SaveSubmitted(ctx context.Context, s *Session) error {
	return st.store(ctx, s, save{
		over: s.Revision, write: newWrite(), judged: true,
	})
}

// put stores s as w, while stored is the revision Redis holds.
func (st *Store) put(
	ctx context.Context, s *Session, stored string, w write,
) error {
	return st.store(ctx, s, save{over: stored, write: w})
}

// wasStored reads s back after Redis failed put of w: when the stored
// session is w, its reply was lost, and s takes w as put does and nil
// is returned. Otherwise, the read failing included, it returns failed.
func (st *Store) wasStored(
	ctx context.Context, s *Session, w write, failed error,
) error {
	now, err := st.read(ctx, s.Schema, s.ID)
	if err != nil || now.Revision != w.revision {
		return failed
	}
	s.Revision, s.UpdatedAt, s.ExpiresAt = w.revision, w.at, now.ExpiresAt
	return nil
}

// save is how a session is stored: as write, while over is the revision
// Redis holds.
type save struct {
	over  string
	write write
	// holder is, for a create, the cart's record as its caller saw it.
	holder string
	// marker, when not "", is the session lock's as the caller took it:
	// another's is ErrLocked.
	marker string
	// judged: only while the session's Account has room.
	judged bool
}

func (st *Store) store(ctx context.Context, s *Session, how save) error {
	next := *s
	next.Revision = how.write.revision
	next.UpdatedAt = how.write.at
	next.expire(next.UpdatedAt)
	if next.OrderUUID != "" {
		next.Account = room.Account{}
	}
	keys := []string{
		sessionKey(s.Schema, s.ID), cartKey(s.Schema, s.CartID),
		lockKey(s.Schema, s.ID),
	}
	keys = append(keys, s.Account.Keys(s.Schema)...)
	// Zero or less ends a placed session whose day has passed: the
	// script deletes it, under the same check as a write.
	ttl := next.keptUntil(next.UpdatedAt).Sub(next.UpdatedAt).Milliseconds()
	raw, err := encode(&next)
	if err != nil {
		return err
	}
	counted := "0"
	if next.Account != (room.Account{}) {
		counted = "1"
	}
	args := []any{how.over, next.Revision, raw, ttl, s.ID, how.holder,
		how.marker, counted}
	if how.judged && counted == "1" {
		args = append(args, st.room.Limits()...)
	}
	answer, err := saveScript.Run(ctx, st.rdb, keys, args...).Int64Slice()
	if err != nil {
		return fmt.Errorf("%w: save: %w", ErrUnavailable, err)
	}
	switch answer[0] {
	case saveStored:
	case saveCartHeld:
		return ErrCartHeld
	case saveLocked:
		return ErrLocked
	case saveNoRoom:
		return st.room.Refusal(s.Account, answer[1])
	default:
		return ErrSessionChanged
	}
	s.Revision, s.UpdatedAt = next.Revision, next.UpdatedAt
	s.ExpiresAt, s.Account = next.ExpiresAt, next.Account
	return nil
}

// encode is a session as Redis holds it: only ever read back, so a URL's "&"
// is not escaped for HTML to six times its size.
func encode(s *Session) ([]byte, error) {
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, fmt.Errorf("checkout: encode: %w", err)
	}
	return bytes.TrimSuffix(raw.Bytes(), []byte("\n")), nil
}

// Current reports whether s is still the stored session: nil, or
// ErrSessionChanged when another request stored the session since s was
// loaded, or it is gone. It proves nothing about a moment later, which
// only Save does: it is for what a request does elsewhere on a session's
// behalf (a cart write in Django), so that it does none for a session it
// can already see has moved on.
func (st *Store) Current(ctx context.Context, s *Session) error {
	stored, err := st.Load(ctx, s.Schema, s.creator(), s.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		return ErrSessionChanged
	case err != nil:
		return err
	case stored.Revision != s.Revision:
		return ErrSessionChanged
	}
	return nil
}

// discardScript deletes the session in KEYS[1], whose id is ARGV[1], and
// its cart's record in KEYS[2] while that still names it. The other keys are
// the ledgers it is counted in.
var discardScript = redis.NewScript(room.Lua + `
local stored = redis.call('GET', KEYS[1])
local had = room_had(stored)
if had > 0 then
  local accounts = {}
  for i = 3, #KEYS do
    accounts[i - 2] = KEYS[i]
  end
  room_move(accounts, room_slot(KEYS[1]), had, 0, 0)
end
redis.call('DEL', KEYS[1])
if redis.call('GET', KEYS[2]) == ARGV[1] then
  redis.call('DEL', KEYS[2])
end
return 1
`)

// Discard deletes a session that was created and never answered, and
// frees its cart.
func (st *Store) Discard(ctx context.Context, s *Session) error {
	keys := []string{
		sessionKey(s.Schema, s.ID), cartKey(s.Schema, s.CartID),
	}
	keys = append(keys, s.Account.Keys(s.Schema)...)
	if err := discardScript.Run(ctx, st.rdb, keys, s.ID).Err(); err != nil {
		return fmt.Errorf("%w: discard: %w", ErrUnavailable, err)
	}
	return nil
}

// Lock makes the requests on one session take turns: while one holds
// it, another gets ErrLocked. It orders them and protects nothing: the
// lock expires while its holder may still be working, and Save alone
// decides whether a session may be written. An id no session can have is
// ErrNotFound, and no lock is written for it. It reads no session: a
// surface locks the session a caller names with LockSession.
func (st *Store) Lock(
	ctx context.Context, schema, id string,
) (*SessionLock, error) {
	if !ValidID(id) {
		return nil, ErrNotFound
	}
	held, _, err := st.claim(ctx, lockKey(schema, id), st.lockTTL)
	if err != nil {
		return nil, fmt.Errorf("checkout: lock: %w", err)
	}
	if held == nil {
		return nil, ErrLocked
	}
	return &SessionLock{claim: held, release: func() {
		// Best effort: expiry covers a release that fails.
		ctx, cancel := st.Settling(ctx)
		defer cancel()
		_ = held.Release(ctx)
	}}, nil
}

// SessionLock is a session's lock as one request took it. It can lapse
// while the request works, and another request hold it by then.
type SessionLock struct {
	claim   *Claim
	release func()
}

// Release frees the lock, only while this request still holds it.
func (l *SessionLock) Release() { l.release() }

type heldLock struct{}

// Held is ctx for what a request does under l: StoreShown then stores what
// it shows without taking the lock, unless another request has it by now.
func (l *SessionLock) Held(ctx context.Context) context.Context {
	return context.WithValue(ctx, heldLock{}, l)
}

// Settling is the context a request writes what it did on, once its
// caller may have left (a platform that hung up, the server's shutdown
// cut): ctx's values without its cancellation, ended by one settle
// step's bound. Each such write after a completion is one of the settle
// steps CompletionTail counts.
func (st *Store) Settling(ctx context.Context) (
	context.Context, context.CancelFunc,
) {
	return context.WithTimeout(context.WithoutCancel(ctx),
		settleTimeout(st.timeout))
}

// LockSession takes a session's lock for caller and reads the session
// under it. A session the caller may not reach
// (Load), like a missing one, is ErrNotFound, and is read before any
// lock is written: the lock is keyed by the id alone, and a call that
// may not reach the session must not hold it while its own callers need
// it. A session never changes its protocol or its platform, so the read
// under the lock checks again only that the session is still stored.
func (st *Store) LockSession(
	ctx context.Context, schema string, caller Caller, id string,
) (*Session, *SessionLock, error) {
	if _, err := st.Load(ctx, schema, caller, id); err != nil {
		return nil, nil, err
	}
	lock, err := st.Lock(ctx, schema, id)
	if err != nil {
		return nil, nil, err
	}
	s, err := st.Load(ctx, schema, caller, id)
	if err != nil {
		lock.Release()
		return nil, nil, err
	}
	return s, lock, nil
}

// StoreShown stores what a render showed for a session (Session.Shown),
// and never over another request that holds its lock: that request's own
// save would fail. A request that took the lock (SessionLock.Held) stores
// it in one step with a look at who has the lock now. One that did not, a
// read, takes the lock for the write.
// Nothing is stored while another call holds the lock (ErrLocked), or
// when the session was stored since the read loaded it
// (ErrSessionChanged) with something else shown: that call, or a later
// read, stores its own. One stored since showing the same is the read's.
func (st *Store) StoreShown(
	ctx context.Context, caller Caller, read *Session,
) error {
	if l, ok := ctx.Value(heldLock{}).(*SessionLock); ok &&
		l.claim.key == lockKey(read.Schema, read.ID) {
		return st.store(ctx, read, save{
			over: read.Revision, write: newWrite(), marker: l.claim.marker,
		})
	}
	s, lock, err := st.LockSession(ctx, read.Schema, caller, read.ID)
	if err != nil {
		return err
	}
	defer lock.Release()
	stored := s.Shown != nil && read.Shown != nil && s.Shown.same(read.Shown)
	switch {
	case stored:
		// Another read stored the same since.
		return nil
	case s.Revision != read.Revision:
		return ErrSessionChanged
	}
	s.Shown = read.Shown
	return st.Save(ctx, s)
}

// ClaimCompletion makes complete idempotent: the first caller for a key
// gets its claim and places the order; a caller whose key has placed an
// order gets no claim and renders the session's current state; a caller
// whose key another attempt still holds gets ErrCompletionInProgress. A
// key outside ValidIdempotencyKey is ErrInvalidIdempotencyKey, and
// nothing is written for it.
func (st *Store) ClaimCompletion(
	ctx context.Context, schema, id, idempotencyKey string,
) (*Claim, error) {
	if !ValidIdempotencyKey(idempotencyKey) {
		return nil, ErrInvalidIdempotencyKey
	}
	claim, settled, err := st.Claim(ctx,
		idemKey(schema, id, idempotencyKey))
	switch {
	case err != nil:
		return nil, fmt.Errorf("checkout: idempotency: %w", err)
	case claim == nil && settled != claimDone:
		return nil, ErrCompletionInProgress
	}
	return claim, nil
}

// MarkCompleted spends a completion claim after its order was placed,
// and reports whether the key is spent.
func (st *Store) MarkCompleted(ctx context.Context, c *Claim) (bool, error) {
	return c.Settle(ctx, claimDone, terminalTTL)
}

// OrderLink ties an order placed through a checkout to what outlives
// that checkout: its id, the storefront domain the order belongs to, the
// platform's webhook target, and the platform that signed the checkout's
// creation (Session.Platform), the one get_order serves the order to.
type OrderLink struct {
	CheckoutID string `json:"checkoutId"`
	Domain     string `json:"domain"`
	WebhookURL string `json:"webhookUrl,omitempty"`
	Platform   string `json:"platform,omitempty"`
}

// placedKey holds the uuid of the order a completion placed, recorded
// beside its session the moment Django returned it. The session itself
// learns of the order only with the completion's last save, which can
// fail: this record is then how later calls on the session name the
// order (Flow.PlacedOrder). An order event needs none: it names its
// order, and the order link vouches that it is this checkout's.
func placedKey(schema, id string) string {
	return sessionKey(schema, id) + ":order"
}

// IndexOrder records the order the session's completion placed, both
// ways: the order's link to its checkout, which order events, get_order
// and the order webhooks go through, and the order's uuid beside the
// session, kept as long as a placed session is. Each write is attempted
// whatever became of the other.
func (st *Store) IndexOrder(ctx context.Context, s *Session) error {
	link, err := json.Marshal(OrderLink{
		CheckoutID: s.ID, Domain: s.Domain, WebhookURL: s.WebhookURL,
		Platform: s.Platform,
	})
	if err != nil {
		return fmt.Errorf("checkout: encode order link: %w", err)
	}
	return errors.Join(
		st.rdb.Set(ctx, orderLinkKey(s.Schema, s.OrderUUID), link,
			orderLinkTTL).Err(),
		st.rdb.Set(ctx, placedKey(s.Schema, s.ID), s.OrderUUID,
			terminalTTL).Err(),
	)
}

// placedOrder reads the uuid of the order recorded beside a session; ""
// when none is.
func (st *Store) placedOrder(
	ctx context.Context, schema, id string,
) (string, error) {
	uuid, err := st.rdb.Get(ctx, placedKey(schema, id)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: placed order: %w", ErrUnavailable, err)
	}
	return uuid, nil
}

// OrderLinkFor resolves the link for an order, without loading the
// session: the session expires long before the link does, so neither
// get_order nor order-event delivery may require it.
func (st *Store) OrderLinkFor(
	ctx context.Context, schema, orderUUID string,
) (*OrderLink, error) {
	raw, err := st.rdb.Get(ctx, orderLinkKey(schema, orderUUID)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("checkout: order link: %w", err)
	}
	var link OrderLink
	if err := json.Unmarshal([]byte(raw), &link); err != nil {
		return nil, fmt.Errorf("checkout: corrupt order link: %w", err)
	}
	return &link, nil
}
