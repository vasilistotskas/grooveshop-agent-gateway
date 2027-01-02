---
paths:
  - "internal/ucp/**"
  - "internal/mcpsrv/ucp_*.go"
  - "internal/mcpsrv/order.go"
  - "internal/checkout/**"
  - "internal/chat/bridge.go"
---

# UCP

Read this before you change how a platform is negotiated, a canonical UCP tool, its input schema or the store's UCP
profile. UCP is the protocol an agent platform uses to buy from a store over MCP. The code wins over this page.

| Before you change | Read |
|---|---|
| What an update, a complete, a refusal or an awaiting payment answers | [docs/ucp-checkout.md](../../docs/ucp-checkout.md) |
| Delivery: addresses, carriers, pickup points | [docs/ucp-fulfillment.md](../../docs/ucp-fulfillment.md) |
| `get_order`, or the webhooks that follow an order | [docs/ucp-orders.md](../../docs/ucp-orders.md) |
| Signatures, or a store's signing key | [ucp-signatures.md](ucp-signatures.md) |
| The session behind a checkout | [checkout.md](checkout.md) |
| The codes of tool errors and refusals | [mcp-tool-errors.md](mcp-tool-errors.md) |

The canonical tools are `create_checkout`, `get_checkout`, `update_checkout`, `complete_checkout`,
`cancel_checkout` and `get_order`. Their files:

| File | Holds |
|---|---|
| `internal/ucp/negotiate.go`, `profiles.go` | Negotiation, fetching and caching platform profiles, the discovery budget |
| `internal/ucp/payload.go`, `fulfillment.go` | The checkout as the spec has it |
| `internal/ucp/spec/` | The vendored schemas of the spec |
| `internal/mcpsrv/ucp_checkout.go` | The five checkout tools |
| `internal/mcpsrv/ucp_inputs.go`, `ucp_canonical.go` | Input schemas, and what is read from a request |
| `internal/mcpsrv/ucp_refusal.go`, `ucp_idempotency.go` | Refusals, and the key of a complete or a cancel |

## Every canonical tool negotiates

1. Fetch the profile that `meta.ucp-agent.profile` names.
2. Validate it against the vendored schema, and check its version.
3. Intersect it with `BusinessCapabilities`, the same registry that the store's own profile publishes.
4. Without the root capability the tool needs, answer the `error_response` branch of its output schema:
   `capabilities_incompatible`.
5. Otherwise run the tool, and declare the negotiated capabilities in the answer.

- The five checkout tools open through `negotiated`. Update, complete and cancel then share the key, the
  lock and `finish` (`onSession`).
- Profiles are fetched over https from public addresses only, without following redirects, up to 256 KiB.
  They are cached for at least 60 seconds, and a failure is backed off.
- On a signed request, `meta.ucp-agent.profile` must name the platform that the signature proved, else
  `signature_invalid`.

### What only negotiation allows

| Member | Read only when | Otherwise |
|---|---|---|
| The order webhook URL | The order capability is negotiated. It comes only from that capability's `config.webhook_url` | The platform gets no webhook |
| `discounts` | `dev.ucp.shopping.discount` is negotiated. The profile offers it while the store's promotions are on | Ignored silently |
| `fulfillment` | `dev.ucp.shopping.fulfillment` is negotiated. The profile always offers it | Ignored silently. The checkout then needs a delivery it cannot get, and its `missing` error at `$.fulfillment` says so |
| `pay_way_id` | `space.grooveshop.payments.hosted_selection` is negotiated and `HostedPaymentOn()` | **Refused, never ignored**: ignoring it would complete with an older selection |

### The discovery budget

A fetch costs one token from the pod's shared budget (`fetchRate`, `fetchBurst`) and one from its caller's
share (`callerFetchesPerMin`, `callerFetchBurst`), or neither. So no caller can spend the budget of all.

- It is charged before anything is fetched. A refresh costs the same as a fetch.
- One fetch serves every caller that waits for the same URL. Each of them still pays its own share once, so a
  fetch under way never answers a caller past its share.
- A spent budget is `ErrDiscoveryBusy`: -32000 with `retry_after` (`DiscoveryRetryAfter`).
- A cached profile is served whatever is left.
- The caller is `httpmw.ClientFrom`: an IPv4 address or an IPv6 /64, without the store. So a caller cannot
  multiply its share by the number of stores. Platforms behind one address share one share.
- A context that names no caller fetches nothing (`errNoCaller`). Put every route that resolves a profile
  behind the rate limiter's middleware.

## A refusal is a result, not a tool error

The MCP binding wants business outcomes as a result with the UCP envelope and `messages`. A step fails with an
error that says why, and `refusalOf` decides once, for all five checkout tools, what comes of it.

