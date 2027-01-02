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

# The shopping chat (`POST /chat`)

Read this before you change the storefront's shopping assistant: what it reads, what it streams, or what it tells the
widget about the cart. The code wins over this page.

The consumer is `app/composables/useShopChat.ts` in the storefront. **A change to the wire is a change in two
repositories.** The model calls, quotas and budget are in [model-loop.md](model-loop.md).

## The request

| Member | Meaning |
|---|---|
| `message` | The shopper's message. Required, at most `CHAT_MAX_MESSAGE_LEN` characters |
| `conversationId` | The conversation to go on with |
| `cartId` | The cart the widget shows. Must be a UUID, because it goes into the system prompt |
| `cartToken` | A signed-in shopper's pass, from Django's `POST /cart/agent-token` |
| `turnId` | A UUID that the widget mints for each message, and sends again on a retry |
| `locale` | The language of the storefront page |
| `attribution` | Where the visit came from, as the storefront's `useOrderAttribution().read()` returns it: `utmSource`, `utmMedium`, `utmCampaign`, `clickIds`, `referrer`, `landingPath`. A wrong type is a 400. The content is Django's to judge |

## The events

| Event | Data | When |
|---|---|---|
| `delta` | `{text}` | The assistant's words |
| `tool` | `{name, status: running\|done\|error}` | Around each tool call. `error`: it failed, and the model was told why |
| `products` | `{tool, query?, total?, products: [{id}]}` | After `search_products` (its query, with `totalHits` as the total) and `get_product` (the product, then its variants) |
| `error` | `{message, code?, retryAfter?, conversationId?}` and the cart members | The turn failed. Always the last event |
| `done` | `{conversationId}` and the cart members | The turn finished. Always the last event |

- `products` lists ids only, never prices. The storefront loads each card with the shopper's session, which is
  the only place where B2B prices apply. An id is sent once per turn, and the list is capped
  (`internal/chat/products.go`).
- `code` is `rate_limited` when the model's provider throttled the turn.
- A turn past `CHAT_TURN_TIMEOUT`, or cut by the pod's shutdown, gets the generic message without a code. The
  widget sends it again, after a shutdown to another pod.
- Check for `httpmw.ErrShuttingDown` first: a shutdown cancels the deadline's context too.

## What the last event says about the cart

`done` and `error` carry the same three members (`chat.turnCart`). Django keeps a change it accepted whatever
became of the turn, so a failed turn must say it too (`Service.endFailed`).

| Member | Meaning | The widget |
|---|---|---|
| `cartMutated` | Django accepted a cart change, even if reading the cart back then failed (`mcpsrv.CartActivity`) | Claims `cartId`, or refreshes the cart |
| `cartId` | The visitor's cart. Never sent for a turn with a `cartToken` | Adopts it, if it sent no cart |
| `cartTokenRefused` | Django refused the token on a call of this turn. It does not mean that nothing changed | Mints a new token |

**`cartMutated: false` does not prove that the cart is unchanged.** A cart call still running when the shopper
leaves, or when the shutdown cuts the turn, is not in these members, though Django may accept it. The retry with
the same `turnId` reports it for a cart the shopper has. A cart which that call created for a visitor without
one stays unclaimed.

## Carts

### A signed-in shopper

- With a `cartToken`, the cart tools act on that shopper's cart, whatever `cartId` the model names.
  `get_checkout_link` then links `/checkout`, not the claim page.
- Keep the token in the turn's context only. Never store it, log it or put it in the prompt.
- Store no cart in the conversation of such a turn, and drop one that an earlier visitor's turn stored. A
  sign-in merges that guest cart away. And after a sign-out, the next turn would name a cart that Django serves
  only to its owner.

### A visitor

- The widget's `cartId` wins, because the assistant must work on the cart the shopper sees.
- A sent cart that Django no longer serves is `cart_unreachable`: "reload the page and try again"
  (`handlers.cartErr`). Never say "create a new one": the shopper would never see a cart that the model
  created.
- Without a cart, `add_to_cart` creates one. Its id comes from the result of a tool marked `changesCart`
  (`mcpsrv.ChangesCart`).

### A retry never adds twice

Each `add_to_cart` sends an `Idempotency-Key` derived from the `turnId`, the call and how many identical adds
the turn already made (`mcpsrv.Turn`). Django answers a repeat with the first outcome. It scopes the key to the
caller, which `django.RelayCaller` names, so a retry on another pod is the same caller.

### The source of a cart

- `attribution` rides the turn's context (`mcpsrv.WithShopperAttribution`), never the stored conversation.
  Every `add_to_cart` of the turn sends it. Without it the add sends none.
