---
paths:
  - "internal/chat/**"
  - "internal/modelloop/**"
  - "internal/ai/quota.go"
  - "internal/room/**"
  - "internal/mcpsrv/turn.go"
  - "internal/mcpsrv/cart_activity.go"
  - "internal/mcpsrv/shopper_attribution.go"
  - "internal/mcpsrv/server.go"
  - "internal/mcpsrv/cart.go"
  - "internal/django/language.go"
  - "internal/django/caller.go"
  - "internal/django/cart_token.go"
---

# Chat SSE contract (`/chat`)

This rule applies when changing the shopping chatbot (`internal/chat`), the shared model loop (`internal/modelloop`), or chat-specific MCP tool wiring. The consumer is the storefront's `app/composables/useShopChat.ts`; any wire change is a cross-repo change.

## Request and SSE events

Request body: `{message, conversationId?, cartId?, cartToken?, turnId?, locale?, attribution?}`.

| SSE event | Payload | Behaviour |
|---|---|---|
| `delta` | `{text}` | Streamed assistant text. Text following an earlier model call starts with a blank line (`modelloop.paragraphBreak`). |
| `tool` | `{name, status: running\|done\|error}` | Tool lifecycle. `error` means the tool failed (or was cut by hang-up/shutdown) and the model was told why. |
| `products` | `{tool, query?, total?, products: [{id}]}` | Follows `tool: done` for `search_products` (`query` + `totalHits`) and `get_product` (product then variants), deduplicated and capped (`internal/chat/products.go`). IDs only, never prices, so the storefront loads cards with B2B session pricing. |
| `error` | `{message, code?, retryAfter?, conversationId?, cartId?, cartMutated, cartTokenRefused}` | Terminal failure. `code: rate_limited` + `retryAfter` on provider `429` or in-stream throttle; timeout (`CHAT_TURN_TIMEOUT`) or shutdown (`httpmw.ErrShuttingDown`) sends localized `turn_failed` with no code. Carries `done`'s cart fields (`chat.turnCart`). |
| `done` | `{conversationId, cartId?, cartMutated, cartTokenRefused}` | Terminal success. |

## Cart state, tokens, and failed turns

- **Shared cart summary (`chat.turnCart`)**: both `done` and `error` (`Service.endFailed`) report `cartId?`, `cartMutated`, and `cartTokenRefused`. `cartMutated` is set when Django accepts a cart change (`mcpsrv.CartActivity`), even if read-back fails. A cart call still in flight when the shopper leaves or shutdown hits is not reflected, so `cartMutated: false` does not guarantee no change occurred.
- **Failed turn persistence**: store a failed turn's conversation only when a visitor's cart tool named a cart (so a retry uses that cart instead of creating a second one) or when a signed-in turn must clear an old guest cart from the stored conversation. Store no messages from the failed turn (retry resends them). Save on a detached context (`Service.save`) before emitting `error`, and set `error.conversationId` only after the save succeeds.
- **Signed-in `cartToken`**: comes from Django `POST /cart/agent-token` and stays in request context only (never stored in conversation, prompt, or logs). Cart tools act on that shopper's cart regardless of model `cartId`, and `get_checkout_link` links `/checkout` instead of cart claim. Omit `cartId` on `done`/`error` and drop any stored guest cart ID (sign-in merges it away). If Django refuses the token, set `cartTokenRefused: true` so the widget mints a fresh one (`cartMutated` can still be `true`).
- **Anonymous `cartId` and unreachable carts**: `done.cartId` comes from tools marked `changesCart` (`mcpsrv.ChangesCart`) on anonymous turns only. If a sent cart is unreachable, return `cart_unreachable` ("reload the page and try again"), never "create a new one" (`handlers.cartErr`).
- **Retry idempotency (`turnId`)**: the widget mints a UUID per message and reuses it on retry. Each `add_to_cart` derives an `Idempotency-Key` from `turnId`, the call, and the count of identical adds (`mcpsrv.Turn`); `django.RelayCaller` preserves caller identity across pods so Django deduplicates retries.
- **Attribution**: `attribution` (`chat.chatAttribution`) carries `{utmSource?, utmMedium?, utmCampaign?, clickIds?, referrer?, landingPath?}` in turn context (`mcpsrv.WithShopperAttribution`), never in the stored conversation, and is sent on `POST /cart/item`. Never accept `agentProtocol` from the shopper.
- **Chat MCP server (`mcpsrv.NewChatServer`)**: makes `cartId` optional on cart tools (`cartToolOf`), registers `chatOnly` coupon tools (`apply_coupon`, `remove_coupon`), and omits `/mcp`-only tools (six UCP tools, account tools, `create_cart`).

