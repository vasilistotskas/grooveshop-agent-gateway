package ai

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

type fakeBudgetClient struct {
	usageFn  func(ctx context.Context, schema string) (django.AIBudget, error)
	reportFn func(ctx context.Context, report django.AIUsageReport) (django.AIBudget, error)

	usageCalls  int
	reportCalls int
	lastReport  django.AIUsageReport
}

func (f *fakeBudgetClient) AIUsage(
	ctx context.Context, schema string,
) (django.AIBudget, error) {
	f.usageCalls++
	return f.usageFn(ctx, schema)
}

func (f *fakeBudgetClient) ReportAIUsage(
	ctx context.Context, report django.AIUsageReport,
) (django.AIBudget, error) {
	f.reportCalls++
	f.lastReport = report
	return f.reportFn(ctx, report)
}

// fakeRedis answers GET and SET through a go-redis hook, matching
// internal/tenant/fakeredis_test.go so unit tests need no Redis server.
type fakeRedis struct {
	t      *testing.T
	mu     sync.Mutex
	kv     map[string]fakeRedisEntry
	getErr error
}

type fakeRedisEntry struct {
	val string
	ttl time.Duration
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	return &fakeRedis{t: t, kv: make(map[string]fakeRedisEntry)}
}

func (f *fakeRedis) client() *redis.Client {
	rdb := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			f.t.Error("fakeRedis: command reached the network")
			return nil, net.ErrClosed
		},
	})
	rdb.AddHook(f)
	f.t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func (f *fakeRedis) DialHook(next redis.DialHook) redis.DialHook { return next }

func (f *fakeRedis) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

func (f *fakeRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		switch cmd.Name() {
		case "get":
			f.mu.Lock()
			err := f.getErr
			f.mu.Unlock()
			if err != nil {
				return err
			}
			c := cmd.(*redis.StringCmd)
			key := args[1].(string)
			f.mu.Lock()
			e, ok := f.kv[key]
			f.mu.Unlock()
			if !ok {
				return redis.Nil
			}
			c.SetVal(e.val)
			return nil
		case "set":
			key := args[1].(string)
			val := fmt.Sprint(args[2])
			n := args[4].(int64)
			var ttl time.Duration
			switch args[3] {
			case "ex":
				ttl = time.Duration(n) * time.Second
			case "px":
				ttl = time.Duration(n) * time.Millisecond
			default:
				return fmt.Errorf("unexpected SET option %v", args[3])
			}
			nx := len(args) > 5 && args[5] == "nx"
			f.mu.Lock()
			_, exists := f.kv[key]
			written := !nx || !exists
			if written {
				f.kv[key] = fakeRedisEntry{val: val, ttl: ttl}
			}
			f.mu.Unlock()
			switch c := cmd.(type) {
			case *redis.StatusCmd:
				c.SetVal("OK")
			case *redis.BoolCmd:
				c.SetVal(written)
			}
			return nil
		default:
			return fmt.Errorf("fakeRedis: unsupported command %q", cmd.Name())
		}
	}
}

func TestBudgetAllowCacheHitAndMiss(t *testing.T) {
	fr := newFakeRedis(t)
	dj := &fakeBudgetClient{
		usageFn: func(_ context.Context, schema string) (django.AIBudget, error) {
			assert.Equal(t, "demostore", schema)
			return django.AIBudget{MonthTokens: 100, Exhausted: false}, nil
		},
	}
	b := NewBudget(fr.client(), dj, time.Minute)

	// Miss -> asks Django and caches "ok".
	verdict, err := b.Allow(t.Context(), "demostore")
	require.NoError(t, err)
	assert.False(t, verdict.Exhausted)
	assert.Equal(t, 1, dj.usageCalls)
	assert.Equal(t, fakeRedisEntry{val: budgetOK, ttl: time.Minute},
		fr.kv["ag:demostore:ai:budget:v2"])

	// Hit -> does not call Django again.
	verdict, err = b.Allow(t.Context(), "demostore")
	require.NoError(t, err)
	assert.False(t, verdict.Exhausted)
	assert.Equal(t, 1, dj.usageCalls)
}

// resetsAt is when the test month's budget renews, as Django sends it.
const resetsAt = "2026-12-01T00:00:00+02:00"

var resetsAtUTC = time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)

// exhaustedEntry is the cached answer for a store refused until resetsAt.
const exhaustedEntry = budgetExhausted + " 2026-11-30T22:00:00Z"

// An exhausted store is refused with Django's renewal date, from Django
// on a miss and from the cache after.
func TestBudgetAllowExhausted(t *testing.T) {
	fr := newFakeRedis(t)
	dj := &fakeBudgetClient{
		usageFn: func(context.Context, string) (django.AIBudget, error) {
			return django.AIBudget{MonthTokens: 50000, Exhausted: true,
				ResetsAt: resetsAt}, nil
		},
	}
	b := NewBudget(fr.client(), dj, 30*time.Second)

	verdict, err := b.Allow(t.Context(), "demostore")
	require.NoError(t, err)
	assert.Equal(t, Verdict{Exhausted: true, ResetsAt: resetsAtUTC}, verdict)
	assert.Equal(t, fakeRedisEntry{val: exhaustedEntry, ttl: 30 * time.Second},
		fr.kv["ag:demostore:ai:budget:v2"])

	// A cached refusal answers without calling Django again.
	verdict, err = b.Allow(t.Context(), "demostore")
	require.NoError(t, err)
	assert.Equal(t, Verdict{Exhausted: true, ResetsAt: resetsAtUTC}, verdict)
	assert.Equal(t, 1, dj.usageCalls)
}

