package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// Deployment environments. ENV is validated against this set so a typo
// cannot silently select the strict production behaviour (or, worse, a
// relaxed one). Staging is a public cluster, so it keeps production's
// network rules, but platforms must see it as a sandbox.
const (
	EnvProduction  = "production"
	EnvStaging     = "staging"
	EnvDevelopment = "development"
	EnvTest        = "test"
)

// Values of Config.PaymentHandlerEnv: the two environments the UCP
// payment handler's config schema admits.
const (
	HandlerEnvProduction = "production"
	HandlerEnvSandbox    = "sandbox"
)

// minInternalSecretLen is the shortest INTERNAL_EVENTS_SECRET production
// and staging accept: a placeholder such as .env.example's is shorter,
// and `openssl rand -hex 32`, how the platform makes its shared
// secrets, gives 64.
const minInternalSecretLen = 32

// maxOrderCreateAttempts bounds ORDER_CREATE_ATTEMPTS by Django's budget
// for the orders the gateway creates from one cart (order_create_anon,
// 10 a minute per cart, core/api/throttling.py OrderCreateAnonThrottle):
// a completion that spends at most half of it leaves the next complete,
// which resumes it, room to ask again within the same minute.
const maxOrderCreateAttempts = 5

// signingKEKBytes is the length of SIGNING_KEY_ENCRYPTION_KEY once
// decoded: an AES-256 key.
const signingKEKBytes = 32

