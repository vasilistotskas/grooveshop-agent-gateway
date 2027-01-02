# AGENTS.md

Guidance for AI coding agents (Claude Code, Codex, Antigravity, OpenCode) working in this repository. This file
holds what every task needs. Details are in `.claude/rules/` and `docs/`.

## Project Overview

The **agent gateway** is a Go service that makes every GrooveShop store usable by AI agents. It is a protocol
adapter: all commerce state is in Django (a REST API in camelCase), sessions and caches are in Redis. It holds no
database and no secrets of payment providers.

Traefik routes these paths of every store's own domain to it:

| Path | Surface |
|---|---|
| `POST /mcp` | The MCP server for shoppers' agents: shop tools, the UCP checkout tools, `get_order`, and tools for a linked account |
| `POST /mcp/admin` | The MCP server for the store's own team: reads, drafts of pages (never publishes), and the actions that Django declares |
| `GET /mcp/server-card`, `/.well-known/ard.json`, `/.well-known/ai-catalog.json` | The documents that describe `/mcp` |
| `GET /.well-known/ucp` | The store's UCP profile |
| `/acp/*` | ACP checkout, as REST |
| `/feeds/*` | Product feeds: `google.xml`, `meta.xml`, `tiktok.xml`, `acp.json` |
| `POST /chat` | The storefront's shopping chat (a stream), on the store's own AI provider |

These are reached only inside the cluster:

| Path | Surface |
|---|---|
| `POST /builder/assistant`, `POST /builder/assistant/plan` | The AI assistant of the page editor (a stream), called by the storefront's server. It never writes to Django |
| `POST /internal/events/order-status`, `POST /internal/feeds/invalidate` | Django's order events and feed invalidation, behind a shared secret |
| `GET /healthz`, `GET /readyz`, `GET /metrics` | Health and metrics. Readiness needs Redis and the signing-key check, never Django |

## Commands

Run them from the repository root. The `/gateway-test` skill wraps them. Hooks run `gofmt` and `go vet` on each Go
file that Claude Code edits.

```bash
go build ./...                                        # Compile
go test ./internal/...                                # Unit tests
go test -tags integration ./internal/integration/...  # Integration tests (Docker)
go test -tags realstack ./internal/realstack/...      # Against a real Django (images, about 12 minutes)
golangci-lint run                                     # Lint (v2 config)
go tool govulncheck ./...                             # Known vulnerabilities the code reaches
go mod tidy -diff                                     # go.mod and go.sum are tidy
go run ./cmd/gateway                                  # Run (export the variables of .env first)
docker build -t agent-gateway .                       # Production image
```

- CI runs the tests with `-race`, which needs cgo and a C compiler. Locally it works where `go env CGO_ENABLED`
  prints `1` and `gcc` is installed.
- CI fails below `COVERAGE_FLOOR` (`ci.yml`), over the unit and the integration tests together. Raise the floor as
  coverage grows. Never lower it to make a run pass.
- The real-stack test needs `REALSTACK_DJANGO_IMAGE`, `REALSTACK_GATEWAY_IMAGE` and much memory. CI runs it
  nightly, before a release, and when the test or the runbook changes.

## Read before you change

Claude Code loads a rule by itself when you read a file it covers. Other agents do not: read it first. Read it too
when you change the area from somewhere else. Rules are in `.claude/rules/`.

