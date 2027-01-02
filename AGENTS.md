# AGENTS.md

Guidance for AI coding agents working in `grooveshop-agent-gateway`. Read this file first, then read the matching `.claude/rules/*.md` before editing any package.

## Project overview

Go microservice that makes every GrooveShop store AI-shoppable. It is a stateless **protocol adapter**: all commerce state lives in Django (camelCase REST API), sessions and caches live in Redis, and it holds no database or PSP secrets.

| Path | Surface | Rule |
|---|---|---|
| `POST /mcp` | Shopper MCP server (stateless streamable HTTP): commerce, UCP checkout, `get_order`, and OAuth account tools | `.claude/rules/mcp-tools.md`, `store-features.md`, `ucp.md`, `ucp-signatures.md` |
| `POST /mcp/admin` | Store-admin MCP server: staff reads, page-builder draft edits (never publishes), MCP Apps draft view, and Django-registered store actions | `.claude/rules/adminmcp.md`, `identity.md` |
| `GET /mcp/server-card`, `/.well-known/ard.json`, `/.well-known/ai-catalog.json` | Agent discovery manifests derived from the store's live toolset | `.claude/rules/mcp-tools.md` |
| `GET /.well-known/ucp` | UCP business profile (`2026-08-25`) and `space.grooveshop.payments` handler | `.claude/rules/ucp.md` |
| `/acp/*` | ACP agentic checkout REST (`2026-04-17`) | `.claude/rules/acp.md`, `checkout.md` |
| `/feeds/*` | Product feeds (`google.xml`, `meta.xml`, `tiktok.xml`, `acp.json`) | `.claude/rules/feeds.md` |
| `POST /chat` | Storefront shopping chatbot (SSE) using the store's own AI profile | `.claude/rules/chat-sse-contract.md` |
| `POST /builder/assistant`, `/plan` | Cluster-only page editor AI assistant (SSE) on a working copy; never writes to Django | `.claude/rules/builder-assistant-sse.md`, `adminmcp.md` |
| `/internal/*` | Cluster-only shared-secret endpoints: Django order events (`/internal/events/order-status`) and feed invalidation (`/internal/feeds/invalidate`) | `.claude/rules/ucp-signatures.md`, `feeds.md` |
| `GET /healthz`, `/readyz`, `/metrics` | Liveness, readiness (Redis + signing-key check, never Django), Prometheus metrics | `.claude/rules/httpmw-obs.md` |

## Commands

Run from the repository root (wrapped by the `/gateway-test` skill):

```bash
go build ./...                                        # Compile
go test ./internal/...                                # Unit tests
go test -tags integration ./internal/integration/...  # Docker-backed integration tests
go test -tags realstack ./internal/realstack/...      # Real Django stack (images, ~12 min)
golangci-lint run                                     # Lint (v2 config)
go tool govulncheck ./...                             # Reachable vulnerability check
go mod tidy -diff                                     # Check go.mod and go.sum are tidy
go run ./cmd/gateway                                  # Run (needs .env vars exported)
docker build -t agent-gateway .                       # Production image
```

- **Do not pass `-race` locally**: local Go builds with `CGO_ENABLED=0` and no C compiler, so `-race` fails immediately. CI (`ci.yml`) runs `-race` and enforces `COVERAGE_FLOOR` across unit + integration coverage.
- **Docs claims**: PRs run `docs-claims.yml` (`grooveshop-docs` `claims.yml`). If a change moves or deletes a cited path, fix the pages in a `grooveshop-docs` PR on a branch of the same name and re-run.
- **Contract reviewer**: use `.claude/agents/gateway-contract-reviewer.md` before opening a PR.

## Releasing and What's new

