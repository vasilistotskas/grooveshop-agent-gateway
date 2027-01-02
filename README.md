[![CI](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)
[![Coverage](https://raw.githubusercontent.com/vasilistotskas/grooveshop-agent-gateway/badges/coverage.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)

# grooveshop-agent-gateway

Go microservice that makes every GrooveShop store shoppable by AI agents. It serves MCP commerce tools, UCP and ACP agentic checkout, product feeds, the storefront shopping chatbot, the store-admin MCP server, and the page editor's AI assistant.

GrooveShop is a multi-tenant e-commerce platform (Django API, Nuxt storefront, media stream, this gateway, Kubernetes infrastructure, and docs site). The gateway is a stateless protocol adapter: Traefik path-routes its surfaces on each store's own domain (such as `https://<store-domain>/mcp`), the gateway resolves the store from the `Host` header, and all commerce state lives in Django while sessions and caches live in Redis. The gateway holds no database and no payment-provider secrets. See the [platform architecture](https://docs.grooveshop.space/dev/platform/architecture) (developer docs, behind basic auth).

## Surfaces

| Path | What it serves |
|---|---|
| `POST /mcp` | Shopper MCP server (stateless streamable HTTP): catalogue, cart, shipping, pickup-point, policy, order-tracking, alert, UCP checkout, and OAuth-linked account tools |
| `POST /mcp/admin` | Store-admin MCP server: staff reads, page-builder draft edits (never publishes), and Django-registered store actions (with admin approval for customer-facing writes) |
| `GET /mcp/server-card`, `GET /.well-known/ard.json`, `GET /.well-known/ai-catalog.json` | Agent discovery manifests built from the tools the store actually serves |
| `GET /.well-known/ucp` | UCP business profile with the `space.grooveshop.payments` handler |
| `/acp/*` | ACP agentic checkout REST (enabled per store) |
| `/feeds/*` | Product feeds: `google.xml`, `meta.xml`, `tiktok.xml`, `acp.json` |
| `POST /chat` | Storefront shopping chatbot backend (SSE) using the store's own AI provider |
| `POST /builder/assistant`, `POST /builder/assistant/plan` | Cluster-only page editor AI assistant (SSE) for draft proposals, ideas, and reference-to-plan generation |
| `/internal/*` | Cluster-only shared-secret routes for Django order events (delivered as signed UCP webhooks) and feed invalidation |
| `GET /healthz`, `GET /readyz`, `GET /metrics` | Liveness, readiness (Redis + signing-key check, never Django), and Prometheus metrics |

## Key design properties

- **Host-only tenant resolution**: resolves stores from the real `Host` header (ignoring inbound `X-Forwarded-Host`) via Django `GET /api/v1/tenant/resolve`, cached in memory and Redis.
- **Unified feature gates**: store features switched off in Django (accounts, catalogue, cart, reviews, alerts, loyalty, favourites, promotions) are hidden and refused across MCP, discovery, checkout, feeds, and chat. `/mcp/admin` uses its own `staffAiAccess` switch (off by default).
- **Payments**: agent checkouts complete via Viva Wallet hosted authorization (`continue_url`) or collect-later methods (such as cash on delivery). Delegated card payments are refused.
- **OAuth and signed UCP requests**: Django is the OAuth 2.1 authorization server for shopper and staff tokens. Platform RFC 9421 signatures are verified against UCP profile keys; `get_order` requires a signature, and signed checkouts bind to their signing platform.
- **Bounded AI spend**: chat and builder assistant use each store's own AI profile from `tenant/resolve`, bounded by rate limits, Redis turn quotas, and Django's monthly AI token budget.

## Tech stack

- Go 1.27 (exact toolchain in `go.mod`), standard library `net/http`
- [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk), [openai-go](https://github.com/openai/openai-go)
- Dedicated Redis (`noeviction`, AOF persistence)
- golangci-lint (v2 config), testcontainers for integration tests, distroless container image

## Getting started

Prerequisites: Go (per `go.mod`), a running Django API and Redis (GrooveShop dev stack), and Docker for integration tests.

```bash
git clone https://github.com/vasilistotskas/grooveshop-agent-gateway.git
cd grooveshop-agent-gateway
cp .env.example .env       # set DJANGO_BASE_URL, REDIS_URL,
                           # and SIGNING_KEY_ENCRYPTION_KEY (openssl rand -base64 32)
set -a; . ./.env; set +a   # the gateway reads environment variables, not .env
go run ./cmd/gateway       # listens on :8080
```

`.env.example` lists required settings first (boot fails without them) and optional defaults below. Per-store settings come from Django `tenant/resolve`, never environment variables.

## Common commands

Run from the repository root:

```bash
go build ./...                                        # Compile
go test ./internal/...                                # Unit tests
go test -tags integration ./internal/integration/...  # Integration tests (Docker)
go test -tags realstack ./internal/realstack/...      # Real Django stack (images, ~12 min)
golangci-lint run                                     # Lint
go tool govulncheck ./...                             # Reachable vulnerability check
go mod tidy -diff                                     # Check go.mod and go.sum are tidy
docker build -t agent-gateway .                       # Production image
```

CI runs tests with `-race` (requires cgo; run locally only with a C toolchain) and enforces `COVERAGE_FLOOR` (`ci.yml`) over combined unit + integration coverage. Local unit coverage:

```bash
go test -coverpkg=./internal/... -coverprofile=coverage.out ./internal/... && go tool cover -html=coverage.out
```

## Project layout

```text
cmd/
├── gateway/          # Wiring: config, clients, mux, graceful shutdown
├── plan-eval/        # Manual quality runner for builder assistant plan mode
└── ucp-sign/         # Signs requests to a running gateway as a UCP platform
internal/
├── server/           # Route registration and /internal/* endpoints
├── tenant/           # Host-based tenant resolver and middleware
├── django/           # Typed Django API client and consumer contract generator
├── mcpsrv/           # Shopper MCP server, tools, Server Card, and discovery
├── adminmcp/         # Store-admin MCP server (/mcp/admin) and editor surface
├── mcptool/          # Shared MCP tool errors, registration, and output schemas
├── ucp/              # UCP profile, negotiation, payment handler, keys, webhooks
├── httpsig/          # RFC 9421 HTTP message signatures
├── acp/              # ACP checkout REST
├── checkout/         # Checkout sessions and idempotency shared by UCP and ACP
├── room/             # Per-caller Redis memory budgets and Lua ledgers
├── feeds/            # Product feeds
├── ai/               # Shared OpenAI-compatible client, token budget, and turn quotas
├── modelloop/        # Shared AI model loop and in-process MCP bridge
├── chat/             # Shopping chatbot handler and conversation store
├── builderassistant/ # Page editor AI assistant (/builder/assistant)
├── planeval/         # Plan-mode evaluation cases and reporting
├── identity/         # Bearer verification for /mcp and /mcp/admin
├── storefront/       # Storefront URL builders
├── integration/      # Docker-backed integration tests
├── realstack/        # Gateway image tests against a real Django
└── ...               # config, httphdr, httpmw, media, money, obs, text
contract/             # Generated Django consumer contract (OpenAPI)
docs/                 # Runbook, idempotency, Redis room, and checkout/UCP references
testdata/             # Recorded Django fixtures and synthetic plan-eval cases
whats-new/            # Store-admin release notes (Greek and English YAML)
```

See [`AGENTS.md`](AGENTS.md) for architecture, cross-repo contracts, and conventions, and `.claude/rules/` for per-package rules.

## Deployment and release

Releases are pushed `vX.Y.Z` tags (merging to `main` runs CI only):

```bash
git tag vX.Y.Z origin/main
git push origin vX.Y.Z
```

`release.yml` runs the full suite and real-stack tests, builds the binary with version stamped, publishes to Docker Hub (`gro0ve/grooveshop-agent-gateway`) and GHCR, and creates the GitHub Release. Argo CD deploys the version pinned in `grooveshop-infrastructure`, whose pre-commit gate checks `contract/django-consumer.openapi.json` against the pinned Django API.

## Documentation and related repositories

- [Agent gateway developer docs](https://docs.grooveshop.space/dev/gateway/) and [agentic commerce flow](https://docs.grooveshop.space/dev/flows/agentic-commerce) (behind basic auth)
- [docs.grooveshop.space](https://docs.grooveshop.space) — platform documentation site
- [grooveshop-django-api](https://github.com/vasilistotskas/grooveshop-django-api) — Django REST API, admin, and background jobs
- [grooveshop-storefront-ui-node-nuxt](https://github.com/vasilistotskas/grooveshop-storefront-ui-node-nuxt) — Nuxt storefront
- [grooveshop-media-stream](https://github.com/vasilistotskas/grooveshop-media-stream) — NestJS image processing and caching service
- `grooveshop-infrastructure` (private) — Kubernetes manifests deployed by Argo CD
- [grooveshop-docs](https://github.com/vasilistotskas/grooveshop-docs) — VitePress documentation site

## Licence

Source-available under the [PolyForm Strict License 1.0.0](LICENSE.md): noncommercial use only; no distribution, modifications, or derivative works without a commercial licence from the author.
