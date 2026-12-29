# AGENTS.md

Guidance for AI coding agents (Claude Code, Codex, Antigravity, OpenCode) working in this repository.

## Project Overview

GrooveShop **agent gateway** — a Go microservice that makes every tenant
storefront AI-shoppable. One binary serves six public surfaces on the
storefront's own domain (Traefik path-routes them here): the shoppers'
MCP server, the store-admin MCP server, UCP, ACP, the product feeds and
the chat, with the documents that describe them, plus the page editor's
assistant, which only the storefront's server calls in the cluster, the
cluster-only internal endpoints and the operational routes:

| Path | Surface |
|---|---|
| `POST /mcp` | MCP server (stateless streamable HTTP): the UCP checkout capability's five canonical tools + `get_order` + ergonomic commerce tools + account tools (`my_orders`, `my_loyalty_points`, `my_favourites`); a tool whose store feature is off is neither listed nor callable. A platform's RFC 9421 signature is verified on any request that carries one, and `get_order` takes only signed ones (`mcpsrv.VerifyPlatformSignature`) |
| `POST /mcp/admin` | Store-admin MCP server (`internal/adminmcp`): the store's own team reads orders, sales, profit, products and stock, customers, reviews and contact messages, and edits page-builder drafts (never publishes), by role; the page tools name an MCP Apps view (`ui://admin/draft-preview`) that shows the draft with Keep and Undo. Each action (write or read) the store declares in Django's action registry is a tool too, listed from `GET /api/v1/agent/staff/actions`, so a new one needs no gateway release; a change to what customers see is only proposed, for someone on the store's team to approve in the store's admin. Every call needs a staff bearer from Django's staff issuer on `STAFF_CONNECT_HOST`; `GET /.well-known/oauth-protected-resource/mcp/admin` names it and the scopes it offers, read from the issuer |
| `GET /mcp/server-card` | MCP Server Card (SEP-2127): identity and remotes only — no tools, which clients read from `tools/list`. Name/title/version match `initialize` (`mcpsrv.IdentityFor`) |
| `GET /.well-known/ard.json` | Agentic Resource Discovery manifest (ARD v0.91, `application/json`): one entry for the MCP server, with the card's title/description, the tool names the store's `tools/list` serves as `capabilities` and `representativeQueries` |
| `GET /.well-known/ai-catalog.json` | AI Catalog (`application/ai-catalog+json`): the same entry as `ard.json`, name and description included, because Lighthouse validates this document against the ARD schema |
| `GET /.well-known/ucp` | UCP business profile (spec 2026-08-25), incl. the `space.grooveshop.payments` handler |
| `/acp/*` | ACP agentic checkout REST (spec 2026-04-17) |
| `/feeds/*` | Product feeds: google.xml, meta.xml, tiktok.xml, acp.json |
| `POST /chat` | First-party shopping chatbot (SSE; OpenAI-compatible protocol via `internal/ai` — provider, model, API key and reasoning effort per store from Django's `tenant/resolve`) |
| `POST /builder/assistant` | The page editor's AI assistant (SSE, `internal/builderassistant`), called in the cluster by the storefront's server only (no public route): `/mcp/admin`'s page tools on a copy of the edited page, verified with the editor's `StaffBearer` session; streams proposals, never writes to Django; its `plan` mode, `POST /builder/assistant/plan`, reads a person's screenshots and one HTML file into a checked page plan |
| `/internal/*` | Cluster-only, shared-secret header: Django's order events, sent by its outbox (`POST /internal/events/order-status`) and feed invalidation (`POST /internal/feeds/invalidate`) |
| `GET /healthz`, `GET /readyz` | Liveness / readiness (readiness gates on Redis and the startup check of the signing keys; Django is reported, never gating) |
| `GET /metrics` | Prometheus metrics (registry from `internal/obs`) |

The gateway is a **protocol adapter**: all commerce state lives in Django
(REST API, camelCase), sessions/caches live in Redis. It holds no database
and no PSP secrets.

## Commands

```bash
go build ./...                                   # Compile
go test ./internal/...                           # Unit tests
go test -tags integration ./internal/integration/...  # Docker-backed tests
go test -tags realstack ./internal/realstack/...      # A real Django; see below
golangci-lint run                                # Lint (v2 config)
go tool govulncheck ./...                        # Known vulnerabilities the code reaches
go mod tidy -diff                                # go.mod and go.sum are tidy
go run ./cmd/gateway                             # Run (needs .env vars exported)
docker build -t agent-gateway .                  # Production image
```

CI (`ci.yml`) runs three jobs in parallel, on purpose: lint (with the
vulnerability and tidy checks), the unit and integration tests (with
`-race`) and the build. The test job merges both runs' coverage profiles,
writes the total to the run summary, uploads a `coverage-report` artifact
and fails below `COVERAGE_FLOOR` (`ci.yml`): a floor, raised as coverage
grows, never lowered to make a run pass. On a push to `main`, the
`coverage-badge` job redraws the README's badge from that total through the
Django repository's reusable `coverage-badge.yml`. Locally:
`go test -coverpkg=./internal/... -coverprofile=coverage.out ./internal/...`
then `go tool cover -html=coverage.out`. `-race` requires
cgo; the local Go builds with `CGO_ENABLED=0` and has no C compiler, so
`go test -race` fails at once with `-race requires cgo`. Run it in CI.

A pull request also runs `docs-claims.yml`, grooveshop-docs' reusable
`claims.yml`: it fails a change that moves or deletes something a
documentation page cites. Fix the pages in a grooveshop-docs pull request
from a branch of the same name, then run the job again.

The `/gateway-test` skill wraps these. `.claude/` also registers a
`gateway-contract-reviewer` subagent for the invariants below and in
`.claude/rules/`, and hooks that
`gofmt` and `go vet` each edited file.

The real-stack test (`internal/realstack`) runs the gateway image against a
real Django, its database and its search, including a real sign-in. It takes
about 12 minutes, so `.github/workflows/real-stack.yml` runs it before a release,
nightly and when the test changes. Locally it needs `REALSTACK_DJANGO_IMAGE`
and `REALSTACK_GATEWAY_IMAGE`, and a lot of memory (`/gateway-test
realstack`).

## Releasing

A release is a pushed `vX.Y.Z` tag. Before tagging, get an independent review of
everything since the last tag (`git diff <last tag> origin/main`), briefed with
the code and not with your conclusions, and read it before you tag. CodeRabbit
and PR Lens read one pull request at a time and have passed bugs a full read
found. A test written with its fix does not prove the contract: check the other
side's code. `release.yml` also refuses to publish unless the real-stack test
passes, and runs CI's tidy, image and vulnerability checks again.

## What's new entries

A change store staff will notice ships with a `whats-new/<slug>.yaml` entry (Greek and English,
plain words, the glossary's terms); it reaches the store admin only once its release is live.
Every `feat`, `fix` and `perf` pull request declares one line in its body, checked by CI:
`What's new: whats-new/<slug>.yaml`, `What's new: in <repo>#<n>` (the entry lives in another
repository's PR) or `What's new: none`. The schema, glossary, checks and pipeline live in
grooveshop-django-api: [`docs/whats-new.md`](https://github.com/vasilistotskas/grooveshop-django-api/blob/main/docs/whats-new.md).

## Architecture

Each row of this map imports only rows below it, and within a row only
along its arrows (`go list -f '{{.Imports}}'` shows it). Each package's
detail is in the rule that loads with its files.

```text
cmd/gateway    cmd/ucp-sign                  wiring and serve; sign as a platform
cmd/plan-eval → planeval → builderassistant  the plan mode's quality set
internal/server                              mux assembly, /internal/* routes
chat → mcpsrv, modelloop    builderassistant → adminmcp, modelloop    acp    feeds    the surfaces
ucp    modelloop → ai                        UCP; the AI surfaces' model loop
checkout    identity → mcptool               sessions; bearers; tool answers
tenant                                       resolver and middleware
django                                       the typed Django client
config  httpmw → obs  room → obs  httphdr  httpsig  media  money  storefront  text
```

| Package | What it is | Rule |
|---|---|---|
| `cmd/gateway` | Wiring: config → clients → mux, then `serve` (`serve.go`), the one piece of logic, tested; the shutdown cut and its final window | `shutdown.md` |
| `cmd/ucp-sign` | Signs a request to a running gateway as a UCP platform | `ucp.md` |
| `internal/config` | Env config, fail-fast `Load()`: a value that would boot and then misbehave refuses to boot. Per-tenant values come from Django `tenant/resolve` at request time, never env | `config.md` |
| `internal/server` | Mux assembly; new route groups register here | `httpmw-obs.md`, `acp.md` |
| `internal/mcpsrv` | `/mcp`: commerce, UCP and account tools, discovery, the Server Card, the platform signature check; the chat's server | `mcp-tools.md`, `store-features.md`, `ucp.md`, `checkout.md` |
| `internal/adminmcp` | `/mcp/admin`, the store's own team (reads, page-builder draft writes, never publishes, and the store's own actions from Django's catalogue); the same page tools on a turn's copy for the editor's assistant (`Editor`) | `adminmcp.md` |
| `internal/ai` | Shared OpenAI-compatible model client, per-store monthly AI token budget (`Budget`, cached in Redis and backed by Django `/tenant/ai-usage`) and the Redis turn quota of each AI surface (`Quota`); calls each store's own provider, model and API key from `TenantConfig.AIProfile` | `chat-sse-contract.md` |
| `internal/modelloop` | The model loop the AI surfaces share: streamed completions through `internal/ai`, the model's tool calls through a surface's in-process MCP server (`Bridge`), one streamed call with no loop (`Once`, the editor's plan mode), a provider failure's reading (`Describe`), the usage report (`Reporter`) and the store brand guide block (`BrandGuideBlock`) | `chat-sse-contract.md` |
| `internal/chat` | `/chat`, the storefront's chatbot (SSE) | `chat-sse-contract.md` |
| `internal/builderassistant` | `/builder/assistant`, the page editor's AI assistant (SSE) | `builder-assistant-sse.md`, `adminmcp.md` |
| `cmd/plan-eval`, `internal/planeval` | The quality set of the assistant's plan mode, run by hand against real providers | `builder-assistant-sse.md` |
| `internal/acp` | `/acp/*` | `acp.md`, `checkout.md` |
| `internal/ucp` | UCP profile, negotiation, order link, webhooks, signing keys | `ucp.md` |
| `internal/httpsig` | RFC 9421 message signatures with RFC 9530 `Content-Digest` | `ucp.md` |
| `internal/checkout` | Checkout sessions, their completion and the cart each holds | `checkout.md` |
| `internal/room` | The limit on what callers leave in Redis (checkouts, the answers idempotency keys keep, chat conversations): pools, shares, the ledger script | `checkout.md`, `chat-sse-contract.md` |
| `internal/feeds` | Product feeds, cached in Redis | `feeds.md` |
| `internal/identity` | The bearer verification both MCP servers share | `identity.md` |
| `internal/mcptool` | What the tools of all three MCP servers answer with, and `Add` | `mcp-tools.md` |
| `internal/tenant` | Resolver (memory → Redis → Django) and middleware, from the real `Host` only | `tenant.md` |
| `internal/django` | Typed Django API client | `django-consumer-contract.md` |
| `internal/httpmw`, `internal/obs` | Request id, access log, rate limit, metrics, recover; slog JSON, Prometheus, health | `httpmw-obs.md` |
| `internal/storefront` | Every link into the Nuxt storefront | `storefront-links.md` |
| `internal/httphdr` | `If-None-Match` and `Accept-Encoding` parsing for the feeds and the Server Card | `feeds.md` |
| `internal/text` | Rune-safe truncation (byte-index cuts split Greek runes; use `text.Runes` / `text.Ellipsize`) and `text.JSON`, the encoder of all that Redis keeps | |
| `internal/media`, `internal/money` | Image URLs from the store's template; integer cents | |
| `internal/integration`, `internal/realstack` | Docker-backed tests; the gateway image against a real Django | |
| `testdata/fixtures/django/` | Recorded upstream responses for the DTO decode tests. They are hand-recorded, so they prove decoding, not that Django still sends a field: that is the consumer contract's job (below) | `django-consumer-contract.md` |

Rules live in `.claude/rules/`. Claude Code loads one when a file its
`paths:` names is read; other agents do not load them at all. Read the
one for an area before changing it, and always from elsewhere.

## Conventions

- Hand-written minimal DTOs (camelCase tags); decode with `UseNumber()`,
  money as `json.Number` → integer cents internally, format at the edge.
- **A tool's failure is a `CallToolResult{IsError: true}` with
  actionable text**, a `mcptool.ToolError` rendered as JSON; never a
  `*jsonrpc.Error` for a business condition (UCP discovery and a reused
  idempotency key are the exceptions). The UCP checkout tools answer a
  refusal with a result, as their spec has it (`.claude/rules/ucp.md`,
  "A refusal is a result"). The codes, the cart and checkout refusals
  and each server's `upstreamErr`: `.claude/rules/mcp-tools.md`.
- **ACP errors are the spec's**, every one checked against the vendored
  `Error` schema, those answered before the handler included:
  `.claude/rules/acp.md`.
- **Checkout sessions** (`.claude/rules/checkout.md`): a checkout no
  session is stored for is not "nothing happened"; a session answers
  only on the surface, and to the platform, that created it; a
  completion finishes without its caller; one completion places a
  session's order, and no guard that expires decides which; an order
  Django left unanswered is sent again with the checkout's id, which
  Django keeps one order per, and the next complete resumes one still
  unanswered; no answer hands out a new checkout while an order for the
  old one may exist; one live checkout holds a cart; its totals are
  Django's checkout quote, and its order is placed only at the total it
  showed, from the cart it showed, accepting the versions of the terms
  and privacy policy it linked first.
- **Idempotency keys** (`internal/checkout/idempotency.go`): one record and
  one rule for UCP and ACP. `docs/idempotency.md` is the table of cases,
  each held by a test; change it before the code.
- **A buyer's fields have the store's lengths, and what callers leave in
  Redis has a limit** (`internal/room`): `docs/redis-room.md`. A new text of
  a caller's gets its length before it is stored, judged as it is kept
  (trimmed, resolved), and a new kind of value a caller can cause gets an
  account. JSON for Redis is `text.JSON`, never `json.Marshal`, which spells
  `&`, `<` and `>` six times as long.
- **UCP** (negotiation, the canonical checkout tools' wire shapes, the
  OpenRPC `schema` URL, `get_order`, order webhooks): the conventions are in
  `.claude/rules/ucp.md`, which loads with `internal/ucp/**`. Read it before
  touching UCP from anywhere else.
- **A store feature switched off is off on every surface.** Django folds
  each into one boolean under `features` on `tenant/resolve`
  (`TenantConfig.Features`); read nothing else. **Store facts come from
  the store, never a default.** Both: `.claude/rules/store-features.md`.
- **Logging.** Log with the request's context whenever one is in scope
  (sloglint enforces it), so the line carries `request_id` and `tenant`;
  a line naming a store uses the key `tenant` (`obs.KeyTenant`), never
  `schema`. `/readyz` never gates on Django
  (`.claude/rules/httpmw-obs.md`).
- **Links into the storefront** are built in `internal/storefront`, never
  with a `"https://" + domain + path` literal
  (`.claude/rules/storefront-links.md`).
- Redis keys: `ag:{schema}:…`. A family whose records a pod of another
  release could misread carries a version in its key, bumped when its
  shape or the way pods write it changes; the rule for its code says
  which and why, as for the tenant cache `ag:tenant:<version>:{host}`
  (`.claude/rules/tenant.md`, "Cache key version"), a checkout session
  `ag:{schema}:cs:<version>:{id}` (`.claude/rules/checkout.md`, "Session
  key version") and an idempotency key `ag:{schema}:idem:<version>:…`
  (`docs/idempotency.md`, "The record"). A store's UCP signing key is
  `ag:{schema}:ucp:signing_key:es256:aes256gcm`, sealed (see
  `.claude/rules/ucp.md`): no Redis key holds a secret in clear. The
  gateway's Redis is its own instance, `redis-gateway` (database 0),
  shared with no other service, with `maxmemory-policy noeviction` and
  AOF persistence (the infrastructure repository's manifests): a record
  without a TTL (the signing keys) or with a long one (the order links,
  a year) is never evicted. A full Redis refuses writes instead of
  dropping records. What the code does for a record that is gone (a
  session's cart record written again, a missing order link) stays: a
  flush or a restore can still lose one. A Redis write that depends on
  what the key holds is a script (`redis.NewScript`), never a read
  followed by a write.
- No tenant label on Prometheus metrics (unbounded cardinality) — tenant
  goes in logs.
- **No fallback/legacy/backward-compat code paths.** Environment differences
  are config values, not conditionals.
- Multi-tenant native: **no tenant name appears in gateway code**, not
  even the first one. Tenant identity is the `schema` carried on the
  request; anything keyed by it (Redis keys, signing keys, prompts) is
  derived, never enumerated. Never hardcode production domains — they
  arrive via tenant config. Tests use `demostore`/`acme`/`alpha`, and a
  literal schema name in non-test code is a bug.
- 80-char-ish lines, comments only for non-obvious constraints.

## How to add

Each recipe lives in the rule for its area and names the guard that
fails when a step is skipped:

- A tool gated on a store feature: `.claude/rules/mcp-tools.md`, "How to
  add a tool".
- A Django call: `.claude/rules/django-consumer-contract.md`, "How to add
  a Django call".
- A per-tenant config field: `.claude/rules/tenant.md`, "How to add a
  per-tenant config field".
- A staff tool or a draft-writing builder tool:
  `.claude/rules/adminmcp.md`, "How to add a staff tool". A store write
  is an action in Django's registry and needs no gateway code; any other
  write tool needs the owner's approval first.

## Django consumer contract

`contract/django-consumer.openapi.json` is generated by
`go test ./internal/django -run TestDjangoConsumerContract -update` and is
the gateway's side of the infrastructure deploy gate. How it is built, read
and tagged: `.claude/rules/django-consumer-contract.md` (loads with
`internal/django/**` and `contract/**`).

A pull request that changes the contract also runs the API contract check
(`.github/workflows/api-contract.yml`, required on `main`): the contract
must not require anything the Django that production and staging run does
not serve. The rule and how to split a change are in
`grooveshop-django-api/api-contract/README.md`.

## Cross-repo contracts

- Django repo (`../grooveshop-django-api`): `tenant/resolve` endpoint shape,
  cart `X-Cart-Id` UUID header, guest checkout, `create_checkout_session`
  (Viva Smart Checkout URL). Payments: **Viva primary** (hosted
  authorization via UCP `requires_escalation`+`continue_url`) or a
  collect-later pay way (cash on delivery). Delegated card payments
  (Stripe or any tokenized instrument) are refused today: ACP
  `complete` answers 400 `unsupported` to any `payment_data` handler or
  instrument (`internal/acp/handler.go`), and UCP advertises and accepts
  only collect-later instruments (`resolvePayWay` in
  `internal/mcpsrv/ucp_canonical.go`).
- Nuxt repo: `/cart/claim` (query `uuid=<cart>`, plus
  `locale=<code>` for a language other than the build default) claims
  a gateway-built cart into the browser session and lands on the cart
  page in `locale` (absent: the build default);
  `.well-known/oauth-protected-resource[/mcp]` names the Django API as
  the OAuth authorization server (allauth.idp: auth-code + PKCE + DCR).
- Agent discovery is the gateway's alone: `/.well-known/ard.json` and
  `/.well-known/ai-catalog.json` are cut from one entry
  (`mcpsrv.storeEntry`), which names the store as the Server Card does
  (`mcpsrv.IdentityFor`): `.claude/rules/mcp-tools.md`, "Agent
  discovery".
- Nuxt chat widget (`app/composables/useShopChat.ts`) reads the `/chat`
  SSE events; the request, events, locale, `turnId`, `cartToken`,
  `attribution` and `products` rules are in
  `.claude/rules/chat-sse-contract.md` (loads with `internal/chat/**`).
  A change there is a storefront change too.
- Cart source: every agent cart add sends `attribution.agentProtocol`,
  which Django believes beside the internal secret every call carries
  and books as "AI agent": UCP/ACP checkouts their protocol
  (`checkout.SyncCartLines`, like their orders), `/mcp`'s `add_to_cart`
  `mcp` (`django.AgentProtocolMCP`, `handlers.cartAttribution`). The
  chat's `add_to_cart` never sends a protocol: it sends the shopper's
  first-touch `attribution` the storefront relayed
  (`mcpsrv.WithShopperAttribution`), or none.
- Config gates: ACP and chat are per-tenant. The ACP platform bearer
  arrives as `acpBearerToken` and the store's AI provider, model, base URL,
  key and reasoning effort as `aiProfile` on `tenant/resolve` — Django
  includes both only when the resolve call carries the gateway's
  `X-Internal-Token` (same shared secret as the order-event push).
  `/chat` sits behind the
  agent-commerce gate (`tenant.RequireAgentCommerce`), whose 404 is the
  generic one; a store with agent commerce on and no AI profile gets a
  localized 404 from the chat handler. A tenant without an ACP token has
  ACP disabled — every bearer gets 401 from `/acp/*`. `/mcp/admin` is
  not behind the agent-commerce gate: its own gate is the store's
  `staffAiAccess` feature (`.claude/rules/adminmcp.md`).
- Chat spend is bounded in four layers (Traefik, the gateway's
  per-(host, client) limiter, a Redis turn quota, and the store's
  monthly AI token budget recorded in Django), and a turn by its
  own limits: `.claude/rules/chat-sse-contract.md`.
- The storefront's page editor (its `POST /api/builder/assistant` server
  route) reads the `/builder/assistant` SSE events: the request, the
  refusals, the events and their codes are in
  `.claude/rules/builder-assistant-sse.md` (loads with
  `internal/builderassistant/**`). A change there is a storefront change
  too. Django's side is `GET /builder/staff-session`, the `builder` AI
  feature and `AIBudget.resetsAt` (django #866), which ship first.
- Infra repo: manifests under `manifests/app-constructs/grooveshop/base/`,
  path rules on the storefront ingress.
- B2B/wholesale pricing (Django `b2b/` app) is RETAIL-ONLY here by
  design: every gateway catalog/cart/checkout call is anonymous (no
  bearer forwarded), so MCP tools, UCP/ACP checkout and feeds always
  see retail prices — totals stay self-consistent end to end. The one
  exception is a chat turn's cart calls with a cart token: Django prices
  that cart for its owner, so a wholesale shopper's cart shows their
  prices. Only
  `/api/v1/agent/*` forwards agent bearers, and the only current price
  they carry (favourites' `effectivePrice`) is the product's stored
  retail one. Do not thread identity into the catalog/cart clients for
  B2B without redesigning the feed/catalog caching (one artifact per
  tenant assumes one price per product).
