// Package server assembles the HTTP mux and middleware chain. Every route
// group (MCP, UCP, ACP, feeds, chat, the editor's assistant, internal
// events) registers here;
// tenant-scoped groups wrap their handlers with the tenant middleware
// INSIDE routing so route patterns stay visible to metrics.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openai/openai-go/v4/option"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/acp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/builderassistant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/chat"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/feeds"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpsig"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/identity"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcpsrv"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

type Deps struct {
	Cfg      config.Config
	Log      *slog.Logger
	Metrics  *obs.Metrics
	Redis    *redis.Client
	Django   *django.Client
	Resolver *tenant.Resolver
	Version  string

	// AIOpts are extra model client options for the AI surfaces (the
	// chat, the page editor's assistant); the e2e suite injects a fake
	// API base URL here.
	AIOpts []option.RequestOption

	// Keys serves the per-schema signing keys that sign UCP order
	// webhooks and publish in each tenant's profile.
	Keys *ucp.Keys
	// Webhooks signs and posts the platforms' order webhooks.
	Webhooks *ucp.Webhooks
	// Profiles resolves calling platforms' UCP profiles for capability
	// negotiation.
	Profiles *ucp.ProfileResolver
}

func New(d Deps) http.Handler {
	// Readiness reads the signing keys' startup check, so a server
	// without them could not say whether it is ready.
	if d.Keys == nil {
		panic("server: Deps.Keys is required")
	}
	mux := http.NewServeMux()

	redisPing := func(ctx context.Context) error {
		return d.Redis.Ping(ctx).Err()
	}
	mux.Handle("GET /healthz", obs.Healthz())
	mux.Handle("GET /readyz",
		obs.Readyz(redisPing, d.Django.Ping, d.Keys.Checked))
	mux.Handle("GET /metrics", promhttp.HandlerFor(
		d.Metrics.Registry, promhttp.HandlerOpts{},
	))

	// Tenant-scoped surfaces. The tenant middleware wraps handlers inside
	// routing so mux patterns stay visible to the metrics middleware.
	tenantMW := tenant.Middleware(d.Resolver, d.Log)
	// /chat and /acp authenticate against a per-tenant credential, and
	// those are kept out of the shared Redis cache tier — so they need
	// the variant that tops them up.
	tenantSecretsMW := tenant.MiddlewareWithSecrets(d.Resolver, d.Log)

	site := storefront.NewSite(d.Cfg.StorefrontDefaultLocale)
	ledger := room.New(d.Redis, int64(d.Cfg.RedisRoomBytes), d.Metrics)
	checkoutStore := checkout.NewStore(d.Redis, d.Django.Timeout(), ledger)
	checkoutFlow := checkout.NewFlow(d.Django, checkoutStore, site,
		checkout.OrderRetry{
			Attempts: d.Cfg.OrderCreateAttempts,
			Delay:    d.Cfg.OrderCreateRetryDelay,
		}, d.Log)
	ucpBuilder := ucp.NewBuilder(
		d.Django, d.Cfg.MediaURLTemplate, d.Cfg.AssetsHost,
		d.Cfg.PaymentHandlerEnv, site,
	)

	// The handler builds a server per store, with the tools its features
	// serve and the identity it advertises at initialize, and caches it
	// by schema, identity and features.
	mcpDeps := mcpsrv.Deps{
		Django:             d.Django,
		Checkout:           checkoutStore,
		Flow:               checkoutFlow,
		UCP:                ucpBuilder,
		MediaURLTemplate:   d.Cfg.MediaURLTemplate,
		AssetsHost:         d.Cfg.AssetsHost,
		AllowLocalWebhooks: d.Cfg.AllowLocalWebhooks,
		Profiles:           d.Profiles,
		SignatureWindow: httpsig.Window{
			MaxAge: d.Cfg.UCPSignatureMaxAge,
			Skew:   d.Cfg.UCPSignatureClockSkew,
		},
		Site:    site,
		Log:     d.Log,
		Metrics: d.Metrics,
		// A store's tool list follows its features and identity, which
		// the gateway caches per TTL tier (worst case:
		// .claude/rules/mcp-tools.md, internal/mcptool).
		ListTTL: d.Cfg.TenantCacheTTL,
		Version: d.Version,
	}
	// Identity runs inside the tenant middleware (the upstream token
	// probe needs the tenant). Auth is OPTIONAL — anonymous shopping
	// stays open; a present-but-invalid bearer gets the RFC 9728
	// challenge so MCP clients can (re-)run their OAuth flow.
	identityMW := identity.Middleware(
		identity.NewShopperVerifier(d.Django, d.Log), d.Log)
	// A platform's RFC 9421 signature is verified after the identity
	// check, and before the account challenge, which reads the same body
	// it read.
	mux.Handle("/mcp",
		tenantMW(tenant.RequireAgentCommerce(
			identityMW(mcpsrv.VerifyPlatformSignature(mcpDeps)(
				mcpsrv.RequireLinkedAccount(
					mcpsrv.Handler(mcpDeps)))))))
	// The store-admin MCP server: the store's own team, by role, read
	// only. A separate server with its own tools and authorization server
	// (Django's staff issuer on the platform's connect host); every call
	// needs a staff bearer bound to this store (internal/adminmcp).
	staffIssuer := adminmcp.NewStaffIssuer(d.Django, d.Cfg.StaffConnectHost)
	mux.Handle(adminmcp.Path,
		tenantMW(adminmcp.RequireStaff(
			adminmcp.NewVerifier(d.Django, d.Log), staffIssuer, d.Log)(
			adminmcp.Handler(adminmcp.Deps{
				Django:  d.Django,
				Site:    site,
				Log:     d.Log,
				Metrics: d.Metrics,
				ListTTL: d.Cfg.TenantCacheTTL,
				Version: d.Version,
				// Shared by every pod, so the call that answers an approval
				// request may reach any of them.
				StateSecret: d.Cfg.SigningKeyKEK,
			}))))
	mux.Handle("GET /.well-known/oauth-protected-resource"+adminmcp.Path,
		tenantMW(adminmcp.ResourceMetadataHandler(staffIssuer, d.Log)))
	// Public documents describing the MCP endpoint, readable cross-origin
	// (OPTIONS answers the CORS preflight). They share its gate: a store
	// without an MCP endpoint has nothing to describe.
	describeMCP := func(path string, h http.Handler) {
		gated := tenantMW(tenant.RequireAgentCommerce(h))
		mux.Handle("GET "+path, gated)
		mux.Handle("OPTIONS "+path, gated)
	}
	// The Server Card extension's reserved location: the streamable-HTTP
	// URL + /server-card. Both discovery documents point here.
	describeMCP("/mcp/server-card", mcpsrv.ServerCardHandler(d.Version, site))
	// The ARD manifest, which ARD consumers MUST fetch, and the AI
	// Catalog, which MCP Server Card discovery goes through.
	describeMCP("/.well-known/ard.json", mcpsrv.ARDHandler())
	describeMCP("/.well-known/ai-catalog.json", mcpsrv.AICatalogHandler())

	// Host-scoped so it cannot shadow a tenant path: Go's ServeMux
	// prefers a pattern carrying a host over a path-only one. The
	// documents are static and tenant-independent, so this route takes
	// no tenant middleware and resolves no tenant.
	mux.Handle("GET "+ucp.HandlerDocsHost+"/", ucp.HandlerDocsHandler())

	mux.Handle("GET /.well-known/ucp",
		tenantMW(tenant.RequireCheckout(
			ucp.ProfileHandler(d.Keys, d.Cfg.PaymentHandlerEnv, d.Log))))

	// Cluster-internal: Django's order events, from its outbox. Not tenant-scoped —
	// the event body carries the schema.
	mux.Handle("POST /internal/events/order-status", internalOrderEvents(
		d.Cfg.InternalSecret, orderEventDeps{
			Store: checkoutStore, Flow: checkoutFlow, Resolver: d.Resolver,
			Django: d.Django, Webhooks: d.Webhooks, Site: site,
			Log: d.Log, Metrics: d.Metrics,
		}))

	// ACP is always mounted; access is gated per tenant at request time
	// by the tenant's own acpBearerToken from tenant/resolve. A tenant
	// without one has ACP disabled and every bearer gets 401.
	acpMW := func(h http.Handler) http.Handler {
		return tenantSecretsMW(tenant.RequireCheckout(h))
	}
	acp.NewHandler(d.Django, checkoutStore, checkoutFlow, site, d.Log).
		Register(mux, acpMW)

	feedSvc := feeds.NewService(d.Django, d.Redis, d.Log, d.Metrics,
		d.Cfg.FeedImageURLTemplate, d.Cfg.AssetsHost,
		d.Cfg.FeedFreshTTL, d.Cfg.FeedStaleTTL, d.Version, site)
	feedMW := func(h http.Handler) http.Handler {
		return tenantMW(tenant.RequireProductFeeds(h))
	}
	mux.Handle("GET /feeds/google.xml", feedMW(feedSvc.Handler(feeds.KindGoogle)))
	mux.Handle("GET /feeds/meta.xml", feedMW(feedSvc.Handler(feeds.KindMeta)))
	mux.Handle("GET /feeds/tiktok.xml", feedMW(feedSvc.Handler(feeds.KindTikTok)))
	mux.Handle("GET /feeds/acp.json", feedMW(feedSvc.Handler(feeds.KindACP)))

	// Cluster-internal: lets Django drop a tenant's cached feeds when the
	// catalogue changes, instead of the merchant waiting out
	// FEED_FRESH_TTL. Registered here rather than beside the other
	// internal route because it needs feedSvc, which is built above.
	mux.Handle("POST /internal/feeds/invalidate", internalFeedInvalidate(
		d.Cfg.InternalSecret, feedSvc, d.Log))

	// Chat calls the same toolset in-process. The title is only ever
	// read from an MCP `initialize` response, which this path does not
	// serve — the shopper sees the store name through the system prompt
	// instead — so one shared instance is correct here. It carries every
	// tool; the bridge offers each store only its own (mcpsrv.Offered).
	aiBudget := ai.NewBudget(d.Redis, d.Django, d.Cfg.AIBudgetCheckTTL)
	chatSvc := chat.New(d.Cfg,
		mcpsrv.NewChatServer(mcpDeps),
		chat.NewStore(d.Redis, ledger, d.Cfg.ConversationTTL, d.Cfg.ChatMaxTurns),
		ai.NewQuota(d.Redis, ai.FeatureChat, chat.QuotaCaller,
			d.Cfg.ChatStoreTurnsPerHour, d.Cfg.ChatVisitorTurnsPerDay),
		aiBudget,
		d.Django,
		d.Log,
		d.Metrics,
		d.AIOpts...,
	)
	// The chat surface pays per token — it gets its own, stricter
	// per-(host, client) limiter on top of the global one. Whether chat is
	// on is a per-tenant question (aiProfile on tenant/resolve), so the
	// route is always mounted and the handler rejects unconfigured tenants.
	chatLimiter := httpmw.NewRateLimiter(
		d.Cfg.ChatRatePerMin, d.Cfg.ChatRateBurst, d.Metrics,
	)
	mux.Handle("POST /chat",
		tenantSecretsMW(tenant.RequireAgentCommerce(
			chatLimiter.Middleware()(chatSvc.Handler()))))

	// The page editor's assistant: the storefront's server calls it for a
	// person signed in to the store's editor, in the cluster (no public
	// route leads here). Its gate is the store's AI profile and the
	// editor's session, not agent commerce or staff AI access: this is
	// the store's own editor, not an outside AI app.
	assistant := builderassistant.New(d.Cfg, d.Django,
		adminmcp.NewEditor(adminmcp.Deps{
			Django: d.Django, Log: d.Log, Metrics: d.Metrics,
			Version: d.Version,
		}),
		ai.NewQuota(d.Redis, ai.FeatureBuilder, builderassistant.QuotaCaller,
			d.Cfg.BuilderAssistantStoreTurnsPerHour,
			d.Cfg.BuilderAssistantStaffTurnsPerDay),
		aiBudget, d.Log, d.Metrics, d.AIOpts...)
	mux.Handle("POST "+builderassistant.Path,
		tenantSecretsMW(assistant.Handler()))
	mux.Handle("POST "+builderassistant.PlanPath,
		tenantSecretsMW(assistant.PlanHandler()))

	limiter := httpmw.NewRateLimiter(
		d.Cfg.RateLimitPerMin, d.Cfg.RateLimitBurst, d.Metrics,
	)
	return withGlobalChain(mux, d.Log, d.Metrics, limiter)
}

