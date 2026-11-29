package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// What a store's AI usage was spent on, as Django's AIFeature names it
// when the gateway reports token usage.
const (
	// FeatureChat is the storefront's shopping chatbot.
	FeatureChat = "chat"
	// FeatureBuilder is the page editor's assistant.
	FeatureBuilder = "builder"
)

// The cached answer: "ok", or "exhausted" and, after a space, when the
// budget renews (RFC 3339).
const (
	budgetOK        = "ok"
	budgetExhausted = "exhausted"
)

// Verdict is Budget.Allow's answer for a store.
type Verdict struct {
	// Exhausted: the store's month reached its budget; no model call is
	// made for it.
	Exhausted bool
	// ResetsAt is, for an exhausted store, when its budget renews, as
	// Django computes it (only Django knows the platform's time zone).
	ResetsAt time.Time
}

// BudgetClient is the slice of the Django client Budget calls.
type BudgetClient interface {
	AIUsage(ctx context.Context, schema string) (django.AIBudget, error)
	ReportAIUsage(ctx context.Context, report django.AIUsageReport) (django.AIBudget, error)
}

// Budget caches each store's monthly AI token budget status in Redis and
// reports model token usage back to Django (the single source of truth).
type Budget struct {
	rdb *redis.Client
	dj  BudgetClient
	ttl time.Duration
}

// NewBudget builds a store AI token budget checker and reporter.
func NewBudget(rdb *redis.Client, dj BudgetClient, ttl time.Duration) *Budget {
	return &Budget{rdb: rdb, dj: dj, ttl: ttl}
}

// budgetKey is versioned with the cached answer's shape: v1 pods cached
// "exhausted" without its renewal date.
func budgetKey(schema string) string {
	return "ag:" + schema + ":ai:budget:v2"
}

// store caches Django's answer for the TTL and returns it as a verdict.
// "exhausted" always wins until it expires: it is written over anything,
// while "ok" is written only where no answer is cached (SET NX), so an
// older "ok" (a cache fill that asked Django before a report crossed the
// budget, or a report that finished out of order) never reopens a store
// Django has refused. A raised budget or a new month takes effect when
// the entry expires.
func (b *Budget) store(
	ctx context.Context, schema string, status django.AIBudget,
) (Verdict, error) {
	if !status.Exhausted {
		err := b.rdb.SetNX(ctx, budgetKey(schema), budgetOK, b.ttl).Err()
		return Verdict{}, err
	}
	resets, err := status.Resets()
	if err != nil {
		return Verdict{}, err
	}
	val := budgetExhausted + " " + resets.Format(time.RFC3339)
	if err := b.rdb.Set(ctx, budgetKey(schema), val, b.ttl).Err(); err != nil {
		return Verdict{}, err
	}
	return Verdict{Exhausted: true, ResetsAt: resets}, nil
}

// cached reads a cached answer back.
func cached(val string) (Verdict, error) {
	if val == budgetOK {
		return Verdict{}, nil
	}
	state, at, _ := strings.Cut(val, " ")
	if state != budgetExhausted {
		return Verdict{}, fmt.Errorf("ai: cached budget answer %q", val)
	}
	resets, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return Verdict{}, fmt.Errorf("ai: cached budget answer: %w", err)
	}
	return Verdict{Exhausted: true, ResetsAt: resets}, nil
}

// Allow answers whether the store still has monthly AI token budget left.
// It reads Redis first; on a miss it asks Django and caches the answer for
// the configured TTL. Any Redis or Django error is returned so the caller
// fails closed.
func (b *Budget) Allow(ctx context.Context, schema string) (Verdict, error) {
	val, err := b.rdb.Get(ctx, budgetKey(schema)).Result()
	switch {
	case err == nil:
		return cached(val)
	case !errors.Is(err, redis.Nil):
		return Verdict{}, err
	}

	status, err := b.dj.AIUsage(ctx, schema)
	if err != nil {
		return Verdict{}, err
	}
	return b.store(ctx, schema, status)
}

// Record reports one turn's token usage to Django when any tokens were
// consumed and refreshes Redis from Django's post-write budget status so
// an exhausted store is refused from its next turn on.
func (b *Budget) Record(
	ctx context.Context, schema, feature, model string, u Usage,
) error {
	if u.PromptTokens+u.CompletionTokens <= 0 {
		return nil
	}
	status, err := b.dj.ReportAIUsage(ctx, django.AIUsageReport{
		SchemaName:   schema,
		Feature:      feature,
		Model:        model,
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
	})
	if err != nil {
		return err
	}
	_, err = b.store(ctx, schema, status)
	return err
}
