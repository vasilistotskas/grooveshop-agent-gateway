package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcpsrv"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// testRoom is the room of the stores the tests make, as in production
// (REDIS_ROOM_BYTES).
const testRoom = 20 << 20

type stubBudgetClient struct {
	usageFn  func(ctx context.Context, schema string) (django.AIBudget, error)
	reportFn func(ctx context.Context, report django.AIUsageReport) (django.AIBudget, error)
}

func (s *stubBudgetClient) AIUsage(
	ctx context.Context, schema string,
) (django.AIBudget, error) {
	return s.usageFn(ctx, schema)
}

func (s *stubBudgetClient) ReportAIUsage(
	ctx context.Context, report django.AIUsageReport,
) (django.AIBudget, error) {
	return s.reportFn(ctx, report)
}

// handlerFakeRedis answers GET, SET and the quota EVALSHA in memory so
// handler tests exercise the full HTTP path without a Redis container.
type handlerFakeRedis struct {
	t  *testing.T
	mu sync.Mutex
	kv map[string]string
}

func newHandlerFakeRedis(t *testing.T) *redis.Client {
	t.Helper()
	h := &handlerFakeRedis{t: t, kv: map[string]string{}}
	rdb := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			t.Error("handlerFakeRedis: command reached the network")
			return nil, net.ErrClosed
		},
	})
	rdb.AddHook(h)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func (h *handlerFakeRedis) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *handlerFakeRedis) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

func (h *handlerFakeRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		switch cmd.Name() {
		case "evalsha", "eval":
			cmd.(*redis.Cmd).SetVal(int64(0))
			return nil
		case "get":
			key := args[1].(string)
			h.mu.Lock()
			v, ok := h.kv[key]
			h.mu.Unlock()
			if !ok {
				return redis.Nil
			}
			cmd.(*redis.StringCmd).SetVal(v)
			return nil
		case "set":
			key := args[1].(string)
			nx := len(args) > 5 && args[5] == "nx"
			h.mu.Lock()
			_, exists := h.kv[key]
			written := !nx || !exists
			if written {
				h.kv[key] = fmt.Sprint(args[2])
			}
			h.mu.Unlock()
			switch c := cmd.(type) {
			case *redis.StatusCmd:
				c.SetVal("OK")
			case *redis.BoolCmd:
				c.SetVal(written)
			}
			return nil
		default:
			return fmt.Errorf("handlerFakeRedis: unsupported command %q", cmd.Name())
		}
	}
}

func handlerTenant() *tenant.Tenant {
	tn := testTenant()
	tn.AvailableLocales = []string{"el", "en"}
	tn.AIProfile = &django.AIProfile{
		Provider: "gemini",
		BaseURL:  "https://generativelanguage.googleapis.com/v1beta/openai/",
		Model:    "gemini-3.5-flash-lite",
		APIKey:   "sk-test",
	}
	return tn
}