// withGlobalChain wraps the mux in the middleware every route shares,
// built from the mux outwards.
func withGlobalChain(
	mux *http.ServeMux, log *slog.Logger, metrics *obs.Metrics,
	limiter *httpmw.RateLimiter,
) http.Handler {
	// Recover is innermost, so a handler panic reaches Metrics and
	// Logging as a 500 and its line carries the request id and tenant.
	// It hands the mux the request it got, and Metrics, directly around
	// it, sees r.Pattern, which the mux sets during routing.
	h := httpmw.Recover(log)(unrouted(mux))
	h = httpmw.Metrics(metrics)(h)
	// Outside Metrics: it hands the mux a new request, whose r.Pattern
	// Metrics would not see.
	h = django.RelayCaller(h)
	h = exceptInCluster(limiter.Middleware(), h)
	h = httpmw.Logging(log)(h)
	h = httpmw.RequestID()(h)
	return surfaceErrors(h)
}

// surfaceErrors mounts a surface's error shape on its paths, outermost,
// so every answer written before its handler takes it. Only ACP's spec
// fixes the body of every error. /mcp mounts none: its transport (the
// MCP SDK) answers HTTP-level errors in plain text itself.
func surfaceErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, acp.PathPrefix) {
			r = r.WithContext(httpmw.WithErrorWriter(
				r.Context(), acp.WriteRouteError))
		}
		next.ServeHTTP(w, r)
	})
}

