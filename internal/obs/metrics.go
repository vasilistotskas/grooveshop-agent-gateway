package obs

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics holds the gateway's Prometheus instruments. Tenant is deliberately
// NOT a label anywhere — schema names are unbounded over time and belong in
// logs, not in metric cardinality.
type Metrics struct {
	Registry *prometheus.Registry

	HTTPRequests          *prometheus.CounterVec
	HTTPDuration          *prometheus.HistogramVec
	UpstreamRequests      *prometheus.CounterVec
	UpstreamDuration      *prometheus.HistogramVec
	TenantCache           *prometheus.CounterVec
	ToolCalls             *prometheus.CounterVec
	OrderWebhooks         *prometheus.CounterVec
	RateLimited           prometheus.Counter
	RoomRefusals          *prometheus.CounterVec
	FeedFailures          prometheus.Counter
	AIUsageReportFailures prometheus.Counter
}

func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		Registry: reg,
		HTTPRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_http_requests_total",
			Help: "HTTP requests by route pattern, method and status code.",
		}, []string{"route", "method", "code"}),
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_http_request_duration_seconds",
			Help:    "HTTP request duration by route pattern.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		UpstreamRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_upstream_requests_total",
			Help: "Django API requests by templated endpoint and status.",
		}, []string{"endpoint", "method", "code"}),
		UpstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_upstream_request_duration_seconds",
			Help:    "Django API request duration by templated endpoint.",
			Buckets: prometheus.DefBuckets,
		}, []string{"endpoint"}),
		TenantCache: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_tenant_cache_total",
			Help: "Tenant resolution outcomes: hit, redis_hit, miss, negative, stale.",
		}, []string{"result"}),
		ToolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_tool_calls_total",
			Help: "MCP tool calls by server (mcp, chat, mcp_admin, " +
				"builder_assistant), tool and outcome.",
		}, []string{"server", "tool", "outcome"}),
		OrderWebhooks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_order_webhooks_total",
			Help: "Order webhooks delivered, or failed for good by the " +
				"gateway's own verdict (the outbox's give-ups are Django's).",
		}, []string{"outcome"}),
		RateLimited: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gateway_rate_limited_total",
			Help: "Requests rejected by the gateway rate limiter.",
		}),
		RoomRefusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_room_refusals_total",
			Help: "Calls refused because the callers of a pool (guests, " +
				"customers, chat, answers) hold as much of Redis as they may.",
		}, []string{"pool"}),
		FeedFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gateway_feed_generation_failures_total",
			Help: "Product feed generations that failed, any store.",
		}),
		AIUsageReportFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gateway_ai_usage_report_failures_total",
			Help: "AI token usage reports to Django that failed, any store.",
		}),
	}
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.HTTPRequests,
		m.HTTPDuration,
		m.UpstreamRequests,
		m.UpstreamDuration,
		m.TenantCache,
		m.ToolCalls,
		m.OrderWebhooks,
		m.RateLimited,
		m.RoomRefusals,
		m.FeedFailures,
		m.AIUsageReportFailures,
	)
	return m
}