// Config holds every per-instance setting. Per-tenant values (branding,
// locale, feature flags, publishable keys) are served by Django's
// tenant/resolve endpoint at request time and must never appear here.
type Config struct {
	ListenAddr string
	Env        string
	LogLevel   slog.Level

	// AllowLocalWebhooks relaxes UCP webhook-endpoint validation to any
	// http(s) host. Derived from Env here — and only here — so handlers
	// consume a value, not an environment check: development and the
	// e2e suite register httptest servers on 127.0.0.1, while production
	// must never originate requests to anything but a public https
	// endpoint.
	AllowLocalWebhooks bool
	// PaymentHandlerEnv is what the UCP payment handler advertises as its
	// `environment`. Only the production deployment reads as production:
	// every other Env is a sandbox, so a platform keeps its test traffic
	// out of live order flow. Derived from Env here, like
	// AllowLocalWebhooks.
	PaymentHandlerEnv string

	// DjangoBaseURL is the in-cluster API root, e.g.
	// http://backend-service/api/v1 (no trailing slash).
	DjangoBaseURL string
	// DjangoPublicHost is sent as X-Forwarded-Host on calls that are not
	// scoped to a tenant (tenant/resolve and the health ping) so
	// Django's ALLOWED_HOSTS + TenantMainMiddleware checks pass.
	// Point it at the PLATFORM control-plane host (the public-schema
	// TenantDomain created by ``manage.py bootstrap_platform``) — both
	// endpoints live on Django's public urlconf. Tenant-scoped calls
	// send the tenant's own domain instead.
	DjangoPublicHost string
	// InternalSecret authenticates Django's order-event pushes to
	// /internal/* routes.
	InternalSecret string
	// SigningKeyKEK is the AES-256 key that seals each store's UCP
	// signing key in Redis (ucp.Keys), so neither Redis nor its files
	// and their backups hold in clear the key that signs a store's order
	// webhooks. The key that authenticates /mcp/admin's request states is
	// derived from it (adminmcp.Deps.StateSecret). Never logged.
	SigningKeyKEK []byte

	RedisURL string

	// AssetsHost is the PLATFORM media origin (e.g. assets.example.com),
	// used for every tenant that has not opted into white-label asset
	// URLs — which, per the infra repo's docs/tenant-onboarding.md, is
	// the default: assets hosts are not provisioned per tenant. A tenant that HAS opted in
	// carries its own host in TenantConfig.AssetsDomain, which wins.
	// Deliberately has no default: guessing a hostname here is what
	// produced unreachable image URLs, and an empty value now yields an
	// empty image URL instead.
	AssetsHost string

	// StaffConnectHost is the platform host where a store's staff connect
	// an AI app to /mcp/admin: Django's staff OAuth issuer
	// (connect.grooveshop.space), named as the authorization server in
	// /mcp/admin's protected-resource metadata. A platform host, never a
	// tenant's, and required: the staff tools are unusable without it.
	StaffConnectHost string

	// StorefrontDefaultLocale is the language the storefront's
	// unprefixed pages render: its build-time DEFAULT_LOCALE
	// (i18n/locales.ts), the same on every tenant whatever the tenant's
	// own default. Every other language lives under /<code>, so a link
	// into the storefront names its language only when it differs
	// (storefront.Site). Platform config, required: a guess would send
	// shoppers to pages in the wrong language with nothing reporting it.
	StorefrontDefaultLocale string

	// MediaURLTemplate builds public product-image URLs. Placeholders:
	// {assets_host} (resolved via media.Host), {schema} (tenant schema),
	// {path} (relative mainImagePath). The full media-stream segment list
	// lives in the template so the MT cutover is a config flip.
	MediaURLTemplate string

	TenantCacheTTL   time.Duration
	NegativeCacheTTL time.Duration
	UpstreamTimeout  time.Duration

	// OrderCreateAttempts bounds how often a completion sends its order
	// when Django leaves the outcome unknown (a lost connection, a 5xx,
	// a timeout), and OrderCreateRetryDelay is the wait before each
	// repeat. Django answers a repeat with the order the checkout
	// placed, so a repeat never orders twice. Every attempt shares the
	// order's one UPSTREAM_TIMEOUT of the completion's budget, so a
	// repeat follows only a quick failure.
	OrderCreateAttempts   int
	OrderCreateRetryDelay time.Duration

	// UCPSignatureMaxAge is how long after its created time a platform's
	// request signature verifies, and UCPSignatureClockSkew the clock
	// difference allowed against its created and expires. Each is
	// checked only when the signature carries it: UCP makes created
	// optional (httpsig.Window).
	UCPSignatureMaxAge    time.Duration
	UCPSignatureClockSkew time.Duration

	RateLimitPerMin int
	RateLimitBurst  int
	// RedisRoomBytes is how much of the gateway's Redis each kind of value
	// callers cause (room.Pool: guests' checkouts, customers', the chat, the answers
	// idempotency keys keep) may hold. The pools, the feeds and the orders share its maxmemory
	// (docs/redis-room.md).
	RedisRoomBytes int

	// FeedImageURLTemplate builds feed image URLs — Meta/TikTok require
	// >=500x500 JPEG/PNG (never WebP), hence a separate template from
	// MediaURLTemplate. Same placeholders. Its default is the storefront's
	// SEARCH_IMAGE_VARIANT (shared/utils/mediaStream.ts), so Google sees
	// one URL per image; its background is #FFFFFF, written %23FFFFFF,
	// because media-stream reads a colour only with its '#'.
	FeedImageURLTemplate string
	FeedFreshTTL         time.Duration
	FeedStaleTTL         time.Duration

	// Chat (first-party shopping assistant), spoken over the
	// OpenAI-compatible chat-completions protocol. Provider, base URL,
	// model, API key and reasoning effort are per-tenant: they arrive on
	// tenant/resolve (aiProfile), never from the environment.
	ChatMaxTokens     int
	ChatMaxTurns      int
	ChatMaxIterations int
	// ChatTurnTimeout bounds a turn's model calls and when a tool call
	// may start, counted from the turn's start; a running tool call is
	// never cut by it.
	ChatTurnTimeout time.Duration
	// ChatBrandGuideTimeout bounds the optional read of a store's brand
	// guide from Django at the start of a chat turn. Far shorter than
	// UPSTREAM_TIMEOUT so a hanging Django delays at most one turn briefly
	// before the turn proceeds without the guide and remembers the failure.
	ChatBrandGuideTimeout time.Duration
	ChatRatePerMin        int
	ChatRateBurst         int
	// Cost ceilings shared by every gateway pod (Redis): turns per store
	// per clock hour, and per visitor IP per store per day. The per-minute
	// limiter above stops bursts; these bound what a patient or
	// IP-rotating caller can spend on a store's model key.
	ChatStoreTurnsPerHour  int
	ChatVisitorTurnsPerDay int
	ConversationTTL        time.Duration
	ChatMaxMessageLen      int
	// AIBudgetCheckTTL is how long Redis caches a store's monthly AI
	// token budget status (ok or exhausted) from Django.
	AIBudgetCheckTTL time.Duration

	// The page editor's assistant (POST /builder/assistant), on the same
	// per-tenant AI profile as the chat. A turn makes at most
	// BuilderAssistantMaxIterations model calls of up to
	// BuilderAssistantMaxTokens each, within BuilderAssistantTurnTimeout
	// (as ChatTurnTimeout bounds a chat turn). A request is at most
	// BuilderAssistantMaxBodyBytes (it carries the whole working copy of
	// the edited document) and BuilderAssistantMaxHistory earlier
	// messages. Shared by every pod (Redis): turns per store per clock
	// hour and per staff member per store per UTC day.
	BuilderAssistantMaxIterations     int
	BuilderAssistantMaxTokens         int
	BuilderAssistantTurnTimeout       time.Duration
	BuilderAssistantMaxBodyBytes      int
	BuilderAssistantMaxHistory        int
	BuilderAssistantStoreTurnsPerHour int
	BuilderAssistantStaffTurnsPerDay  int

	// The assistant's plan mode reads a person's reference (screenshots,
	// one HTML file) into a page plan. Every cap of what a reference may
	// be: at most BuilderReferenceMaxImages images of up to
	// BuilderReferenceMaxImageBytes each (as sent, before the gateway
	// re-encodes them as JPEG at BuilderReferenceJPEGQuality) and
	// BuilderReferenceMaxImageEdge pixels wide and tall, an HTML file of
	// up to BuilderReferenceMaxHTMLBytes read into an outline of up to
	// BuilderReferenceMaxOutlineChars characters. A plan request is up to
	// BuilderReferenceMaxBodyBytes (this mode only: the images are in it).
	// At most BuilderReferenceMaxConcurrent references are prepared at once
	// per pod (their bodies and decoded images are the memory guard). A
	// change turn that builds a confirmed plan makes up to
	// BuilderReferenceBuildMaxIterations model calls (a page of sections
	// takes a read and a write each) within
	// BuilderReferenceBuildTurnTimeout. The model's plan is up to
	// BuilderReferencePlanMaxTokens long, and its
	// lists hold BuilderReferencePlanMaxItems entries of up to
	// BuilderReferencePlanMaxFieldChars characters each.
	BuilderReferenceMaxImages          int
	BuilderReferenceMaxImageBytes      int
	BuilderReferenceMaxImageEdge       int
	BuilderReferenceJPEGQuality        int
	BuilderReferenceMaxHTMLBytes       int
	BuilderReferenceMaxOutlineChars    int
	BuilderReferenceMaxBodyBytes       int
	BuilderReferenceMaxConcurrent      int
	BuilderReferenceBuildMaxIterations int
	BuilderReferenceBuildTurnTimeout   time.Duration
	BuilderReferencePlanMaxTokens      int
	BuilderReferencePlanMaxItems       int
	BuilderReferencePlanMaxFieldChars  int
}