| What failed | The answer |
|---|---|
| A refused update, complete or cancel | The checkout **as it is stored**, the refusal first among its messages |
| Any other refusal, or one whose checkout cannot be rendered | The spec's error response (`ucp.Refused`) |
| `unavailable`, `throttled`, `unauthorized`, and what is refused before negotiation | A tool error |

Details and severities are in [docs/ucp-checkout.md](../../docs/ucp-checkout.md#refusals).

## Requests

- `meta` carries `ucp-agent.profile`, and `idempotency-key` for a complete and a cancel. `id` names the
  checkout. `checkout` holds the spec's snake_case members.
- Extensions compose flat onto `checkout` (`discounts`, `fulfillment`). Never nest them under a capability's
  name.
- An idempotency key is 1 to 255 visible ASCII characters (`checkout.ValidIdempotencyKey`).
  `MetaIn.validate` refuses others before anything is read or written. The spec sets no maximum, and 255 is
  ACP's bound.
- Settle every lookup and refusal (region, pickup point, payment, room) before the first cart write, creating
  the cart included. A refused call then leaves the cart as the stored session knows it.
- These tools and `get_order` are never on the chat server (`mcpOnly`), because a model cannot supply
  `meta`. Chat hands over a checkout link instead.

### `cart_id`

`create_checkout` takes a `cart_id` or `checkout.line_items`, never both.

- The spec has `cart_id` in its cart capability, as a member of `checkout`. The profile does not offer that
  capability. So the member sits beside `checkout`, outside the negotiated shape.
- The newest create holds the cart, and cancels an open checkout on it. See
  [docs/checkout-cart.md](../../docs/checkout-cart.md).

### Payment

- A platform selects an offline method by an instrument that the checkout advertises
  (`checkout.payment.instruments`). `resolvePayWay` turns it into a pay way.
- An online method is not an instrument, because the buyer pays on the provider's page and the platform
  acquires nothing. It cannot be an Action either: both standard ones need a `payment_instrument_id`.
  `requires_escalation` with `continue_url` carries it.
- It is chosen with `pay_way_id`, a member of the store's own declared extension.
- Declare and accept that extension only while `HostedPaymentOn()`. Django folds the plan flag and the
  `AGENT_HOSTED_PAYMENT_ENABLED` setting into `agentHostedPaymentEnabled`.
- Every store gate (`agentCommerceEnabled`, `productFeedsEnabled`, `agentHostedPaymentEnabled`) is a plain
  boolean that Django always sends. A missing one reads as off. The `*On()` accessors also require agent
  commerce.

## Input schemas are the spec's

- `internal/ucp/spec/requests/` holds the request schema of each operation, generated from the vendored spec
  by `scripts/ucp-request-schemas.sh`. `compose.json` there names the extensions it composes. Run the script
  after every change of the vendored spec: `TestRequestSchemasAreCurrent` refuses files from another one.
- Never edit a generated file. Compose the store's own members onto it where the schemas are assembled
  (`checkoutRequest`, with `allOf`), and describe each as the store's own.
- The schemas are open. A member that no handler reads is dropped when the arguments are decoded, never
  refused.
- Each extension composes its own copy of the checkout. So `dropRequired` removes `required: [line_items]`
  from every copy on create, where a `cart_id` can take its place.
- The schema accepts any instrument, because the generator (`internal/ucp/spec/requests/generator`) resolves
  the instrument's `{"$ref": "#"}` onto the Payment object. `resolvePayWay` checks it.
- `TestRequestStructsDecodeWhatTheSchemasAccept` keeps each request struct to members that its schema
  describes.

## The idempotency key

Complete and cancel take their key before the checkout is read (`takeKey`).

| The same key with | Answer |
|---|---|
| The same call | The answer the key keeps |
| Other arguments | JSON-RPC -32000 `idempotency_conflict` |
| A call that still runs | The answer of a busy checkout |

- The platform that signed is part of the key's scope. Its key used for another checkout is another payload,
  so it is the conflict.
- An unsigned caller's key is scoped to the checkout, because unsigned callers cannot be told apart.
- A cancel leaves its mark in the checkout (`Session.AppliedBy`). So its own retry is answered with the
  canceled checkout, while another cancel is refused.

All cases are in [docs/idempotency.md](../../docs/idempotency.md).

## The published profile

- Publish the service's `schema` URL (OpenRPC) only while every method it defines for an **advertised**
  capability exists: the five checkout tools and `get_order`. Declaring it asserts a contract that machines
  check.
- Its cart and catalog methods belong to capabilities the profile does not advertise, so a negotiating
  platform never calls them.
