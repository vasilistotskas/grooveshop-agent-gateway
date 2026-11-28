package ai

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// FeatureChat identifies the storefront shopping chatbot when reporting
// token usage to Django (Django's AIFeature value).
const FeatureChat = "chat"

const (
	budgetOK        = "ok"
	budgetExhausted = "exhausted"
)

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

func budgetKey(schema string) string {
	return "ag:" + schema + ":ai:budget"
}

// store caches Django's answer for the TTL. "exhausted" always wins
// until it expires: it is written over anything, while "ok" is written
// only where no answer is cached (SET NX), so an older "ok" (a cache fill
// that asked Django before a report crossed the budget, or a report that
// finished out of order) never reopens a store Django has refused. A
// raised budget or a new month takes effect when the entry expires.
func (b *Budget) store(ctx context.Context, schema string, exhausted bool) error {
	if exhausted {
		return b.rdb.Set(ctx, budgetKey(schema), budgetExhausted, b.ttl).Err()
	}
	return b.rdb.SetNX(ctx, budgetKey(schema), budgetOK, b.ttl).Err()
}

// Allow reports whether the store still has monthly AI token budget left.
// It reads Redis first; on a miss it asks Django and caches the status for
// the configured TTL. Any Redis or Django error is returned so the caller
// fails closed.
func (b *Budget) Allow(ctx context.Context, schema string) (bool, error) {
	val, err := b.rdb.Get(ctx, budgetKey(schema)).Result()
	switch {
	case err == nil && val == budgetOK:
		return true, nil
	case err == nil && val == budgetExhausted:
		return false, nil
	case err != nil && !errors.Is(err, redis.Nil):
		return false, err
	}

	status, err := b.dj.AIUsage(ctx, schema)
	if err != nil {
		return false, err
	}
	if err := b.store(ctx, schema, status.Exhausted); err != nil {
		return false, err
	}
	return !status.Exhausted, nil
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
	return b.store(ctx, schema, status.Exhausted)
}