| Area | Packages | Read |
|---|---|---|
| Checkout sessions, orders, carts | `internal/checkout`, `internal/room` | `checkout.md`, and the page of `docs/` it names |
| Repeated calls and their keys | `internal/checkout/idempotency.go` | `docs/idempotency.md`. Change its table before the code |
| UCP | `internal/ucp`, `internal/mcpsrv/ucp_*.go`, `order.go` | `ucp.md` |
| Signatures, signing keys, `cmd/ucp-sign` | `internal/httpsig`, `internal/mcpsrv/signature.go`, `internal/ucp/keys.go` | `ucp-signatures.md` |
| Order webhooks | `internal/server/internalapi.go`, `internal/ucp/webhook.go` | `docs/ucp-orders.md` |
| ACP | `internal/acp` | `acp.md` |
| Any MCP tool | `internal/mcptool`, `internal/mcpsrv` | `mcp-tools.md`, `mcp-tool-errors.md` |
| Discovery documents | `internal/mcpsrv/discovery.go`, `servercard.go` | `mcp-discovery.md` |
| What a store serves | `internal/django/tenant_config.go` | `store-features.md` |
| The team's MCP server | `internal/adminmcp` | `adminmcp.md`, `adminmcp-actions.md`, `adminmcp-builder.md`, `builder-catalogue.md`, `adminmcp-draft-view.md` |
| Bearer tokens | `internal/identity` | `identity.md` |
| The chat | `internal/chat` | `chat-sse-contract.md` |
| The page editor's assistant | `internal/builderassistant` | `builder-assistant-sse.md`, `builder-plan-mode.md` |
| The plan mode's quality set | `cmd/plan-eval`, `internal/planeval` | `builder-plan-mode.md` |
| Model calls, AI budget and quotas | `internal/modelloop`, `internal/ai` | `model-loop.md` |
| Product feeds | `internal/feeds`, `internal/httphdr` | `feeds.md` |
| Which store a request is for | `internal/tenant` | `tenant.md` |
| Calls to Django | `internal/django`, `contract/` | `django-client.md`, `django-consumer-contract.md` |
| Environment variables | `internal/config` | `config.md` |
| Middleware, logs, metrics, health | `internal/httpmw`, `internal/obs`, `internal/server` | `httpmw-obs.md` |
| Start, stop, timeouts | `cmd/gateway` | `shutdown.md` |
| Links to a store's pages | `internal/storefront` | `storefront-links.md` |
| What a caller can store in Redis | `internal/room` | `docs/redis-room.md` |

Helpers without a rule: `internal/text`, `internal/money` (integer cents) and `internal/media` (image URLs).
`testdata/fixtures/django/` holds responses recorded by hand. They prove that a DTO decodes, not that Django
still sends a field. The consumer contract does that.

## Layers

Each row imports only rows below it, and within a row only along its arrows. `go list -f '{{.Imports}}'` shows a
package's imports.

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

## Rules

### Stores

- **No store's name or production domain in code.** Everything keyed by a store derives from the schema on the
  request. Tests use `demostore`, `acme` and `alpha`.
- Read the store from the real `Host` header only.
- A feature that is off is off on every surface. Read it only from `TenantConfig.Features`.
- Take facts about a store from Django. Never put in a default.

### Money and orders

- Django computes every total. Never add one up here.
- Decode money as `json.Number`, hold it as integer cents, and format it only at the edge.
- Never let an answer lead to a second order while the first may exist. A checkout that is not found is not
  "nothing happened".
- An order is placed only at the total and from the cart that its checkout showed, with the legal texts it linked.

### Answers

- A tool's business failure is a `mcptool.ToolError`, never a `*jsonrpc.Error`. The only exceptions are the spec's
  own: UCP discovery, and an idempotency key used again with other arguments.
- UCP's checkout tools answer a refusal with a result, not with a tool error.
- Every error on `/acp/*` has the spec's shape.
- Mark text that someone else wrote with `mcptool.Untrusted`.

### Redis

- Keys are `ag:{schema}:…`. A family that pods of another release could misread has a version in its key: bump it
  when the shape changes, or the way pods write it.
- A write that depends on what the key holds is a script (`redis.NewScript`), never a read and then a write.
- Encode with `text.JSON`, never `json.Marshal`, which makes `&`, `<` and `>` six times as long.
- Nothing is evicted: `redis-gateway` is this service's own instance, with `noeviction`. So give a value that a
  caller can cause a length and an account (`docs/redis-room.md`).
- A flush or a restore can still lose a record. Keep the code that copes with a missing one.
- Never store a secret in clear. Signing keys are sealed, and a store's credentials stay in memory.

### Code

- No fallback, legacy or compatibility code. Differences between environments are configuration values, never
  conditions on `ENV`.
- Write small DTOs by hand, in camelCase, and decode them with `UseNumber()`.
- Cut text with `text.Runes` or `text.Ellipsize`. Cutting bytes splits Greek letters.
- Build links into the storefront in `internal/storefront`, never from a literal.
- Log with the request's context whenever one is in scope. Name a store with the key `tenant`
  (`obs.KeyTenant`), never `schema`. Never put a store in a metric's label.
- Lines are about 80 characters. Comment only what the code cannot show.

