---
paths:
  - "internal/mcptool/**"
  - "internal/mcpsrv/**"
  - "internal/adminmcp/**"
---

# What a tool answers when it fails

Read this before you add or change an error of a tool on `/mcp`, the chat or `/mcp/admin`. An agent acts on the code
and the hint, so both are part of the contract.

## The shape

- A business failure is `CallToolResult{IsError: true}` with an `mcptool.ToolError` as JSON text. Return it as a
  plain Go error from a typed handler: the SDK wraps it.
- Never return a `*jsonrpc.Error` for a business condition. Only [two cases](#protocol-errors) are protocol
  errors.

| Member | Holds |
|---|---|
| `code` | What the agent branches on |
| `hint` | What to do next, in the gateway's words |
| `detail` | Django's own explanation, or its validation messages. Never a raw body or the text of a 5xx |
| `problems` | For `invalid` and `invalid_document`: `Page`, `Path`, `Code`, `Message` in the gateway's words, and `Detail`, a reason written elsewhere, marked untrusted |
| `retryAfterSeconds` | How long to wait, when that is known |

## Django's failures

Map them through `upstreamErr`. Each server has its own.

| Django | `/mcp` and the chat | `/mcp/admin` |
|---|---|---|
| 404 | `not_found` | `not_found`, after the access check ([adminmcp.md](adminmcp.md)) |
| 403 | `not_found`, because for an agent "not yours" is the same | `agent_cannot_publish` when that is Django's code, else `not_allowed`, because the person must learn that it is their role |
| 401 | `unauthorized`: link the account again | `unauthorized`: connect the store again |
| 429 | `throttled`, with the wait | The same |
| 409 | Django's code, else `conflict` | `conflict`. An outdated page is `revision_conflict`, with its revision and time in the hint and never who saved it, which is text a person wrote |
| 400 | Django's code, else `invalid` | `invalid`. A refused page is `invalid_document`, with its `problems` |
| 5xx, or no answer | `unavailable`, without any text of Django's | The same. The hint says when it was the storefront or the search that Django could not reach |

Refusals of a store action keep Django's own codes ([adminmcp-actions.md](adminmcp-actions.md)).

## The gateway's own codes

| Code | When |
|---|---|
| `unauthorized` | An account tool without a linked account |
| `not_granted` | The token lacks the tool's scope |
| `no_cart` | A cart tool was called without a `cartId`, and no shopper is signed in (`mcpsrv.noCart`) |
| `cart_line_limit` | A full cart has no room for another product. The hint gives the store's limit |
| The coupon's reason | The store refused a coupon |
| `unavailable`, with `retryAfterSeconds` | The checkout records in Redis cannot be reached (`errCheckoutUnavailable`) |
| `outcome_unknown` | The answer to a write action was lost. Check the store, never retry |
| `awaiting_approval`, `proposal_declined`, `proposal_expired` | A proposed change that did not happen |

`no_cart` cannot tell an agent that has no cart from one that left out the id it holds. So its hint says to pass
the id, else what to do. The one of `apply_coupon` says to ask for the product first, and never to add one only
to try a code.

## A cart that cannot be reached

Use `handlers.cartErr`, or `handlers.cartGoneErr` for a call on the cart itself. A 404 for a line or a product
stays theirs.

- The cart is gone on a 404 with the code `cart_not_found`, on a 403, and when Django served another cart
  (`django.ErrCartUnreachable`).
- A bare 404 is a feature that the store switched off: `not_found` with `featureOff`, on both surfaces.

| Surface | The cart is gone | Why |
|---|---|---|
| `/mcp` | `not_found`: create another with `create_cart`. `update_cart_item` and `remove_cart_item` keep their own hint, to fetch the cart with `get_cart` | The agent owns its cart id |
| The chat | `cart_unreachable`: nothing changed, tell the shopper to reload the page | It is the shopper's own cart, which one that the model created would never replace |

- When a checkout write fails after another one landed, add that to the cause's hint (`withHint`).

## UCP refusals

**UCP answers a refusal with a result, never with a tool error.** `refusalOf` turns it into the spec's messages
for all five checkout tools ([ucp.md](ucp.md)). Each is logged and counted by its code like a tool error
(`mcptool.Refusal`). The codes name the same state as ACP's.

| Code | Meaning |
|---|---|
| `invalid` | Arguments that the schema cannot refuse (`invalidInput`) |
| `not_found` | No session is stored for the checkout (`errCheckoutGone`) |
| `out_of_stock`, `item_unavailable`, `quantity_too_large` | A line the store refused. `item_unavailable` is a product it does not sell or does not have |
| `cart_line_limit` | More different products than a cart may hold |
| `conflict` | Another request holds the checkout (`errCheckoutBusy`: send again shortly), or its completion may still run (`errCompletionInFlight`: read it, never complete again) |
| `checkout_closed` | Canceled, or its order is placed (`closedTo`). For good. UCP defines no code for it |
| `missing` | Not ready to complete, or no payment method |
| `unsupported` | The delivery or this surface cannot take the payment method |
| `total_changed`, `cart_changed` | Changed since the checkout was shown. The refusal shows it as it is now |
| `legal_document_changed` | Present the links of the refusal's checkout again |
| `legal_document_unavailable` | The store has no text in the checkout's language. No retry corrects it |
| `order_placed` | The order exists, but its checkout was not saved or not rendered |
| `order_outcome_unknown` | The store has not confirmed the order. Send the same call again, its key included, after the wait |
| `payment_link_failed` | The order exists without its payment link |

Each hint of the last three says not to start another checkout.

What stays a tool error there: `unavailable`, `throttled`, `unauthorized`, and what is refused before the
platform is negotiated (`invalid`).

## Protocol errors

Only the spec's own protocol errors are a `*jsonrpc.Error`:

| Code | When |
|---|---|
| -32000 `idempotency_conflict` | A key used again with other arguments (`errKeyReused`) |
| -32001 | A platform's profile cannot be fetched, validated or matched in version (`mcpsrv.negotiate`) |
| -32000 with `retry_after` | The discovery budget is spent (`ucp.DiscoveryRetryAfter`) |

Signature errors on `/mcp` are answered before the MCP handler ([ucp-signatures.md](ucp-signatures.md)).

## Pickup points

- `find_pickup_points` reads Django's 400 from the BOX NOW search as "no locker found", because Django answers
  every refusal of BOX NOW with it.
- Each point carries its `destinationId` (`ucp.PickupLocation.DestinationID`), which a UCP checkout takes as
  `selected_destination_id`. It names the point's country, so a locker without one is left out.