- **Releases**: a release is a pushed `vX.Y.Z` tag. Before tagging, run an independent review of `git diff <last tag> origin/main` briefed with code (not conclusions). `release.yml` gates on `real-stack.yml`, tidy, image build, and `govulncheck`.
- **What's new**: staff-visible changes ship with `whats-new/<slug>.yaml` (Greek and English). Every `feat`, `fix`, and `perf` PR declares `What's new: whats-new/<slug>.yaml`, `What's new: in <repo>#<n>`, or `What's new: none` (see Django's [`docs/whats-new.md`](https://github.com/vasilistotskas/grooveshop-django-api/blob/main/docs/whats-new.md)).

## Architecture

Each row imports only rows below it, and within a row only along arrows (`go list -f '{{.Imports}}'`):

```text
cmd/gateway    cmd/ucp-sign                  wiring and serve; sign as a platform
cmd/plan-eval → planeval → builderassistant  plan-mode quality set
internal/server                              mux assembly, /internal/* routes
chat → mcpsrv, modelloop    builderassistant → adminmcp, modelloop    acp    feeds    surfaces
ucp    modelloop → ai                        UCP; shared AI model loop
checkout    identity → mcptool               sessions; bearers; tool answers
tenant                                       resolver and middleware
django                                       typed Django client
config  httpmw → obs  room → obs  httphdr  httpsig  media  money  storefront  text
```

Read the matching `.claude/rules/*.md` before editing any area (only Claude Code auto-loads them by `paths:`):

| Area | Packages | Rule |
|---|---|---|
| Wiring and shutdown | `cmd/gateway`, `internal/httpmw/shutdown.go` | `.claude/rules/shutdown.md` |
| Environment config | `internal/config`, `.env.example` | `.claude/rules/config.md` |
| Middleware, logs, health | `internal/server`, `internal/httpmw`, `internal/obs` | `.claude/rules/httpmw-obs.md` |
| Tenant resolution | `internal/tenant` | `.claude/rules/tenant.md` |
| Django client and contract | `internal/django`, `contract/`, `testdata/fixtures/django/` | `.claude/rules/django-consumer-contract.md` |
| MCP tools and discovery | `internal/mcptool`, `internal/mcpsrv` | `.claude/rules/mcp-tools.md`, `store-features.md` |
| Store-admin MCP server | `internal/adminmcp` | `.claude/rules/adminmcp.md` |
| Bearer verification | `internal/identity` | `.claude/rules/identity.md` |
| Checkout sessions | `internal/checkout`, `internal/room` | `.claude/rules/checkout.md`, `docs/checkout-pricing-and-cart.md` |
| UCP protocol | `internal/ucp`, `internal/mcpsrv/ucp_*.go` | `.claude/rules/ucp.md`, `docs/ucp-checkout-and-webhooks.md` |
| UCP signatures and webhooks | `internal/httpsig`, `cmd/ucp-sign`, `internal/ucp/keys.go`, `webhooks.go` | `.claude/rules/ucp-signatures.md` |
| ACP checkout | `internal/acp` | `.claude/rules/acp.md` |
| Product feeds | `internal/feeds`, `internal/httphdr` | `.claude/rules/feeds.md` |
| Shopping chatbot | `internal/chat`, `internal/modelloop`, `internal/ai` | `.claude/rules/chat-sse-contract.md` |
| Page editor assistant | `internal/builderassistant`, `internal/planeval`, `cmd/plan-eval` | `.claude/rules/builder-assistant-sse.md` |
| Storefront links | `internal/storefront` | `.claude/rules/storefront-links.md` |

Shared utilities with no separate rule: `internal/text` (rune-safe `Runes`/`Ellipsize` for Greek text, and `text.JSON` for Redis), `internal/media` (URL template rendering), `internal/money` (integer cents).

## Core conventions

- **Minimal DTOs and money**: hand-written camelCase structs, decoded with `UseNumber()`; money as `json.Number` → integer cents internally, formatted only at the edge.
- **No fallbacks or legacy code**: fold environment differences into config values in `internal/config`, never `if env == ...` conditionals.
- **Multi-tenant native**: never hardcode tenant schema names or production domains outside tests (tests use `demostore`/`acme`/`alpha`).
- **Store features and facts**: Django folds feature flags into `TenantConfig.Features`; read nothing else, and never hardcode store defaults (`.claude/rules/store-features.md`).
- **Logging and metrics**: always log with request context (`sloglint` enforces it); use `obs.KeyTenant` (`tenant`), never `schema`. Never add a tenant label to Prometheus metrics. `/readyz` never gates on Django.
- **Redis**: dedicated `redis-gateway` (DB 0, `noeviction`, AOF). Keys follow `ag:{schema}:…`, versioned when record shapes or write semantics change (`ag:tenant:<v>`, `ag:{schema}:cs:<v>`, `ag:{schema}:idem:<v>`). Never store secrets in clear (signing keys are AES-256-GCM sealed; per-tenant credentials stay in memory only). Use Lua scripts (`redis.NewScript`) for read-modify-write, `text.JSON` for encoding, and `internal/room` (`docs/redis-room.md`) to bound caller-controlled data.
- **Idempotency**: one record and rule for UCP and ACP (`docs/idempotency.md`); update the doc table before changing code.
- **Links**: build every storefront URL in `internal/storefront`, never with string literals.
- **Style**: ~80-character lines; comment only non-obvious constraints.

## How to add

- **Feature-gated MCP tool**: `.claude/rules/mcp-tools.md` ("How to add a feature-gated tool").
- **Django API call**: `.claude/rules/django-consumer-contract.md` ("How to add a Django call"). Regenerate `contract/django-consumer.openapi.json` with `go test ./internal/django -run TestDjangoConsumerContract -update`; PRs run `.github/workflows/api-contract.yml`.
- **Per-tenant config field**: `.claude/rules/tenant.md` ("How to add a per-tenant config field").
- **Staff tool or store write**: `.claude/rules/adminmcp.md` ("How to add a staff tool"). Store writes belong in Django's action registry (no gateway code); any other write tool needs owner approval first.

## Cross-repo contracts

- **Django (`../grooveshop-django-api`)**: `tenant/resolve` (`X-Internal-Token` returns `acpBearerToken` and `aiProfile`), `X-Internal-Gateway` on every call, cart `X-Cart-Id`/`X-Cart-Token`, checkout quote and guest orders. Payments are Viva hosted authorization (`requires_escalation` + `continue_url`) or collect-later (COD); delegated card payments are refused on both UCP and ACP.
- **Cart attribution**: UCP/ACP checkouts and `/mcp` `add_to_cart` send `attribution.agentProtocol`; chat `add_to_cart` sends only the shopper's relayed `attribution` (never `agentProtocol`).
- **Storefront (`../grooveshop-storefront-ui-node-nuxt`)**: `/cart/claim?uuid=<cart>[&locale=<code>]`, `.well-known/oauth-protected-resource[/mcp]`, chat widget (`app/composables/useShopChat.ts`), and builder assistant proxy (`POST /api/builder/assistant`, `/plan`).
- **Infrastructure (`../grooveshop-infrastructure`)**: manifests in `manifests/app-constructs/grooveshop/base/` and storefront Ingress path rules.
- **B2B pricing is retail-only here**: catalog, cart, checkout, and feed calls are anonymous (retail prices) so cached artifacts and totals stay consistent. The only exception is a chat turn carrying `cartToken` (Django prices that cart for its signed-in owner). Do not thread user identity into catalog/feed calls without redesigning per-tenant caching.