## How to add

| To add | Follow |
|---|---|
| A tool that depends on a store feature | `mcp-tools.md`, "How to add a tool that depends on a store feature" |
| A staff tool, or one that writes a draft | `adminmcp.md`, "How to add a tool". Any other store write is an action in Django's registry and needs no gateway code. A write tool of another kind needs the owner's approval first |
| A call to Django | `django-client.md`, "How to add a Django call" |
| A setting of a store | `tenant.md`, "How to add a setting of a store" |

## Contracts with other repositories

| Repository | Contract |
|---|---|
| `grooveshop-django-api` | `contract/django-consumer.openapi.json` declares what the gateway needs. The "API contract" check, required on `main`, refuses a contract that the Django in staging and production does not serve. `api-contract/README.md` there says how to split a change |
| `grooveshop-storefront-ui-node-nuxt` | The chat's events (`app/composables/useShopChat.ts`), the assistant's (its `POST /api/builder/assistant` routes), `/cart/claim`, and `/.well-known/oauth-protected-resource[/mcp]`, which names Django as the OAuth server. A change to one is a change in both repositories |
| `grooveshop-infrastructure` | The manifests in `manifests/app-constructs/grooveshop/base/`, and the paths on the storefront's ingress |

### Payments

- An order is paid on Viva's hosted page (UCP `requires_escalation` with `continue_url`), or collected later,
  such as cash on delivery. ACP takes only the second.
- Any delegated card payment is refused, on UCP and on ACP.

### Credentials of a store

- Django sends `acpBearerToken` and `aiProfile` on `tenant/resolve` only to a call with the gateway's
  `X-Internal-Token`.
- Without an ACP token, ACP is off for the store, and every bearer gets 401.
- `/chat` needs agent commerce, whose 404 is the generic one. With it on and no AI profile, the chat's own 404 is
  in the store's language.
- `/mcp/admin` needs the store's `staffAiAccess` feature, not agent commerce.

### Where a cart came from

Django records it from the `attribution` of a cart call, and believes `agentProtocol` only beside the internal
secret.

| Cart call | Sends |
|---|---|
| A UCP or ACP checkout | Its protocol |
| `add_to_cart` on `/mcp` | `mcp` (`django.AgentProtocolMCP`) |
| `add_to_cart` in the chat | The shopper's own first touch, or nothing. Never a protocol |

### Wholesale prices

Agents see retail prices only. Every catalogue, cart and checkout call is anonymous, so a feed or a cached answer
is the same for everyone. The one exception is a chat turn with a cart token: Django prices that cart for its
owner. Do not pass an identity into those calls without redesigning the caches.

## Releasing

A release is a pushed `vX.Y.Z` tag, not a merge.

1. Get an independent review of everything since the last tag (`git diff <last tag> origin/main`). Give the
   reviewer the code, not your conclusions. Reviews of single pull requests have missed faults that it found.
2. Read it, then push the tag. `release.yml` refuses to publish unless the real-stack test, the tidy, image and
   vulnerability checks pass.

A test written together with its fix does not prove a contract. Check the other side's code.

When a release moves a Redis key, read [docs/runbook/operations.md](docs/runbook/operations.md) first. After a
production change, run the smoke check of the
[runbook](docs/agent-protocols-runbook.md).

## Documentation citations

The docs site (`grooveshop-docs`) cites this repository's files. Every pull request runs
`.github/workflows/docs-claims.yml`, which fails a change that moves or removes a cited one. Fix those pages in a
`grooveshop-docs` pull request from a branch of the same name, then run the job again.

Use the `gateway-contract-reviewer` agent on a change before you open its pull request.

## What's new entries

A change store staff will notice ships with a `whats-new/<slug>.yaml` entry, in Greek and English, in plain words
and with the glossary's terms. It reaches the store admin once its release is live.

Every `feat`, `fix` and `perf` pull request declares one line in its body, checked by CI:

- `What's new: whats-new/<slug>.yaml`
- `What's new: in <repo>#<n>`, when the entry is in another repository's pull request
- `What's new: none`

The schema, the glossary and the checks are in grooveshop-django-api:
[`docs/whats-new.md`](https://github.com/vasilistotskas/grooveshop-django-api/blob/main/docs/whats-new.md).