// unrouted answers a request no route serves in its surface's error
// shape, when the surface mounted one: the mux's own 404 and 405 are
// text/plain. The status and the 405's Allow header stay the mux's.
func unrouted(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write, ok := httpmw.SurfaceErrorWriter(r)
		if !ok {
			mux.ServeHTTP(w, r)
			return
		}
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		// The mux's own handlers have no side effects, so they can be run
		// once to read their answer.
		probe := &muxAnswer{header: http.Header{}}
		h.ServeHTTP(probe, r)
		switch probe.status {
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			if allow := probe.header.Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow)
			}
			write(w, probe.status,
				strings.ToLower(http.StatusText(probe.status)))
		default:
			// A redirect to the cleaned path.
			mux.ServeHTTP(w, r)
		}
	})
}

// muxAnswer records the status and headers one of the mux's own
// handlers answers with, and drops its body.
type muxAnswer struct {
	header http.Header
	status int
}

func (a *muxAnswer) Header() http.Header { return a.header }

func (a *muxAnswer) WriteHeader(status int) { a.status = status }

func (a *muxAnswer) Write(b []byte) (int, error) { return len(b), nil }

// exceptInCluster applies mw to every route but those only callers in
// the cluster have a reason to call: /internal/*, Django's own workers
// pushing over the cluster Service, authenticated by the shared secret,
// and the page editor's assistant, which the storefront's server calls.
// The one public ingress whose prefix reaches them is the payments host
// (every path there comes to the gateway, for the handler documents under
// their version paths), and it is no store: the tenant middleware refuses
// the assistant there with the unknown store's 404 before any handler
// runs, and /internal/* still needs the shared secret. Both callers' pods
// stand for every caller behind them, so a per-client bucket would lump
// them together: it would throttle a burst of events from one Celery pod,
// and Django's outbox would wait out its backoff after each 429, and
// every editor of every store on one storefront pod would share one
// bucket. The assistant is bounded by its own turn quota per store and
// per staff member instead.
func exceptInCluster(
	mw func(http.Handler) http.Handler, next http.Handler,
) http.Handler {
	limited := mw(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/internal/") ||
			r.URL.Path == builderassistant.Path ||
			r.URL.Path == builderassistant.PlanPath {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}
