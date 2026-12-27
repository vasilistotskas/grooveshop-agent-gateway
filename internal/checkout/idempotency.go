package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// The idempotency keys of both surfaces: one record and one rule. A call
// takes its key before it reads a checkout, keeps its answer against it
// when the answer is final, and frees it when the answer asks for the same
// call again. Which of its answers are final is the only thing a surface
// decides (acp.keptAgainstKey, mcpsrv.nextAfter). docs/idempotency.md lists
// the cases.

const (
	// keptAnswerTTL is how long a key keeps its answer: the least both
	// specifications ask for (ACP §6.6; UCP signatures.md, "Minimum 24
	// hours").
	keptAnswerTTL = 24 * time.Hour
	// keyVersion versions the records: bump it when their shape, the
	// fingerprint or the rule changes, so a record a pod of another
	// release wrote is a miss, never misread.
	//   - v4: one family for both surfaces, whose UCP keys keep refusals
	//     (v3 were ACP's own; UCP's only said that an order was placed).
	keyVersion = "v4"
)

// The operations a key is scoped to.
const (
	OperationCreate   = "create"
	OperationUpdate   = "update"
	OperationComplete = "complete"
	OperationCancel   = "cancel"
)

// RefusalKept ends the text of a refusal its key keeps. The text may name a
// condition that changes (stock, an unpaid order, missing data), and the
// same call with the same key is answered this refusal whatever has changed
// since.
const RefusalKept = " This idempotency key keeps this answer for 24 " +
	"hours: send a new attempt with a new key."

// mostKept is how many answers the keys of one checkout keep to calls that
// changed nothing: far more attempts than a buyer's corrections take.
const mostKept = 20

// KeyedCall is a state-changing call and the key it came with. A key is scoped
// to its caller and its operation: the same key from another caller or on
// another operation is another call. On another checkout it is another payload
// of a platform that signed (UCP: "Per-client, per-operation type"), whose
// fingerprint names the checkout. ACP scopes a key to its endpoint, and
// callers that did not sign cannot be told apart: there the checkout is part
// of the scope.
type KeyedCall struct {
	Schema string
	// Caller is the surface, and the platform whose signature the call
	// carried.
	Caller    Caller
	Operation string
	// Session is the checkout the call names; empty for a create.
	Session string
	Key     string
	// Fingerprint is the call's payload (Fingerprint).
	Fingerprint string
}

// LogValue names the call in a log line, without its key.
func (c KeyedCall) LogValue() slog.Value {
	return slog.GroupValue(slog.String("operation", c.Operation),
		slog.String("session", c.Session))
}

// redisKey is where the call's record is. The key itself comes last, hashed:
// a platform makes it, of up to 255 characters, and the room a record takes is
// counted for a name of one length.
func (c KeyedCall) redisKey() string {
	caller := c.Caller.Protocol
	if c.Caller.Platform != "" {
		caller += "@" + hashed([]byte(c.Caller.Platform))
	}
	scope := c.Operation
	if c.Session != "" && c.Caller.Platform == "" {
		scope += ":" + c.Session
	}
	return c.family() + caller + ":" + scope + ":" + hashed([]byte(c.Key))
}

func (c KeyedCall) family() string {
	return "ag:" + c.Schema + ":idem:" + keyVersion + ":"
}

// Mark names the call in the session it changes (Session.AppliedBy). The
// key is the platform's, so it is stored hashed.
func (c KeyedCall) Mark() string {
	return hashed([]byte(c.redisKey() + "\n" + c.Fingerprint))
}

