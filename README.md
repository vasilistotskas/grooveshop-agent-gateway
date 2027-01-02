[![CI](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)
[![Coverage](https://raw.githubusercontent.com/vasilistotskas/grooveshop-agent-gateway/badges/coverage.svg)](https://github.com/vasilistotskas/grooveshop-agent-gateway/actions/workflows/ci.yml)

# grooveshop-agent-gateway

A Go service that lets AI agents shop in every GrooveShop store: MCP tools, UCP and ACP checkout, product feeds and
the storefront's shopping chat. It also serves the store's own team, with an MCP server and the AI assistant of the
page editor.

GrooveShop is a multi-tenant e-commerce platform: a Django API, a Nuxt storefront, a media stream, this gateway,
Kubernetes infrastructure and a documentation site. The gateway is a protocol adapter:

- Traefik routes its paths on each store's own domain to it. An agent talks to `https://<store-domain>/mcp`.
- The gateway finds the store by the `Host` header, and serves it from the Django API.
- All commerce state is in Django. Sessions and caches are in Redis. The gateway holds no database and no secrets
  of payment providers.

The [platform architecture](https://docs.grooveshop.space/dev/platform/architecture) is in the developer docs,
behind basic auth.

## What it serves

| Path | Serves |
|---|---|
| `POST /mcp` | MCP for shoppers' agents: catalogue, cart, shipping, pickup points, store policies, order tracking, restock and price alerts, the UCP checkout tools, and account tools for shoppers who linked their account |
| `POST /mcp/admin` | MCP for the store's own team, by role: orders, sales, profit, products, stock, customers, reviews and messages, and drafts of pages, which it never publishes. The store's other actions come from Django's catalogue. Those that change what customers see wait for a person's approval in the store admin |
| `GET /mcp/server-card`, `/.well-known/ard.json`, `/.well-known/ai-catalog.json` | Discovery: what the store's `/mcp` offers |
| `GET /.well-known/ucp` | The store's UCP profile, with the platform's payment handler |
| `/acp/*` | ACP checkout as REST, enabled for each store |
| `/feeds/*` | Product feeds: `google.xml`, `meta.xml`, `tiktok.xml`, `acp.json` |
| `POST /chat` | The storefront's shopping chat, as a stream of events |
| `POST /builder/assistant`, `/builder/assistant/plan` | The page editor's AI assistant, called only by the storefront's server. It proposes changes, and the person keeps them in the editor. The plan route reads screenshots or an HTML file into a page plan |
| `/internal/*` | Inside the cluster only: Django's order events, sent on to platforms as signed webhooks, and feed invalidation |
| `GET /healthz`, `/readyz`, `/metrics` | Health and Prometheus metrics. Readiness never depends on Django |

## How it behaves

- **The store comes from the real `Host` header only.** An inbound `X-Forwarded-Host` is ignored.
- **A feature that the store switched off is off everywhere:** not listed, not callable, not advertised, and
  refused by checkout, feeds and chat. The team's access for AI apps is a switch of its own, off by default.
- **Payments.** The buyer pays on Viva Wallet's hosted page, to which the agent hands them over, or later, such as
  cash on delivery. Card payments delegated to an agent are refused.
- **Sign-in.** Django is the OAuth 2.1 server. A shopper's token on `/mcp` is verified with Django and passed only
  to the account tools. A staff token on `/mcp/admin` comes from Django's staff issuer, and its scope, role and
  team are checked on every call.
- **Signed requests.** A UCP platform's RFC 9421 signature is verified with the keys of its profile. `get_order`
  takes only signed requests, and a checkout that a platform signed answers only that platform.
- **AI spend.** The chat and the assistant use the store's own AI provider, model and key. Rate limits, turn quotas
  and the store's monthly token budget bound them.

## Tech stack

- Go 1.27 (the exact toolchain is in `go.mod`), with the standard library's `net/http` routing
- [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk), [openai-go](https://github.com/openai/openai-go)
- Redis: an instance of its own, with `noeviction` and AOF persistence
- golangci-lint (v2 config), testcontainers for the integration tests, a distroless image

## Getting started

You need Go as in `go.mod`, a running Django API and Redis (the GrooveShop dev stack), and Docker for the
integration tests.

```bash
git clone https://github.com/vasilistotskas/grooveshop-agent-gateway.git
cd grooveshop-agent-gateway
cp .env.example .env       # point DJANGO_BASE_URL and REDIS_URL at the dev stack,
                           # and set SIGNING_KEY_ENCRYPTION_KEY (openssl rand -base64 32)
set -a; . ./.env; set +a   # the gateway reads the environment, not .env
go run ./cmd/gateway       # listens on :8080
```

`.env.example` lists every setting: first the required ones, without which it does not start, then the optional
ones with their defaults. A store's own values (its ACP token, AI provider and features) are never environment
variables. They come from Django.

To try `/mcp` locally, run the gateway in Docker as in [docs/runbook/setup.md](docs/runbook/setup.md#local-docker).
The MCP SDK refuses a store's `Host` on a loopback connection.

## Common commands

```bash
go build ./...                                        # Compile
go test ./internal/...                                # Unit tests
go test -tags integration ./internal/integration/...  # Integration tests (Docker)
go test -tags realstack ./internal/realstack/...      # Against a real Django (images, about 12 minutes)
golangci-lint run                                     # Lint
go tool govulncheck ./...                             # Known vulnerabilities the code reaches
go mod tidy -diff                                     # go.mod and go.sum are tidy
docker build -t agent-gateway .                       # Production image
```

- CI also runs the tests with `-race`, which needs cgo. Run it locally only with a C toolchain.
- CI measures the coverage of both test runs and fails below `COVERAGE_FLOOR` (`ci.yml`). The run's summary shows
  the total, and its `coverage-report` artifact holds the HTML report. On `main`, that total redraws the badge above.

To see the unit tests' coverage locally:

```bash
go test -coverpkg=./internal/... -coverprofile=coverage.out ./internal/... && go tool cover -html=coverage.out
```

## Project layout

```text
cmd/
├── gateway/          # Wiring: config, clients, mux, graceful shutdown
├── plan-eval/        # Measures the assistant's plan mode, run by hand
└── ucp-sign/         # Signs requests to a running gateway as a UCP platform
internal/
├── server/           # Route registration and the internal endpoints
├── tenant/           # Finds the store by the host
├── django/           # Typed Django API client
├── mcpsrv/           # /mcp: tools, Server Card and discovery documents
├── adminmcp/         # /mcp/admin
├── mcptool/          # What the tools of every MCP server answer with
├── ucp/              # UCP profile, negotiation, payment handler, order webhooks
├── httpsig/          # RFC 9421 HTTP message signatures
├── acp/              # ACP checkout
├── checkout/         # Checkout sessions, shared by UCP and ACP
├── room/             # How much a caller may store in Redis
├── feeds/            # Product feeds
├── ai/               # Model client, AI budget and turn quotas
├── modelloop/        # The model loop of the chat and the assistant
├── chat/             # The shopping chat
├── builderassistant/ # The page editor's assistant
├── planeval/         # The cases and the report of cmd/plan-eval
├── identity/         # Bearer verification for both MCP servers
├── storefront/       # Every link into the storefront
├── integration/      # Docker-backed integration tests
├── realstack/        # The gateway image against a real Django
└── ...               # config, httphdr, httpmw, media, money, obs, text
contract/             # What the gateway needs from Django (OpenAPI, generated)
docs/                 # Reference pages and the runbook
testdata/             # Recorded Django responses, and made-up plan cases
whats-new/            # Release notes for store staff
```

## Deployment and release

A release is a pushed tag, not a merge. A merge to `main` runs CI and publishes nothing.

```bash
git tag vX.Y.Z origin/main
git push origin vX.Y.Z
```

`release.yml` then runs the full tests, the real-stack test included, builds the image with its version, and
publishes it to Docker Hub (`gro0ve/grooveshop-agent-gateway`) and the GitHub Container Registry. The GitHub
Release comes last.

The cluster runs the version pinned in `grooveshop-infrastructure`, which Argo CD deploys. Its deploy gate checks
`contract/django-consumer.openapi.json` against the pinned Django. After a production change, run the smoke check
of the [runbook](docs/agent-protocols-runbook.md).

## Documentation

| Where | What |
|---|---|
| [AGENTS.md](AGENTS.md), `.claude/rules/` | The rules of the code, by area |
| [docs/agent-protocols-runbook.md](docs/agent-protocols-runbook.md) | Checking the protocols by hand, and operating the gateway |
| [docs/checkout-completion.md](docs/checkout-completion.md), [checkout-pricing.md](docs/checkout-pricing.md), [checkout-cart.md](docs/checkout-cart.md) | How a checkout places one order, at the total it showed, from one cart |
| [docs/idempotency.md](docs/idempotency.md), [docs/redis-room.md](docs/redis-room.md) | Repeated calls, and what a caller may store in Redis |
| [docs/ucp-checkout.md](docs/ucp-checkout.md), [ucp-fulfillment.md](docs/ucp-fulfillment.md), [ucp-orders.md](docs/ucp-orders.md) | What UCP platforms are answered |
| [Gateway developer docs](https://docs.grooveshop.space/dev/gateway/), [agentic commerce flow](https://docs.grooveshop.space/dev/flows/agentic-commerce) | The same across services, behind basic auth |
| [docs.grooveshop.space](https://docs.grooveshop.space) | The platform's documentation site |

## Related repositories

- [grooveshop-django-api](https://github.com/vasilistotskas/grooveshop-django-api): Django REST API, admin and background jobs, the platform's source of truth
- [grooveshop-storefront-ui-node-nuxt](https://github.com/vasilistotskas/grooveshop-storefront-ui-node-nuxt): the Nuxt storefront of every store
- [grooveshop-media-stream](https://github.com/vasilistotskas/grooveshop-media-stream): image processing and caching
- grooveshop-infrastructure (private): Kubernetes manifests deployed by Argo CD
- [grooveshop-docs](https://github.com/vasilistotskas/grooveshop-docs): the documentation site

## Licence

Source-available under the [PolyForm Strict License 1.0.0](LICENSE.md): you may use it for noncommercial purposes; you
may not distribute it or make changes or new works based on it. Commercial use needs a separate licence from the
author.
