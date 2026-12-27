// Package chat implements the first-party shopping assistant: an SSE
// endpoint that loops an OpenAI-compatible model (internal/ai, configured
// per store via Django's tenant/resolve AIProfile) over the gateway's
// own commerce tools via an in-process MCP client — one tool surface for
// external agents and the storefront widget alike.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Turn is one persisted conversation exchange. Only text is stored:
// tool-use blocks are transient within a turn and the assistant's prose
// carries the durable context ("I added it to your cart").
type Turn struct {
	Role string `json:"role"` // "user" or "assistant"
	Text string `json:"text"`
}

type Conversation struct {
	ID string `json:"id"`
	// CartID is the visitor's guest cart: the one the widget sent, else
	// the one a turn's cart tool named. The next turn's model is told to
	// use it. Never a signed-in shopper's cart, which only their cart
	// token reaches (Service.handle).
	CartID    string    `json:"cartId,omitempty"`
	Turns     []Turn    `json:"turns"`
	CreatedAt time.Time `json:"createdAt"`
	// Account is whose room the conversation takes in Redis: the visitor's
	// who started it.
	Account room.Account `json:"account"`
}

var (
	// ErrConversationFull marks a conversation that reached its turn cap.
	ErrConversationFull = errors.New("chat: conversation turn cap reached")
	// ErrInvalidConversation marks a conversation id that is not one this
	// store could have issued — client input, not a server fault.
	ErrInvalidConversation = errors.New("chat: invalid conversation id")
)

// Store persists conversations in Redis, tenant-prefixed. Chat fails
// closed without Redis — no in-memory fallback — because a conversation
// that silently loses history mid-shopping is worse than a clean error.
type Store struct {
	rdb      *redis.Client
	room     *room.Ledger
	ttl      time.Duration
	maxTurns int
}

func NewStore(
	rdb *redis.Client, ledger *room.Ledger, ttl time.Duration, maxTurns int,
) *Store {
	return &Store{rdb: rdb, room: ledger, ttl: ttl, maxTurns: maxTurns}
}

// key is versioned with how conversations are written, as a checkout's session
// is: v2 ones carry the account their bytes are counted in, which a pod from
// before it would drop as it saved one, leaving them counted until the time they
// were to end, a CHAT_CONVERSATION_TTL at most.
func key(schema, id string) string {
	return "ag:" + schema + ":chat:v2:" + id
}

// Load fetches a conversation, or starts a fresh one when id is empty or
// unknown/expired (an expired chat restarting cleanly is the desired UX).
// A fresh one takes visitor's room (httpmw.ClientBucket).
func (s *Store) Load(
	ctx context.Context, schema, id, visitor string,
) (*Conversation, error) {
	account := room.Account{Pool: room.Chat, Caller: visitor}
	if id == "" {
		return newConversation(account), nil
	}
	if err := uuid.Validate(id); err != nil {
		return nil, ErrInvalidConversation
	}
	raw, err := s.rdb.Get(ctx, key(schema, id)).Result()
	if errors.Is(err, redis.Nil) {
		return newConversation(account), nil
	}
	if err != nil {
		return nil, fmt.Errorf("chat: load conversation: %w", err)
	}
	var c Conversation
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("chat: corrupt conversation: %w", err)
	}
	if len(c.Turns) >= s.maxTurns {
		return nil, ErrConversationFull
	}
	return &c, nil
}

// Reserve keeps room for c with message added to it, for ttl at most, until the
// release it returns is called; without room it is a *room.FullError. It comes
// before the turn, whose answer Save then keeps however long it is.
func (s *Store) Reserve(
	ctx context.Context, schema string, c *Conversation, message string,
	ttl time.Duration,
) (release func(), err error) {
	next := *c
	next.Turns = append(slices.Clone(c.Turns), Turn{Role: "user", Text: message})
	raw, err := text.JSON(next)
	if err != nil {
		return nil, fmt.Errorf("chat: encode conversation: %w", err)
	}
	reserved, err := s.room.Reserve(
		ctx, c.Account, schema, key(schema, c.ID), raw, ttl)
	if err != nil {
		return nil, fmt.Errorf("chat: %w", err)
	}
	return func() {
		// Best effort, whatever became of the caller: expiry covers a
		// release that fails.
		_ = reserved.Release(context.WithoutCancel(ctx))
	}, nil
}

func (s *Store) Save(ctx context.Context, schema string, c *Conversation) error {
	raw, err := text.JSON(c)
	if err != nil {
		return fmt.Errorf("chat: encode conversation: %w", err)
	}
	if err := s.room.Set(
		ctx, c.Account, schema, key(schema, c.ID), raw, s.ttl); err != nil {
		return fmt.Errorf("chat: save conversation: %w", err)
	}
	return nil
}

func newConversation(account room.Account) *Conversation {
	return &Conversation{
		ID:        uuid.NewString(),
		CreatedAt: time.Now().UTC(),
		Account:   account,
	}
}