func hashed(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Fingerprint identifies a call's JSON payload under ACP's request
// equivalence (§6.2: "semantic JSON equality of the request body only").
// Decoded into plain values and encoded again, an object's members come out
// sorted and every number as a double, so key order and "1.0" against "1"
// make no difference, while null stays apart from an absent member and an
// array keeps its order. RFC 8785, which that spec suggests, compares
// numbers as doubles too. A payload that is absent (nil) has a fingerprint
// of its own.
//
// UCP's REST text compares the hash of the raw body. An MCP call's body
// holds a JSON-RPC id that is new for every request, so a retry never has
// the same bytes: its payload is the tool's arguments.
func Fingerprint(raw []byte) (string, error) {
	if raw == nil {
		return hashed(nil), nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return hashed(canonical), nil
}

// keyRecord is what a key holds once its call was answered.
type keyRecord struct {
	Request string          `json:"request"`
	Answer  json.RawMessage `json:"answer"`
	// Account is whose room the record takes, read by room.Lua.
	Account room.Account `json:"account,omitzero"`
	// OpenUntil is until when the call may keep another answer in this one's
	// place (HeldKey.Fence); zero for the answer the call gave.
	OpenUntil time.Time `json:"openUntil,omitzero"`
}

// KeyState is what a call finds its key to be.
type KeyState int

const (
	// KeyBusy: another call holds the key and has not answered yet.
	KeyBusy KeyState = iota
	// KeyTaken: this call holds the key (TakenKey.Held) and runs.
	KeyTaken
	// KeyAnswered: the same call was answered (TakenKey.Answer).
	KeyAnswered
	// KeyReused: the key was answered for another payload.
	KeyReused
)

// TakenKey is what TakeKey found.
type TakenKey struct {
	State  KeyState
	Held   *HeldKey
	Answer json.RawMessage
}

// TakeKey takes the call's key, before anything else the call reads or
// writes. An error is ErrUnavailable: the call must not run, since whether
// it ran before is not known.
func (st *Store) TakeKey(ctx context.Context, c KeyedCall) (TakenKey, error) {
	claim, settled, err := st.Claim(ctx, c.redisKey())
	switch {
	case err != nil:
		return TakenKey{}, fmt.Errorf("%w: idempotency key: %w",
			ErrUnavailable, err)
	case claim != nil:
		return TakenKey{State: KeyTaken,
			Held: &HeldKey{st: st, claim: claim, call: c}}, nil
	case settled == "":
		return TakenKey{State: KeyBusy}, nil
	}
	var rec keyRecord
	if err := json.Unmarshal([]byte(settled), &rec); err != nil {
		return TakenKey{}, fmt.Errorf("%w: corrupt idempotency record: %w",
			ErrUnavailable, err)
	}
	if time.Now().Before(rec.OpenUntil) {
		return TakenKey{State: KeyBusy}, nil
	}
	if rec.Request != c.Fingerprint {
		return TakenKey{State: KeyReused}, nil
	}
	return TakenKey{State: KeyAnswered, Answer: rec.Answer}, nil
}

// HeldKey is a key the running call holds.
type HeldKey struct {
	st    *Store
	claim *Claim
	call  KeyedCall
}

// Keep records the call's answer against its key, and is nil when the key holds
// it. The answer takes room in Redis from account: it is ErrNotKept when that has
// none, and the key keeps what it held. The zero Account is for an
// answer that placed an order, which waits for no room, and for the store's own
// platform. ErrClaimLapsed: another call has the key. On any other error the
// key may or may not hold it.
//
// It outlives ctx (Store.Settling): a key left in flight refuses the retry
// until its claim lapses. An answer kept is replaced by keeping another.
func (k *HeldKey) Keep(
	ctx context.Context, answer any, account room.Account,
) error {
	return k.keep(ctx, keyRecord{Account: account}, answer, counted{})
}

// KeepUnchanged is Keep for the answer to a call that changed nothing, of which
// a checkout can be sent any number. It is ErrNotKept also when the checkout's
// keys keep mostKept of them already.
func (k *HeldKey) KeepUnchanged(
	ctx context.Context, answer any, account room.Account,
) error {
	return k.keep(ctx, keyRecord{Account: account}, answer, k.unchanged())
}

// Fence is KeepUnchanged for a call that has not decided its answer yet, and
// from here on must not run again: answer is what the key is left with if the
// call never keeps the one it gives. Until it does, or a call cannot run any
// more, the same call sent again finds the key busy.
func (k *HeldKey) Fence(
	ctx context.Context, answer any, account room.Account,
) error {
	return k.keep(ctx, keyRecord{
		Account: account, OpenUntil: time.Now().Add(k.st.claimTTL),
	}, answer, k.unchanged())
}

// unchanged counts an answer among the few a checkout's keys keep to calls that
// changed nothing.
func (k *HeldKey) unchanged() counted {
	return counted{
		tally: k.call.family() + "kept:" + k.call.Session, most: mostKept,
	}
}

func (k *HeldKey) keep(
	ctx context.Context, rec keyRecord, answer any, in counted,
) error {
	raw, err := text.JSON(answer)
	if err != nil {
		return fmt.Errorf("checkout: encode answer: %w", err)
	}
	if rec.Account != (room.Account{}) {
		in.ledgers = rec.Account.Keys(k.call.Schema)
		in.limits = k.st.room.Limits()
	}
	rec.Request, rec.Answer = k.call.Fingerprint, raw
	value, err := text.JSON(rec)
	if err != nil {
		return fmt.Errorf("checkout: encode idempotency: %w", err)
	}
	ctx, cancel := k.st.Settling(ctx)
	defer cancel()
	wait, err := k.claim.settle(ctx, string(value), keptAnswerTTL, in)
	if err != nil {
		return fmt.Errorf("checkout: keep answer: %w", err)
	}
	if err := k.st.room.Refusal(rec.Account, wait); err != nil {
		return fmt.Errorf("%w: %w", ErrNotKept, err)
	}
	return nil
}

// Free gives the key back for the same call to run again. It outlives ctx,
// as Keep does.
func (k *HeldKey) Free(ctx context.Context) error {
	ctx, cancel := k.st.Settling(ctx)
	defer cancel()
	if err := k.claim.Release(ctx); err != nil {
		return fmt.Errorf("checkout: free key: %w", err)
	}
	return nil
}