// LoadPlan reads only what the builder assistant's plan mode is bounded
// by, for a tool that runs it outside the gateway (cmd/plan-eval): the
// same variables and defaults as Load.
func LoadPlan() (Config, error) {
	var cfg Config
	if err := cfg.loadPlan(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadPlan reads the plan mode's caps and the assistant's turn timeout.
func (cfg *Config) loadPlan() error {
	var err error
	if cfg.BuilderAssistantTurnTimeout, err = positiveOr("BUILDER_ASSISTANT_TURN_TIMEOUT", 2*time.Minute, time.ParseDuration); err != nil {
		return err
	}
	for _, c := range []struct {
		key string
		def int
		to  *int
	}{
		{"BUILDER_REFERENCE_MAX_IMAGES", 3, &cfg.BuilderReferenceMaxImages},
		{"BUILDER_REFERENCE_MAX_IMAGE_BYTES", 3 << 20, &cfg.BuilderReferenceMaxImageBytes},
		{"BUILDER_REFERENCE_MAX_IMAGE_EDGE", 1540, &cfg.BuilderReferenceMaxImageEdge},
		{"BUILDER_REFERENCE_JPEG_QUALITY", 85, &cfg.BuilderReferenceJPEGQuality},
		{"BUILDER_REFERENCE_MAX_HTML_BYTES", 512 << 10, &cfg.BuilderReferenceMaxHTMLBytes},
		{"BUILDER_REFERENCE_MAX_OUTLINE_CHARS", 12000, &cfg.BuilderReferenceMaxOutlineChars},
		{"BUILDER_REFERENCE_MAX_BODY_BYTES", 17 << 20, &cfg.BuilderReferenceMaxBodyBytes},
		{"BUILDER_REFERENCE_MAX_CONCURRENT", 1, &cfg.BuilderReferenceMaxConcurrent},
		{"BUILDER_REFERENCE_BUILD_MAX_ITERATIONS", 40, &cfg.BuilderReferenceBuildMaxIterations},
		{"BUILDER_REFERENCE_PLAN_MAX_TOKENS", 8192, &cfg.BuilderReferencePlanMaxTokens},
		{"BUILDER_REFERENCE_PLAN_MAX_ITEMS", 12, &cfg.BuilderReferencePlanMaxItems},
		{"BUILDER_REFERENCE_PLAN_MAX_FIELD_CHARS", 500, &cfg.BuilderReferencePlanMaxFieldChars},
	} {
		if *c.to, err = positiveOr(c.key, c.def, strconv.Atoi); err != nil {
			return err
		}
	}
	if cfg.BuilderReferenceBuildTurnTimeout, err = positiveOr("BUILDER_REFERENCE_BUILD_TURN_TIMEOUT", 5*time.Minute, time.ParseDuration); err != nil {
		return err
	}
	if cfg.BuilderReferenceJPEGQuality > 100 {
		return fmt.Errorf(
			"config: BUILDER_REFERENCE_JPEG_QUALITY must be at most 100 (got %d)",
			cfg.BuilderReferenceJPEGQuality)
	}
	return nil
}

// Load reads the environment and fails fast on missing or malformed
// values so a misconfigured pod crashes at startup instead of serving
// errors.
func Load() (Config, error) {
	cfg := Config{
		ListenAddr:              envOr("LISTEN_ADDR", ":8080"),
		Env:                     envOr("ENV", EnvProduction),
		DjangoBaseURL:           strings.TrimRight(os.Getenv("DJANGO_BASE_URL"), "/"),
		DjangoPublicHost:        os.Getenv("DJANGO_PUBLIC_HOST"),
		InternalSecret:          os.Getenv("INTERNAL_EVENTS_SECRET"),
		RedisURL:                os.Getenv("REDIS_URL"),
		AssetsHost:              os.Getenv("ASSETS_HOST"),
		StaffConnectHost:        os.Getenv("STAFF_CONNECT_HOST"),
		StorefrontDefaultLocale: os.Getenv("STOREFRONT_DEFAULT_LOCALE"),
		MediaURLTemplate: envOr("MEDIA_IMAGE_URL_TEMPLATE",
			"https://{assets_host}/media_stream-image/{path}"+
				"/800/800/contain/entropy/transparent/5/80.webp"),
		FeedImageURLTemplate: envOr("FEED_IMAGE_URL_TEMPLATE",
			"https://{assets_host}/media_stream-image/{path}"+
				"/1000/1000/contain/center/%23FFFFFF/5/85.jpeg"),
	}

	// The secret's minimum length is folded from ENV here, with the
	// other environment differences.
	var minSecretLen int
	switch cfg.Env {
	case EnvProduction:
		cfg.PaymentHandlerEnv = HandlerEnvProduction
		minSecretLen = minInternalSecretLen
	case EnvStaging:
		cfg.PaymentHandlerEnv = HandlerEnvSandbox
		minSecretLen = minInternalSecretLen
	case EnvDevelopment, EnvTest:
		cfg.AllowLocalWebhooks = true
		cfg.PaymentHandlerEnv = HandlerEnvSandbox
	default:
		return Config{}, fmt.Errorf(
			"config: ENV must be %s, %s, %s or %s (got %q)",
			EnvProduction, EnvStaging, EnvDevelopment, EnvTest, cfg.Env)
	}
	if err := cfg.LogLevel.UnmarshalText(
		[]byte(envOr("LOG_LEVEL", "info"))); err != nil {
		return Config{}, fmt.Errorf("config: LOG_LEVEL: %w", err)
	}

	var err error
	if cfg.TenantCacheTTL, err = positiveOr("TENANT_CACHE_TTL", 5*time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.NegativeCacheTTL, err = positiveOr("TENANT_NEGATIVE_CACHE_TTL", time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.UpstreamTimeout, err = positiveOr("UPSTREAM_TIMEOUT", 10*time.Second, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.OrderCreateAttempts, err = positiveOr("ORDER_CREATE_ATTEMPTS", 3, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.OrderCreateRetryDelay, err = positiveOr("ORDER_CREATE_RETRY_DELAY", 2*time.Second, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.UCPSignatureMaxAge, err = positiveOr("UCP_SIGNATURE_MAX_AGE", 5*time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.UCPSignatureClockSkew, err = positiveOr("UCP_SIGNATURE_CLOCK_SKEW", time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitPerMin, err = positiveOr("RATE_LIMIT_PER_MIN", 120, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitBurst, err = positiveOr("RATE_LIMIT_BURST", 40, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.RedisRoomBytes, err = positiveOr("REDIS_ROOM_BYTES", 20<<20, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.RedisRoomBytes < minRedisRoom {
		return Config{}, fmt.Errorf("config: REDIS_ROOM_BYTES (%d) must be "+
			"at least %d, or a caller's share of it holds no conversation",
			cfg.RedisRoomBytes, minRedisRoom)
	}
	if cfg.ChatMaxTokens, err = positiveOr("CHAT_MAX_TOKENS", 2048, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatMaxTurns, err = positiveOr("CHAT_MAX_TURNS", 40, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatMaxIterations, err = positiveOr("CHAT_MAX_ITERATIONS", 6, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatTurnTimeout, err = positiveOr("CHAT_TURN_TIMEOUT", time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.ChatBrandGuideTimeout, err = positiveOr("CHAT_BRAND_GUIDE_TIMEOUT", 2*time.Second, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.ChatRatePerMin, err = positiveOr("CHAT_RATE_LIMIT_PER_MIN", 20, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatRateBurst, err = positiveOr("CHAT_RATE_LIMIT_BURST", 5, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatStoreTurnsPerHour, err = positiveOr("CHAT_STORE_TURNS_PER_HOUR", 200, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatVisitorTurnsPerDay, err = positiveOr("CHAT_VISITOR_TURNS_PER_DAY", 30, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ChatMaxMessageLen, err = positiveOr("CHAT_MAX_MESSAGE_LEN", 2000, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.ConversationTTL, err = positiveOr("CHAT_CONVERSATION_TTL", 24*time.Hour, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.AIBudgetCheckTTL, err = positiveOr("AI_BUDGET_CHECK_TTL", time.Minute, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantMaxIterations, err = positiveOr("BUILDER_ASSISTANT_MAX_ITERATIONS", 10, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantMaxTokens, err = positiveOr("BUILDER_ASSISTANT_MAX_TOKENS", 4096, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantMaxBodyBytes, err = positiveOr("BUILDER_ASSISTANT_MAX_BODY_BYTES", 1<<20, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantMaxHistory, err = positiveOr("BUILDER_ASSISTANT_MAX_HISTORY", 20, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantStoreTurnsPerHour, err = positiveOr("BUILDER_ASSISTANT_STORE_TURNS_PER_HOUR", 120, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if cfg.BuilderAssistantStaffTurnsPerDay, err = positiveOr("BUILDER_ASSISTANT_STAFF_TURNS_PER_DAY", 100, strconv.Atoi); err != nil {
		return Config{}, err
	}
	if err = cfg.loadPlan(); err != nil {
		return Config{}, err
	}
	if cfg.FeedFreshTTL, err = positiveOr("FEED_FRESH_TTL", 6*time.Hour, time.ParseDuration); err != nil {
		return Config{}, err
	}
	if cfg.FeedStaleTTL, err = positiveOr("FEED_STALE_TTL", 24*time.Hour, time.ParseDuration); err != nil {
		return Config{}, err
	}

	var missing []string
	if cfg.DjangoBaseURL == "" {
		missing = append(missing, "DJANGO_BASE_URL")
	}
	if cfg.DjangoPublicHost == "" {
		missing = append(missing, "DJANGO_PUBLIC_HOST")
	}
	if cfg.RedisURL == "" {
		missing = append(missing, "REDIS_URL")
	}
	if cfg.InternalSecret == "" {
		missing = append(missing, "INTERNAL_EVENTS_SECRET")
	}
	// Required rather than defaulted: every deployment serves product
	// images, and the previous behaviour — deriving assets.<tenant
	// domain> — produced URLs that resolve nowhere for any tenant on the
	// documented onboarding path. Feeds and agent responses carry those
	// URLs to Meta, TikTok and shopping agents, none of which report a
	// broken image back. Crash at startup instead.
	if cfg.AssetsHost == "" {
		missing = append(missing, "ASSETS_HOST")
	}
	if cfg.StorefrontDefaultLocale == "" {
		missing = append(missing, "STOREFRONT_DEFAULT_LOCALE")
	}
	if cfg.StaffConnectHost == "" {
		missing = append(missing, "STAFF_CONNECT_HOST")
	}
	kek := os.Getenv("SIGNING_KEY_ENCRYPTION_KEY")
	if kek == "" {
		missing = append(missing, "SIGNING_KEY_ENCRYPTION_KEY")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf(
			"config: missing required env vars: %s",
			strings.Join(missing, ", "),
		)
	}
	// Each is put behind https:// or sent as a Host header as it is, so
	// a scheme, a path or a stray space would build URLs that resolve
	// nowhere (the staff issuer's address among them) with no error.
	// url.Parse is no check here: it reads a bare host:port as a scheme.
	// The value is not echoed: one with an @ may carry a credential.
	for _, h := range []struct{ name, value string }{
		{"DJANGO_PUBLIC_HOST", cfg.DjangoPublicHost},
		{"ASSETS_HOST", cfg.AssetsHost},
		{"STAFF_CONNECT_HOST", cfg.StaffConnectHost},
	} {
		if strings.ContainsAny(h.value, "/?#@ \t\r\n") {
			return Config{}, fmt.Errorf(
				"config: %s must be a bare host such as example.com, "+
					"without scheme, user info or path", h.name)
		}
	}
	// A path segment of the storefront's routes: a bare lowercase
	// language code, as its locale codes are.
	if !localeCode.MatchString(cfg.StorefrontDefaultLocale) {
		return Config{}, fmt.Errorf(
			"config: STOREFRONT_DEFAULT_LOCALE must be a lowercase "+
				"language code such as el (got %q)",
			cfg.StorefrontDefaultLocale)
	}
	if err := checkBaseURL("DJANGO_BASE_URL", cfg.DjangoBaseURL); err != nil {
		return Config{}, err
	}
	for _, t := range []struct{ name, value string }{
		{"MEDIA_IMAGE_URL_TEMPLATE", cfg.MediaURLTemplate},
		{"FEED_IMAGE_URL_TEMPLATE", cfg.FeedImageURLTemplate},
	} {
		if err := checkImageURLTemplate(
			t.name, t.value, cfg.AssetsHost); err != nil {
			return Config{}, err
		}
	}
	if err := checkInternalSecret(cfg.InternalSecret, minSecretLen); err != nil {
		return Config{}, err
	}
	if cfg.SigningKeyKEK, err = decodeKEK(kek); err != nil {
		return Config{}, err
	}
	// Every send of an order spends the cart's order-creation budget at
	// Django, and a completion's sends must leave room for the next
	// complete's.
	if cfg.OrderCreateAttempts > maxOrderCreateAttempts {
		return Config{}, fmt.Errorf(
			"config: ORDER_CREATE_ATTEMPTS must be at most %d (got %d)",
			maxOrderCreateAttempts, cfg.OrderCreateAttempts)
	}
	// The repeats wait inside the order's one upstream timeout: waits
	// that fill it leave the last repeat no time to be sent. The delay is
	// held to the timeout's share per wait, never multiplied: a long
	// delay times the waits overflows a Duration.
	if waits := time.Duration(cfg.OrderCreateAttempts - 1); waits > 0 &&
		cfg.OrderCreateRetryDelay > (cfg.UpstreamTimeout-1)/waits {
		return Config{}, fmt.Errorf(
			"config: ORDER_CREATE_ATTEMPTS (%d) waits of "+
				"ORDER_CREATE_RETRY_DELAY (%s) between them must take less "+
				"than UPSTREAM_TIMEOUT (%s)", cfg.OrderCreateAttempts,
			cfg.OrderCreateRetryDelay, cfg.UpstreamTimeout)
	}
	// A stale window shorter than the fresh one expires a cached feed
	// before it is ever served stale.
	if cfg.FeedStaleTTL < cfg.FeedFreshTTL {
		return Config{}, fmt.Errorf(
			"config: FEED_STALE_TTL (%s) must not be shorter than "+
				"FEED_FRESH_TTL (%s)", cfg.FeedStaleTTL, cfg.FeedFreshTTL)
	}
	return cfg, nil
}

// minRedisRoom is the least room a pool works with: a caller's share of it (a
// sixth, internal/room) holds a chat of CHAT_MAX_TURNS long turns, which is
// longer than any checkout.
const minRedisRoom = 4 << 20

var localeCode = regexp.MustCompile(`^[a-z]{2,3}$`)

// checkBaseURL refuses a base URL that paths cannot be appended to: the
// Django client concatenates them, and the chat client resolves them
// against it, which drops a query or fragment. The value is not echoed:
// user info would carry a credential.
func checkBaseURL(name, value string) error {
	u, err := url.Parse(value)
	if err != nil || !isHTTPURL(u) || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" {
		return fmt.Errorf(
			"config: %s must be an absolute http or https URL with a "+
				"host and no user info, query or fragment", name)
	}
	return nil
}

func isHTTPURL(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" &&
		u.User == nil
}

// checkImageURLTemplate refuses a template whose URLs would be wrong for
// every product: without {path} each names one image, without
// {assets_host} a tenant's own assets host is ignored, and a misspelt
// placeholder is published as it is. A '#' starts a fragment no client
// sends, so media-stream gets a cut path (a colour is written %23). It is
// expanded as media.ImageURL expands it, with the platform's assets host,
// so a template that cannot take that host (a port after one that has its
// own) is refused. The value is not echoed: user info would carry a
// credential.
func checkImageURLTemplate(name, value, assetsHost string) error {
	expanded := strings.NewReplacer(
		"{assets_host}", assetsHost,
		"{schema}", "schema",
		"{path}", "path",
	).Replace(value)
	u, err := url.Parse(expanded)
	if !strings.Contains(value, "{assets_host}") ||
		!strings.Contains(value, "{path}") ||
		strings.ContainsAny(expanded, "{}#") ||
		err != nil || !isHTTPURL(u) {
		return fmt.Errorf(
			"config: %s must expand, with ASSETS_HOST, to an absolute "+
				"http or https URL without user info or '#' (write a "+
				"colour as %%23); it must contain {assets_host} and "+
				"{path}, and no placeholder but those and {schema}", name)
	}
	return nil
}

// checkInternalSecret refuses a secret that cannot authenticate: it is
// sent and received as a header value, so a control character (a
// trailing newline from a file) makes Go refuse every request carrying
// it, and a receiving server trims leading and trailing blanks before
// comparing. The secret itself is never echoed.
func checkInternalSecret(secret string, minLen int) error {
	if !httpguts.ValidHeaderFieldValue(secret) ||
		strings.Trim(secret, " \t") != secret {
		return errors.New("config: INTERNAL_EVENTS_SECRET must not " +
			"contain control characters or start or end with whitespace")
	}
	if len(secret) < minLen {
		return fmt.Errorf("config: INTERNAL_EVENTS_SECRET must be at "+
			"least %d characters in this ENV", minLen)
	}
	return nil
}

// decodeKEK reads SIGNING_KEY_ENCRYPTION_KEY: standard base64 (`openssl
// rand -base64 32`) of exactly signingKEKBytes. The error never repeats
// the value.
func decodeKEK(value string) ([]byte, error) {
	kek, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(kek) != signingKEKBytes {
		return nil, fmt.Errorf("config: SIGNING_KEY_ENCRYPTION_KEY must "+
			"be %d random bytes in standard base64, as openssl rand "+
			"-base64 %d makes them", signingKEKBytes, signingKEKBytes)
	}
	return kek, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// positiveOr reads key through parse, returning def when the variable is
// unset and a key-labelled error when it is set but malformed or not
// positive. Every numeric setting is a TTL, timeout or limit, and zero
// is never a working value for one: a 0 TTL writes Redis keys that never
// expire, a 0 rate blocks each client forever after its burst.
func positiveOr[T int | time.Duration](
	key string, def T, parse func(string) (T, error),
) (T, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	out, err := parse(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", key, err)
	}
	if out <= 0 {
		return 0, fmt.Errorf("config: %s must be positive (got %q)", key, v)
	}
	return out, nil
}
