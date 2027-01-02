---
paths:
  - "internal/mcpsrv/server.go"
  - "internal/mcpsrv/discovery.go"
  - "internal/mcpsrv/shipping.go"
  - "internal/mcpsrv/policies.go"
  - "internal/mcpsrv/account*.go"
  - "internal/django/tenant_config.go"
  - "internal/tenant/**"
  - "internal/chat/bridge.go"
  - "internal/checkout/discounts.go"
  - "internal/ucp/**"
  - "internal/acp/**"
  - "internal/feeds/**"
  - "internal/adminmcp/**"
---

# Store features and store facts

Read this before you gate a tool or a surface on a store's feature, or read a fact about a store.

## A feature that is off is off on every surface

Django folds the plan flag and the store's setting into one boolean under `features` on `tenant/resolve`
(`TenantConfig.Features`). Read nothing else.

| Feature | What needs it |
|---|---|
| `catalogue` | The catalog tools. The product feeds (`ProductFeedsOn`) |
| `cart`, into which Django folds `catalogue` | The cart, shipping, payment-method and checkout-link tools, and the five UCP checkout tools. The UCP profile and `/acp/*` (`CheckoutOn`) |
| `catalogue` and `productReviews` | `get_product_reviews`. Without it the catalog tools show no rating or review count either. Django's ratings are 1 to 10 |
| `catalogue` and `productAlerts` | `subscribe_product_alert` |
| `catalogue` and `favourites` | `my_favourites` |
| `loyalty` | `my_loyalty_points` |
| `customerAccounts` | Every account tool, `my_orders` included. Django folds it into reviews, favourites and loyalty too |
| `promotions` | The chat's coupon tools, and discount codes (below) |

The other order tools and `get_store_policies` stay open, because return terms bind orders already placed.

- Wrap a gated tool in `onlyWith` (`internal/mcpsrv/server.go`). The store's server, cached for each set of
  features, then neither lists nor serves it, and discovery does not advertise it.
- The chat shares one server built with `EveryFeature`, and filters through `mcpsrv.Offered`.

With `promotions` off:

- `checkout.ApplyDiscountCodes` refuses every code as `discount_code_invalid` without asking Django, whose 404
  would fail the whole request. It clears the cart's old coupon when it can.
- ACP sessions do not declare the discount extension.
- The UCP profile does not offer `dev.ucp.shopping.discount`, so a code sent there is ignored.

## Which surface serves a tool

The tool's definition says it (`tool.on`):

| Trait | Tools | Why |
|---|---|---|
| `chatOnly` | The coupon tools | |
| `mcpOnly` | The six UCP tools | Their input requires `meta`, which a model cannot supply |
| `mcpOnly` | `create_cart` | The chat works on the shopper's own cart |
| `account` | The tools of a linked account | They need a linked bearer, which only `/mcp` has |

## Facts come from the store

Never put a default of your own where Django has the fact.

**`find_pickup_points`**

- Search only the carriers that the store's `/shipping/options` list as `pickup_point` for the country, among
  ACS and BOX NOW.
- Judge the cart (`FitsCart`) only in the chat, through the shopper's cart token. The tool takes no cart, so on
  `/mcp` no carrier is left out for the cart's size.
- A store without such a carrier gets an answer that says so, not an error.
- BOX NOW needs a city, a street **and** a postal code. Call it only with all three, else tell the model to ask
  for the rest.

**`get_store_policies`**

- Read `RETURN_WINDOW_DAYS` and `RETURN_FEES` from `/settings/public`. `0` and an empty text mean "not stated",
  so leave them out. A missing or malformed value fails the call.
- Link `Links.ReturnPolicy` only while `/content-page/return-policy` is published. A 404 means it is not.
