package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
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

// KeyedCall is a state-changing call and the key it came with. Both
// specifications scope a key to its caller and its operation: the same key
// from another caller, on another operation or on another checkout is
// another call.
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

// redisKey is where the call's record is. The key itself comes last, and
// what precedes it is of a fixed form, so no two calls share one.
func (c KeyedCall) redisKey() string {
	caller := c.Caller.Protocol
	if c.Caller.Platform != "" {
		caller += "@" + hashed([]byte(c.Caller.Platform))
	}
	scope := c.Operation
	if c.Session != "" {
		scope += ":" + c.Session
	}
	return "ag:" + c.Schema + ":idem:" + keyVersion + ":" + caller + ":" +
		scope + ":" + c.Key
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

// Keep records the call's answer against its key, and reports whether the
// key holds it: not when the claim lapsed and another call has the key. On
// an error it may or may not. It outlives ctx (Store.Settling): a key left
// in flight refuses the retry until its claim lapses. An answer kept is
// replaced by keeping another.
func (k *HeldKey) Keep(ctx context.Context, answer any) (bool, error) {
	raw, err := json.Marshal(answer)
	if err != nil {
		return false, fmt.Errorf("checkout: encode answer: %w", err)
	}
	rec, err := json.Marshal(keyRecord{
		Request: k.call.Fingerprint, Answer: raw,
	})
	if err != nil {
		return false, fmt.Errorf("checkout: encode idempotency: %w", err)
	}
	ctx, cancel := k.st.Settling(ctx)
	defer cancel()
	kept, err := k.claim.Settle(ctx, string(rec), keptAnswerTTL)
	if kept && err == nil {
		k.claim.marker = string(rec)
	}
	return kept, err
}

// Free gives the key back for the same call to run again. It outlives ctx,
// as Keep does.
func (k *HeldKey) Free(ctx context.Context) error {
	ctx, cancel := k.st.Settling(ctx)
	defer cancel()
	return k.claim.Release(ctx)
}