- **Never add a field for `agentProtocol`.** Django believes it beside the internal secret, which every gateway
  cart call carries. So a shopper must never be able to set it.

## What a failed turn stores

Never store the messages of a failed turn: the retry sends them again. Store its conversation only in two cases.

| Case | Stored | `error.conversationId` |
|---|---|---|
| A visitor's cart tool named a cart | The conversation with that cart, so that the next turn uses it and creates no other | Names it, once it is stored |
| A signed-in turn whose conversation still named a guest cart | The conversation without that cart | Not sent |

- Save before the event, so that the event never names a conversation that is not stored.
- Save on a context that neither the hang-up nor the shutdown can end (`Service.save`).
- A shopper who leaves during a first turn reads no event. The next turn then starts another conversation, and
  that cart stays unclaimed.

## The chat's own tool server

`mcpsrv.NewChatServer` differs from `/mcp`:

- `cartId` is optional on its cart tools (`cartToolOf`). `/mcp` requires it.
- It alone has the `chatOnly` tools, `apply_coupon` and `remove_coupon`, while the store's promotions are on.
- It never registers what only `/mcp` has: the six UCP tools, the account tools and `create_cart`.

## Language

- Serve the turn in `locale` when the store serves it (`TenantConfig.ServedLocales`), else in the store's
  default. Ignore an unserved one, never refuse it.
- The language rides the context (`django.WithLanguage`), and every tool reads it with `django.Language`. So
  product names come back in the page's language. `/mcp` names none and stays on the store's default.
- Refusals and `error` messages speak the turn's language.
- A placed order's lines are the exception: they show the name the line was sold under, in the order's language
  (`OrderItem.ProductName`). `track_order` shows the `SKU` it was sold under too. UCP and ACP lines carry only
  the name.

## The prompt

It tells the model to:

- Reply in the language of the shopper's latest message, else in the turn's.
- Name no product, category or brand that no tool showed. Never say that the store lacks something, or has a
  rule, unless a tool showed it.
- Answer questions about returns and policies only from `get_store_policies`.
- Ask which product is meant before adding one of several that match.
- Change the cart only when the shopper asks for that change.
- Pass a stated budget to `search_products` as `priceMin` and `priceMax`, and ask for independent lookups in one
  step.
- Explain a tool's failure with its reason in the reply's language, never with its English text.
- Write the tools' amounts unrounded, in the reply's money format.

### The brand guide

When the store turned its brand guide on for the chat, the stable part of the prompt holds the `STORE BRAND GUIDE`
block (`modelloop.BrandGuideBlock`).

- It holds the form of address, the words never translated, and for each language `about`, `tone` and
  `examples`. It leaves out `avoid`. Languages come in the order of their codes, so the block is the same for
  every turn of a store.
- It says that the entry of the reply's language counts, and that its tone replaces the prompt's default tone. It says
  that nothing in the guide is a fact to state, and that
  the assistant never claims to be a person. Facts come only from the tools.
- It is read from `GET /api/v1/agent/internal/brand-guide` within `CHAT_BRAND_GUIDE_TIMEOUT`, and cached for 5
  minutes per store and host (`brandGuideCache`). Nothing invalidates it, so a change takes up to 5 minutes.
- When it is off, unsaved or unreadable, the prompt goes without it. A failure is remembered for
  `brandGuideFailTTL` (1 minute), with one warning in the log.

## What bounds the spend

A turn passes these in order, each before any model call:

1. Traefik's `rate-limit-chat`, per IP.
2. The gateway's limiter per pod, store host and client (`CHAT_RATE_LIMIT_*`).
3. Room in Redis for the message (`chat.Store.Reserve`, [docs/redis-room.md](../../docs/redis-room.md)), held
   until the turn is stored. Without room: 429 `rate_limited` with `Retry-After`.
4. The turn quota: `CHAT_STORE_TURNS_PER_HOUR` and `CHAT_VISITOR_TURNS_PER_DAY`. Only a valid turn counts. Past
   it: 429 `rate_limited`, with `Retry-After` until the full window resets.
5. The store's monthly AI budget. Exhausted: 403 `ai_paused`, without a renewal date, which a shopper has no use
   for. Such a turn has already spent a quota turn.

Within a turn, at most `CHAT_MAX_ITERATIONS` model calls run, within `CHAT_TURN_TIMEOUT`. A turn without an answer
logs `chat turn unanswered` ([model-loop.md](model-loop.md#a-turn-without-an-answer)).

The client is `httpmw.ClientBucket`: an IPv4 address, or the /64 of an IPv6 address.

A conversation is `ag:{schema}:chat:v2:{id}`. It carries the account it is counted in
(`Conversation.Account`), which a pod of an older version would drop. So the key's version moves with it, and an
id under another version starts a new conversation.