## Language, prompt, and brand guide

- **Locale**: serve the turn in `locale` if in `TenantConfig.ServedLocales`, else fall back to the store's default (ignore unknown locales rather than failing). Context carries it via `django.WithLanguage` for `X-Language`, search `languageCode`, and translations. Placed order lines stay in the order's language (`OrderItem.ProductName`; `track_order` also shows `OrderItem.SKU`).
- **Prompt rules**: reply in the shopper's latest language (else the turn's language via `text.LanguageName`). Never invent products, categories, brands, or store policies; answer policy questions from `get_store_policies` only. Ask before adding when multiple matches exist. Pass stated budgets as `priceMin`/`priceMax`, batch independent lookups, change the cart only when asked, explain tool failures in the reply's language, and format tool amounts unrounded.
- **Brand guide**: `django.Client.ChatBrandGuide` (`GET /api/v1/agent/internal/brand-guide`, timeout `CHAT_BRAND_GUIDE_TIMEOUT` default `2s`) caches per `(schema, host)` in `brandGuideCache` for `5m` (max 512 stores, no invalidation). When active, insert `modelloop.BrandGuideBlock` in the stable system prompt (form of address, untranslated terms, sorted language entries with `about`/`tone`/`examples`, never `avoid`), stating that guide text is style-only (never facts) and the assistant never claims to be human. Cache failures (`404`/`5xx`/timeout) for `brandGuideFailTTL` (`1m`) with one warn log, leaving the prompt unchanged.

## Spend limits, room, and model loop

Chat spend is bounded in four layers, using `httpmw.ClientBucket` (IPv4 or IPv6 `/64`) as the client key:

1. **Traefik `rate-limit-chat`** (per IP).
2. **Gateway per-pod `(host, client)` limiter** (`CHAT_RATE_LIMIT_*`).
3. **Redis turn quota (`ai.Quota`, `ag:{schema}:chat:quota:…`)**: `CHAT_STORE_TURNS_PER_HOUR` per store per clock hour and `CHAT_VISITOR_TURNS_PER_DAY` per client per store per UTC day. Counted only for valid turns before any model call; refusal spends neither window and returns `429` `rate_limited` + `Retry-After`.
4. **Store monthly AI token budget (`internal/ai/budget.go`)**: checked after the quota succeeds. Django (`GET /api/v1/tenant/ai-usage`) is the source of truth; Redis (`ag:{schema}:ai:budget:v2`) caches `ok`/`exhausted` (with `resetsAt`) for `AI_BUDGET_CHECK_TTL` (`60s`). Exhausted returns `403` `ai_paused` with no renewal date (only the builder assistant exposes `resetsAt`). Redis/Django errors or unparseable dates fail closed with `503`. After every turn reaching the model (after writing `done`/`error`), report summed input+output tokens to Django on `context.WithoutCancel` bounded by `UPSTREAM_TIMEOUT` and refresh Redis (`exhausted` overwrites unconditionally; `ok` uses `SET NX` so stale `ok` never reopens an exhausted store). Log report failures at error and increment `gateway_ai_usage_report_failures_total`. Unfinished streams report no tokens; the turn quota bounds unmetered prompt spend.

- **Redis room**: `chat.Store.Reserve` (`internal/room`, `docs/redis-room.md`) reserves space before spending a turn, returning `429` `rate_limited` + `Retry-After` when full. Conversations live under `ag:{schema}:chat:v2:{id}` (carries `Conversation.Account`).
- **Model loop (`modelloop.Run`)**:
  - Build the model client once (`chat.New`) with no SDK retries.
  - Allow at most `CHAT_MAX_ITERATIONS` calls. On the final call, omit all tool declarations and append `modelloop.lastCallInstruction` to the system prompt (never stored, never as a trailing user message) because some providers ignore `tool_choice: none`, end empty without it, or reject trailing user messages after tool results. Ignore any tool calls returned on the final call.
  - Accept only `finish_reason` in `modelloop.completeFinishes` (`tool_calls`, `stop`). Assign per-ID indexes via `modelloop.toolCallIndexes` for providers that omit delta `index`. Fail the turn without running tools if cut by token cap, content filter, or missing finish.
  - If no text reached the shopper, send the localized "needed more steps" message and log `chat turn unanswered` at warn with call count, `finish_reason`, `unrun_tool_calls` (offered names only), and `unoffered_tool_calls` (count only, never raw model-invented names).
  - `CHAT_TURN_TIMEOUT` bounds model calls and when a tool call may start, without aborting an already-running tool call. Check `httpmw.ErrShuttingDown` first so shutdown cuts report cleanly.
