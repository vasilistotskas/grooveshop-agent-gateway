[![CI](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)
[![Coverage](https://raw.githubusercontent.com/vasilistotskas/grooveshop-agent-gateway/badges/coverage.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)

# grooveshop-agent-gateway

Go service that makes every GrooveShop store shoppable by AI agents: MCP commerce tools, UCP and
ACP agentic checkout, product feeds and the storefront's shopping chatbot, plus an MCP server for
the store's own team and the AI assistant of the store's page editor.

GrooveShop is a multi-tenant e-commerce platform: a Django API, a Nuxt storefront, a media stream,
this agent gateway, Kubernetes infrastructure and a documentation site. The gateway is a protocol
adapter. Traefik path-routes its surfaces on each store's own domain, so an agent talks to
`https://<store-domain>/mcp`; the gateway resolves the store from the `Host` header and serves it
from the Django REST API. All commerce state lives in Django, sessions and caches live in Redis,
and the gateway holds no database and no payment-provider secrets. See the
[platform architecture](https://docs.grooveshop.space/dev/platform/architecture) (developer docs,
behind basic auth).

## Features

| Path | What it serves |
|---|---|
| `POST /mcp` | MCP server (stateless streamable HTTP): catalogue, cart, shipping, pickup-point, store-policy, order-tracking and restock/price-drop alert tools, the UCP checkout capability's canonical tools, and account tools for shoppers who linked their account over OAuth |
| `POST /mcp/admin` | Store-admin MCP server: the store's own team reads orders, sales, profit, products and stock, customers, reviews and contact messages from their own AI app, and edits page-builder drafts (never publishes), by role, with a staff token from Django's staff issuer; the store's other writes are tools listed from Django's action catalogue, and those that change what customers see wait for someone on the store's team to approve them in the store admin |
| `GET /mcp/server-card`, `GET /.well-known/ard.json`, `GET /.well-known/ai-catalog.json` | Agent discovery: the MCP Server Card, the ARD manifest and the AI Catalog, built from the tools the store actually serves |
| `GET /.well-known/ucp` | UCP business profile, with the platform's own payment handler (`space.grooveshop.payments`) |
| `/acp/*` | ACP agentic checkout REST, enabled per store |
| `/feeds/*` | Product feeds: `google.xml`, `meta.xml`, `tiktok.xml`, `acp.json` |
| `POST /chat` | Backend of the storefront's shopping chatbot (server-sent events): an OpenAI-compatible model looping over the same commerce tools |
| `POST /builder/assistant` | The page editor's AI assistant (server-sent events), called in the cluster by the storefront's server for a person signed in to the editor: the model runs `/mcp/admin`'s page tools on a copy of the edited page and streams the proposed changes; the person keeps them in the editor. Its `plan` mode, `POST /builder/assistant/plan`, reads a person's screenshots and one HTML file into a checked page plan, which a later turn builds |
| `/internal/*` | Cluster-only, shared secret: Django's order events, sent by its outbox (delivered to agents as signed UCP order webhooks within the call) and feed invalidation |
| `GET /healthz`, `GET /readyz`, `GET /metrics` | Liveness, readiness (gated on Redis and the signing keys' startup check, never on Django) and Prometheus metrics |

- **Tenant resolution.** The store comes from the real `Host` header only (an inbound
  `X-Forwarded-Host` is ignored), resolved through Django's `GET /api/v1/tenant/resolve` and cached
  in process memory and Redis. Every Django call then carries the store's domain.
- **Store features apply everywhere.** A feature the store has switched off (customer accounts,
  catalogue, cart, reviews, alerts, loyalty, favourites, promotions) is neither listed nor callable
  over MCP, not advertised in discovery, and refused by checkout, feeds and chat. Staff AI access
  is its own switch, off by default: without it the store has no `/mcp/admin`.
- **Payments.** Agent checkouts complete through Viva Wallet's hosted authorization (the agent
  hands the buyer a `continue_url`) or a collect-later method such as cash on delivery. Delegated
  card payments are refused for now.
- **Identity linking.** Django is the OAuth 2.1 authorization server; a bearer token on `/mcp` is
  verified against Django and forwarded only to the account tools. A staff token on `/mcp/admin`
  comes from Django's staff issuer and is checked for its scope, role and team on every call.
- **Signed UCP requests.** A platform's RFC 9421 signature is verified against the keys its UCP
  profile publishes; `get_order` takes only signed requests, and a checkout a platform signed the
  creation of answers only that platform.
- **Chat and the editor's assistant.** The AI provider, model and key are the store's own (from
  `tenant/resolve`). Spend is bounded by rate limits, per-store and per-visitor (or per-staff-member)
  turn quotas in Redis, and the store's monthly AI token budget recorded in Django.

## Tech stack

- Go 1.27 (the exact toolchain is in `go.mod`), standard library `net/http` routing
- [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk), [openai-go](https://github.com/openai/openai-go)
- Redis: the gateway's own instance, `noeviction` with AOF persistence
- golangci-lint (v2 config), testcontainers for the integration tests
- Distroless container image

## Getting started

Prerequisites: Go per `go.mod`, a running Django API and Redis (the GrooveShop dev stack), and
Docker for the integration tests.

```bash
git clone https://github.com/vasilistotskas/grooveshop-agent-gateway.git
cd grooveshop-agent-gateway
cp .env.example .env       # point DJANGO_BASE_URL and REDIS_URL at the dev stack,
                           # and set SIGNING_KEY_ENCRYPTION_KEY (openssl rand -base64 32)
set -a; . ./.env; set +a   # the gateway reads the environment, not .env
go run ./cmd/gateway       # listens on :8080
```

`.env.example` lists every setting: the required ones first (startup fails without them), then the
optional ones with their defaults. Per-store values (ACP token, AI provider/model/key, feature flags) are never
environment variables; they arrive from Django's `tenant/resolve`.

## Common commands

```bash
go build ./...                                        # Compile
go test ./internal/...                                # Unit tests
go test -tags integration ./internal/integration/...  # Integration tests (Docker)
go test -tags realstack ./internal/realstack/...      # Against a real Django (images, ~12 min)
golangci-lint run                                     # Lint
go tool govulncheck ./...                             # Known vulnerabilities the code reaches
go mod tidy -diff                                     # go.mod and go.sum are tidy
docker build -t agent-gateway .                       # Production image
```

CI also runs the tests with `-race`, which needs cgo; run it locally only if you have a C toolchain.

CI also measures coverage over both test runs and fails below a floor (`COVERAGE_FLOOR` in `ci.yml`); the run's summary shows the total and its `coverage-report` artifact holds the HTML report. Locally: `go test -coverpkg=./internal/... -coverprofile=coverage.out ./internal/... && go tool cover -html=coverage.out`.

## Project layout

```text
cmd/
├── gateway/        # Wiring: config, clients, mux, graceful shutdown
└── ucp-sign/       # Signs requests to a running gateway as a UCP platform
internal/
├── server/         # Route registration and the internal endpoints
├── tenant/         # Host-based tenant resolver and middleware
├── django/         # Typed Django API client
├── mcpsrv/         # MCP server, tools, Server Card and discovery documents
├── adminmcp/       # Store-admin MCP server (/mcp/admin)
├── mcptool/        # What the tools of every MCP server answer with
├── ucp/            # UCP profile, negotiation, payment handler, order webhooks
├── httpsig/        # RFC 9421 HTTP message signatures
├── acp/            # ACP checkout REST
├── checkout/       # Checkout sessions shared by UCP and ACP
├── feeds/          # Product feeds
├── ai/             # Shared OpenAI-compatible model client, AI budget and turn quotas
├── modelloop/      # The model loop the AI surfaces share, and its MCP bridge
├── chat/           # Chatbot handler and its conversations
├── builderassistant/ # The page editor's assistant (/builder/assistant)
├── identity/       # Bearer verification for /mcp and /mcp/admin
├── storefront/     # Every link into the Nuxt storefront
├── integration/    # Docker-backed integration tests
├── realstack/      # The gateway image against a real Django
└── ...             # config, httphdr, httpmw, media, money, obs, text
contract/           # The gateway's Django consumer contract (OpenAPI)
testdata/           # Recorded Django responses for the decode tests
```

[`AGENTS.md`](AGENTS.md) holds the architecture, the cross-repository contracts and the
conventions; `.claude/rules/` holds each area's detail, loaded with that area's files.

## Deployment and release

A release is a pushed tag, not a merge. Merging to `main` runs CI (lint, tests, build) and
publishes nothing. Pushing a `vX.Y.Z` tag runs `release.yml`: the full test suite, then the image
build (version stamped into the binary) published to Docker Hub
(`gro0ve/grooveshop-agent-gateway`) and the GitHub Container Registry, then the GitHub Release.

```bash
git tag vX.Y.Z origin/main
git push origin vX.Y.Z
```

The cluster runs the version pinned in the GitOps repository `grooveshop-infrastructure`, whose
deploy gate checks `contract/django-consumer.openapi.json` against the pinned Django API; Argo CD
deploys it.

## Documentation

- [Agent gateway developer docs](https://docs.grooveshop.space/dev/gateway/) and the
  [agentic commerce flow](https://docs.grooveshop.space/dev/flows/agentic-commerce) (behind basic
  auth).
- [docs.grooveshop.space](https://docs.grooveshop.space): the platform documentation site.

## Related repositories

- [grooveshop-django-api](https://github.com/vasilistotskas/grooveshop-django-api): Django REST API, admin, and background jobs; the platform's source of truth
- [grooveshop-storefront-ui-node-nuxt](https://github.com/vasilistotskas/grooveshop-storefront-ui-node-nuxt): Nuxt server-rendered storefront for every store
- [grooveshop-media-stream](https://github.com/vasilistotskas/grooveshop-media-stream): NestJS image processing and caching service
- grooveshop-infrastructure (private): Kubernetes manifests deployed by Argo CD
- [grooveshop-docs](https://github.com/vasilistotskas/grooveshop-docs): the documentation site at docs.grooveshop.space

## Licence

Source-available under the [PolyForm Strict License 1.0.0](LICENSE.md): you may use it for
noncommercial purposes; you may not distribute it or make changes or new works based on it.
Commercial use needs a separate licence from the author.
