---
paths:
  - "internal/ucp/**"
  - "internal/mcpsrv/ucp_*.go"
  - "internal/mcpsrv/order.go"
  - "internal/checkout/**"
  - "internal/chat/bridge.go"
---

# UCP conventions

This rule applies when changing UCP negotiation, canonical checkout tools, input schemas, or UCP profile/order rendering. For RFC 9421 signatures, sealed signing keys, and order webhooks, see `.claude/rules/ucp-signatures.md`. For detailed fulfillment, update/complete semantics, awaiting-payment states, and outbox codes, see [docs/ucp-checkout-and-webhooks.md](../../docs/ucp-checkout-and-webhooks.md).

## Capability negotiation and discovery budget

- **Negotiate on every canonical UCP tool (`internal/ucp/negotiate.go`, `profiles.go`)**: fetch `meta.ucp-agent.profile` (HTTPS, no redirects, public addresses, 256 KiB cap, cached ≥60s, failures backed off), validate against `internal/ucp/spec/`, check version, and intersect with `BusinessCapabilities`. Return the `error_response` branch (`capabilities_incompatible`) if a root capability is missing.
- **Shared tool pipeline**: all five checkout tools share `negotiated` (`internal/mcpsrv/ucp_checkout.go`); update, complete, and cancel share locking and `finish` (`onSession`).
- **Negotiated extensions**: read order webhook URLs **only** from the negotiated order capability's `config.webhook_url`. Accept `pay_way_id` only when `space.grooveshop.payments.hosted_selection` is negotiated and `HostedPaymentOn()` is true — refuse a gated `pay_way_id`, never ignore it. Silently ignore members of other unnegotiated extensions (`discounts` requires `dev.ucp.shopping.discount`; `fulfillment` requires `dev.ucp.shopping.fulfillment`).
- **Discovery budget (`internal/ucp/profiles.go`)**: every uncached fetch or refresh spends one token from the pod's shared budget (`fetchRate`/`fetchBurst`) and one from the caller's share (`callerFetchesPerMin`/`callerFetchBurst`) keyed by `httpmw.ClientFrom` (`ClientBucket` across all stores). Coalesced waiters still pay their own share once. Exhaustion returns `ErrDiscoveryBusy` (`-32000` with `DiscoveryRetryAfter`). Contexts with no caller fail (`errNoCaller`).
- **OpenRPC `schema` URL**: advertise it only while every method for every advertised capability exists (the five checkout tools plus `get_order`).

## Refusal as a result (`internal/mcpsrv/ucp_refusal.go`)

Business outcomes return a structured UCP result (`messages`) rather than an MCP tool error:

- **With a checkout**: refused `update_checkout`, `complete_checkout`, or `cancel_checkout` answers with the stored checkout (never the unstored snapshot, `withRefusal`), refusal first, `recoverable`, and `incomplete` if open. If a completion holds the lock, read without locking (`busy`); if an open checkout's total changed and cannot be stored without the lock, return an error response instead.
- **Without a checkout (or unrenderable)**: return `ucp.Refused` (`unrecoverable` when no checkout exists to continue, else `recoverable`). `checkout_closed` and `legal_document_unavailable` are always `unrecoverable` with explicit next-step text overriding "retry with a new resource".
- **Unsettled complete refusals**: a refused complete renders the checkout, settles its key first, and stores `Session.Shown` only after (`refusedToPlace`). Refusals that free the key (`conflict`) return an error response while open. Kept refusals append `checkout.RefusalKept` unless no retry can succeed.
- **Line refusals**: emit one message per refused line (`out_of_stock`, `item_unavailable`) pointing to the response line path (or `$.line_items`), never a request path.
- **What stays a tool error**: `unavailable`, `throttled`, `unauthorized`, and pre-negotiation input errors (schema failure, missing profile, invalid idempotency key).

## Wire shapes, input schemas, and idempotency

- **Wire shapes**: canonical tools (`create_checkout`, `get_checkout`, `update_checkout`, `complete_checkout`, `cancel_checkout`) take `meta` (`ucp-agent.profile`, plus `idempotency-key` of 1–255 visible ASCII chars on complete/cancel via `checkout.ValidIdempotencyKey`), `id`, and snake_case `checkout` with flat extensions (`discounts`, `fulfillment`). All six UCP tools (`mcpOnly`) are excluded from the chat server.
- **Payment and `cart_id`**: select offline payment via advertised `checkout.payment.instruments`; online hosted payment uses `space.grooveshop.payments.hosted_selection` (`pay_way_id`) and `requires_escalation` + `continue_url`. Settle region and payment lookups before any cart write. `create_checkout` accepts `cart_id` beside `checkout` (or `checkout.line_items`) and cancels an open same-caller checkout on that cart (`.claude/rules/checkout.md`).
- **Input schemas (`internal/mcpsrv/ucp_inputs.go`)**: composed from `internal/ucp/spec/requests/` (`scripts/ucp-request-schemas.sh`, guarded by `TestRequestSchemasAreCurrent` and `TestRequestStructsDecodeWhatTheSchemasAccept`). `checkoutRequest` composes `cart_id` and `pay_way_id` via `allOf` and drops `required: [line_items]` (`dropRequired`). Unknown fields are ignored on decode; `resolvePayWay` validates instruments.
- **Idempotency (`onSession`, `takeKey`, `docs/idempotency.md`)**: claim `idempotency-key` before reading the checkout. Signed callers scope keys by platform (reusing a key on another checkout is `-32000` `idempotency_conflict`); unsigned callers scope by checkout. Cancel writes `Session.AppliedBy` so its own retry succeeds.
- **`continue_url` and `discounts`**: emit `continue_url` **only** in `requires_escalation` (PSP page while payable, else order page — never cart claim link, open checkouts, `complete_in_progress`, or terminal states). Under negotiated `discounts`, list the cart's current coupon plus rejected submitted codes (each rejected code gets a warning at `$.discounts.codes[i]`).
- **Tenant gates**: `agentCommerceEnabled`, `productFeedsEnabled`, and `agentHostedPaymentEnabled` default to off if omitted; `*On()` enforces subordination to agent commerce.