func TestHandlerBudgetRefusal403AndError503(t *testing.T) {
	t.Run("exhausted returns 403 with localized message", func(t *testing.T) {
		for _, tc := range []struct {
			locale string
			want   string
		}{
			{"el", "Ο βοηθός δεν είναι διαθέσιμος αυτή τη στιγμή."},
			{"en", "The assistant is not available right now."},
		} {
			t.Run(tc.locale, func(t *testing.T) {
				var logs bytes.Buffer
				log := slog.New(slog.NewJSONHandler(&logs, nil))
				rdb := newHandlerFakeRedis(t)
				budget := ai.NewBudget(rdb, &stubBudgetClient{
					usageFn: func(context.Context, string) (django.AIBudget, error) {
						return django.AIBudget{Exhausted: true,
							ResetsAt: "2026-12-01T00:00:00+02:00"}, nil
					},
				}, time.Minute)
				cfg := config.Config{
					ChatMaxTokens:     512,
					ChatMaxTurns:      10,
					ChatMaxIterations: 2,
					ChatTurnTimeout:   5 * time.Second,
					ChatMaxMessageLen: 1000,
					UpstreamTimeout:   5 * time.Second,
				}
				svc := New(cfg,
					mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test", Log: log}),
					NewStore(rdb, room.New(rdb, testRoom, nil), time.Hour, 10),
					ai.NewQuota(rdb, ai.FeatureChat, QuotaCaller, 100, 100),
					budget, nil, log, obs.NewMetrics(),
					option.WithHTTPClient(&http.Client{
						Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
							t.Fatal("model must not be called when budget is exhausted")
							return nil, nil
						}),
					}),
				)

				body := `{"message":"hello","locale":"` + tc.locale + `"}`
				req := httptest.NewRequest(http.MethodPost, "/chat",
					strings.NewReader(body))
				req = req.WithContext(tenant.NewContext(req.Context(), handlerTenant()))
				rec := httptest.NewRecorder()
				svc.Handler().ServeHTTP(rec, req)

				assert.Equal(t, http.StatusForbidden, rec.Code)
				var resp map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Equal(t, tc.want, resp["error"])
				assert.Contains(t, logs.String(),
					"chat turn refused by the store's AI budget")
			})
		}
	})

	t.Run("budget check error returns 503", func(t *testing.T) {
		var logs bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		rdb := newHandlerFakeRedis(t)
		budget := ai.NewBudget(rdb, &stubBudgetClient{
			usageFn: func(context.Context, string) (django.AIBudget, error) {
				return django.AIBudget{}, errors.New("django unavailable")
			},
		}, time.Minute)
		cfg := config.Config{
			ChatMaxTokens:     512,
			ChatMaxTurns:      10,
			ChatMaxIterations: 2,
			ChatTurnTimeout:   5 * time.Second,
			ChatMaxMessageLen: 1000,
			UpstreamTimeout:   5 * time.Second,
		}
		svc := New(cfg,
			mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test", Log: log}),
			NewStore(rdb, room.New(rdb, testRoom, nil), time.Hour, 10),
			ai.NewQuota(rdb, ai.FeatureChat, QuotaCaller, 100, 100),
			budget, nil, log, obs.NewMetrics(),
			option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("model must not be called on budget check error")
					return nil, nil
				}),
			}),
		)

		req := httptest.NewRequest(http.MethodPost, "/chat",
			strings.NewReader(`{"message":"hello"}`))
		req = req.WithContext(tenant.NewContext(req.Context(), handlerTenant()))
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var resp map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, messageFor("el", msgUnavailable), resp["error"])
		assert.Contains(t, logs.String(), "chat AI budget check failed")
	})

	t.Run("usage report failure logs error and increments counter", func(t *testing.T) {
		var logs bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		metrics := obs.NewMetrics()
		rdb := newHandlerFakeRedis(t)
		budget := ai.NewBudget(rdb, &stubBudgetClient{
			usageFn: func(context.Context, string) (django.AIBudget, error) {
				return django.AIBudget{Exhausted: false}, nil
			},
			reportFn: func(context.Context, django.AIUsageReport) (django.AIBudget, error) {
				return django.AIBudget{}, errors.New("report 500")
			},
		}, time.Minute)
		sseWithUsage := `data: {"id":"cmpl-1","object":"chat.completion.chunk",` +
			`"created":1,"model":"m","choices":[{"index":0,` +
			`"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}` + "\n\n" +
			`data: {"id":"cmpl-1","object":"chat.completion.chunk",` +
			`"created":1,"model":"m","choices":[{"index":0,` +
			`"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: {"id":"cmpl-1","object":"chat.completion.chunk",` +
			`"created":1,"model":"m","choices":[],` +
			`"usage":{"prompt_tokens":100,"completion_tokens":25,"total_tokens":125}}` + "\n\n" +
			"data: [DONE]\n\n"
		cfg := config.Config{
			ChatMaxTokens:     512,
			ChatMaxTurns:      10,
			ChatMaxIterations: 2,
			ChatTurnTimeout:   5 * time.Second,
			ChatMaxMessageLen: 1000,
			UpstreamTimeout:   5 * time.Second,
		}
		svc := New(cfg,
			mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test", Log: log}),
			NewStore(rdb, room.New(rdb, testRoom, nil), time.Hour, 10),
			ai.NewQuota(rdb, ai.FeatureChat, QuotaCaller, 100, 100),
			budget, nil, log, metrics,
			option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sseWithUsage)),
					}, nil
				}),
			}),
		)

		req := httptest.NewRequest(http.MethodPost, "/chat",
			strings.NewReader(`{"message":"hello"}`))
		req = req.WithContext(tenant.NewContext(req.Context(), handlerTenant()))
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "event: done\n")
		assert.Contains(t, logs.String(), "AI usage report failed")
		families, err := metrics.Registry.Gather()
		require.NoError(t, err)
		var count float64
		for _, f := range families {
			if f.GetName() == "gateway_ai_usage_report_failures_total" {
				for _, m := range f.GetMetric() {
					count += m.GetCounter().GetValue()
				}
			}
		}
		assert.Equal(t, 1, int(count))
	})
}

// A turn that reaches the shopper no words logs how its last model call
// ended, and nothing the shopper wrote.
func TestHandlerLogsAnUnansweredTurn(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	rdb := newHandlerFakeRedis(t)
	budget := ai.NewBudget(rdb, &stubBudgetClient{
		usageFn: func(context.Context, string) (django.AIBudget, error) {
			return django.AIBudget{Exhausted: false}, nil
		},
		reportFn: func(context.Context, django.AIUsageReport) (django.AIBudget, error) {
			return django.AIBudget{}, nil
		},
	}, time.Minute)
	emptyAnswer := `data: {"id":"cmpl-1","object":"chat.completion.chunk",` +
		`"created":1,"model":"m","choices":[{"index":0,` +
		`"delta":{"role":"assistant","content":""},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	cfg := config.Config{
		ChatMaxTokens:     512,
		ChatMaxTurns:      10,
		ChatMaxIterations: 1,
		ChatTurnTimeout:   5 * time.Second,
		ChatMaxMessageLen: 1000,
		UpstreamTimeout:   5 * time.Second,
	}
	svc := New(cfg,
		mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test", Log: log}),
		NewStore(rdb, room.New(rdb, testRoom, nil), time.Hour, 10),
		ai.NewQuota(rdb, ai.FeatureChat, QuotaCaller, 100, 100),
		budget, nil, log, obs.NewMetrics(),
		option.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(emptyAnswer)),
				}, nil
			}),
		}),
	)

	req := httptest.NewRequest(http.MethodPost, "/chat",
		strings.NewReader(`{"message":"δώρο μέχρι 30 ευρώ για τη Μαρία"}`))
	req = req.WithContext(tenant.NewContext(req.Context(), handlerTenant()))
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	var line map[string]any
	for raw := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &entry))
		if entry["msg"] == "chat turn unanswered" {
			line = entry
		}
	}
	require.NotNil(t, line, "the unanswered turn is logged")
	assert.Equal(t, "WARN", line["level"])
	assert.InDelta(t, 1, line["model_calls"], 0)
	assert.Equal(t, "stop", line["finish_reason"])
	assert.NotContains(t, logs.String(), "Μαρία", "no shopper text reaches the log")
}
