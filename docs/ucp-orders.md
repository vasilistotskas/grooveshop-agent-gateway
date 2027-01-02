# UCP orders: `get_order` and order webhooks

How a platform reads the orders it placed, and how the store tells it that one changed. Read it before you
change `get_order`, the order link, or `POST /internal/events/order-status`.

How signatures and keys work is in `.claude/rules/ucp-signatures.md`. What an event does to the checkout is in
[checkout-completion.md](checkout-completion.md#order-events).

| File | Holds |
|---|---|
| `internal/mcpsrv/order.go` | `get_order`, `track_order` |
| `internal/ucp/order.go` | The order as the spec has it |
| `internal/server/internalapi.go` | The route Django's outbox calls |
| `internal/ucp/webhook.go` | One signed post to the platform |

## The order link

`ag:{schema}:orderlink:{uuid}` ties an order to what outlives its checkout: the checkout's id, the storefront
domain, the platform's webhook URL and the platform that signed the checkout's creation.

- It is kept a year. A session lives half an hour, or a day once an order may exist, while the store keeps
  sending shipment and delivery events.
- `get_order` and the webhooks go through it, never through the session.

## `get_order`

It serves an order to the platform that placed it, which the spec calls "orders originated by the platform".

1. The request must be signed.
2. Read the order's link. One that names another platform, or none, ends here, without asking Django.
3. Read the order from Django with the gateway's own credential (`django.Client.PlacedOrder`). So it works for
   as long as the link is kept, longer than a guest's own access to the order.

- An order of another platform, an order without a platform and an id that names no order all get the same
  bytes: the spec's `not_found` (`ucp.OrderNotFound`).
- Take the required `checkout_id` from the link. Never make one up.
- `order.fulfillment` stays `{}`. An expectation needs the destination, which the gateway does not decode
  because it is personal data. An event needs a shipment time that Django does not give.

## Order webhooks

**Django's outbox keeps each event, and the gateway keeps none.** The outbox calls
`POST /internal/events/order-status`, and the gateway does the following within that call:

1. Update the checkout (`Flow.ApplyOrderEvent`).
2. Render the whole UCP order as Django reports it now.
3. Sign it and post it to the platform once (`ucp.Webhooks.Send`).
4. Answer Django with the outcome.

It all happens within `orderEventBudget` (25 s), under the 30 s for which the outbox waits. Past that the outbox
takes the gateway for unreachable and stops its sweep of the store.

### What the platform receives

- The signature is RFC 9421 with the store's ES256 key, and `UCP-Agent` names the store's profile.
- `Webhook-Id` is the event's id, and `Webhook-Timestamp` the time it happened. Both are the same on every
  attempt, as UCP requires.
- The signature's `created` is the attempt's. A platform that judges freshness must read that. One that
  refuses an old `Webhook-Timestamp` departs from UCP, and its 4xx ends the event for good.
- The signature covers `webhook-id` and `webhook-timestamp` besides UCP's REST components
  (`signedComponents`), which later versions of UCP require.
- Delivery dials only public addresses and never follows a redirect.
- An error names only the host, never the URL, because a platform may carry a token in its query.

### What the gateway answers Django

| Status | Meaning | Cases |
|---|---|---|
| 204 | Settled | Delivered. Or there is nothing to deliver: the checkout named no webhook, or the link is lost (see below) |
| 503 | Try again later | Redis, Django or the store's key failed. The store does not resolve, for example while suspended. The post got no answer. The platform answered 408, 429 or 5xx, whose `Retry-After` is passed on. Another request stored the checkout meanwhile (`ErrSessionChanged`), which asks for the outbox's shortest wait |
| 422 | Failed for good | Any other answer of the platform, a redirect included. A target that is not a public address. A store domain that is another store's. An order that Django no longer serves |
| 400 | A bad event | The body lacks its store, its order, an event id that is a UUID, or an RFC 3339 time |

A key that cannot be read is 503, never final.

### An order without a link

Django sends an order's first event as it commits, before the completion has written the link. So the gateway
answers 503 with `Retry-After` until `checkout.CompletionBudget` has passed since the event. After that it is
204 with a warn line: the link is lost, or was never written for an order whose creation Django did not
answer.

### Retries and order

- Retries, their waits and their order belong to the outbox. An order's events go out in the order they
  happened, one at a time for each store.
- So a platform that does not answer holds up only its own store's retries, each by up to `postTimeout`.
  Nothing caps one platform's share within a store.
- `gateway_order_webhooks_total{outcome}` counts `delivered` and the gateway's own `failed` (its 422s). Django
  counts an event that the outbox gives up on.