// An exhausted answer whose renewal date does not parse fails closed and
// caches nothing; so does a cached answer the gateway did not write.
func TestBudgetAllowRefusesWhatItCannotRead(t *testing.T) {
	fr := newFakeRedis(t)
	dj := &fakeBudgetClient{
		usageFn: func(context.Context, string) (django.AIBudget, error) {
			return django.AIBudget{Exhausted: true, ResetsAt: "soon"}, nil
		},
	}
	b := NewBudget(fr.client(), dj, time.Minute)
	_, err := b.Allow(t.Context(), "demostore")
	require.Error(t, err)
	assert.Empty(t, fr.kv)

	fr.kv[budgetKey("demostore")] = fakeRedisEntry{val: budgetExhausted}
	_, err = b.Allow(t.Context(), "demostore")
	require.Error(t, err)
}

func TestBudgetAllowErrorsFailClosed(t *testing.T) {
	t.Run("django error", func(t *testing.T) {
		fr := newFakeRedis(t)
		dj := &fakeBudgetClient{
			usageFn: func(context.Context, string) (django.AIBudget, error) {
				return django.AIBudget{}, errors.New("django down")
			},
		}
		b := NewBudget(fr.client(), dj, time.Minute)

		_, err := b.Allow(t.Context(), "demostore")
		require.Error(t, err)
		assert.Empty(t, fr.kv)
	})

	t.Run("redis error", func(t *testing.T) {
		fr := newFakeRedis(t)
		fr.getErr = errors.New("redis down")
		dj := &fakeBudgetClient{
			usageFn: func(context.Context, string) (django.AIBudget, error) {
				t.Fatal("Django must not be called on a Redis error")
				return django.AIBudget{}, nil
			},
		}
		b := NewBudget(fr.client(), dj, time.Minute)

		_, err := b.Allow(t.Context(), "demostore")
		require.Error(t, err)
	})
}

func TestBudgetRecordSetsRedisAndSkipsZeroUsage(t *testing.T) {
	fr := newFakeRedis(t)
	dj := &fakeBudgetClient{
		reportFn: func(_ context.Context, r django.AIUsageReport) (django.AIBudget, error) {
			return django.AIBudget{MonthTokens: 50000, Exhausted: true,
				ResetsAt: resetsAt}, nil
		},
	}
	b := NewBudget(fr.client(), dj, 45*time.Second)

	// Zero usage does nothing: no Django POST, no Redis write.
	require.NoError(t, b.Record(t.Context(), "demostore", FeatureChat,
		"gemini-3.5-flash-lite", Usage{}))
	assert.Equal(t, 0, dj.reportCalls)
	assert.Empty(t, fr.kv)

	// Non-zero usage POSTs to Django and updates Redis from the answer.
	require.NoError(t, b.Record(t.Context(), "demostore", FeatureChat,
		"gemini-3.5-flash-lite", Usage{PromptTokens: 120, CompletionTokens: 45, TotalTokens: 165}))
	assert.Equal(t, 1, dj.reportCalls)
	assert.Equal(t, django.AIUsageReport{
		SchemaName:   "demostore",
		Feature:      FeatureChat,
		Model:        "gemini-3.5-flash-lite",
		InputTokens:  120,
		OutputTokens: 45,
	}, dj.lastReport)
	assert.Equal(t, fakeRedisEntry{val: exhaustedEntry, ttl: 45 * time.Second},
		fr.kv["ag:demostore:ai:budget:v2"])
}

func TestBudgetAllowNeverReplacesAFresherReportAnswer(t *testing.T) {
	fr := newFakeRedis(t)
	rdb := fr.client()
	key := budgetKey("acme")
	dj := &fakeBudgetClient{
		usageFn: func(context.Context, string) (django.AIBudget, error) {
			// A report on another pod crosses the budget while Django is
			// asked, and stores its post-write answer first.
			fr.mu.Lock()
			fr.kv[key] = fakeRedisEntry{val: exhaustedEntry, ttl: time.Minute}
			fr.mu.Unlock()
			return django.AIBudget{Exhausted: false}, nil
		},
	}
	b := NewBudget(rdb, dj, time.Minute)

	_, err := b.Allow(t.Context(), "acme")
	require.NoError(t, err)

	fr.mu.Lock()
	defer fr.mu.Unlock()
	assert.Equal(t, exhaustedEntry, fr.kv[key].val)
}

func TestBudgetAnOlderOkNeverReopensAnExhaustedStore(t *testing.T) {
	fr := newFakeRedis(t)
	answers := []bool{true, false} // newer report first, the older one lands last
	dj := &fakeBudgetClient{
		reportFn: func(context.Context, django.AIUsageReport) (django.AIBudget, error) {
			exhausted := answers[0]
			answers = answers[1:]
			return django.AIBudget{Exhausted: exhausted,
				ResetsAt: resetsAt}, nil
		},
	}
	b := NewBudget(fr.client(), dj, time.Minute)
	usage := Usage{PromptTokens: 10, CompletionTokens: 5}

	require.NoError(t, b.Record(t.Context(), "acme", FeatureChat, "m", usage))
	require.NoError(t, b.Record(t.Context(), "acme", FeatureChat, "m", usage))

	fr.mu.Lock()
	defer fr.mu.Unlock()
	assert.Equal(t, exhaustedEntry, fr.kv[budgetKey("acme")].val)
}
