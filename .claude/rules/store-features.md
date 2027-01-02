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

This rule applies when gating tools or surfaces on store features, or when reading store-specific facts from Django.

## Store feature gates

A store feature switched off in Django must be off on every surface. Django folds each plan flag and store setting into one boolean under `features` on `tenant/resolve` (`TenantConfig.Features`); read nothing else.

| Feature flag | Surfaces and tools gated |
|---|---|
| `catalogue` | Catalog MCP tools; product feeds (`ProductFeedsOn`) |
| `cart` (Django folds `catalogue` into it) | Cart, shipping, payment-method, checkout-link, and 5 canonical UCP checkout tools; UCP profile and `/acp/*` (`CheckoutOn`) |
| `catalogue` + `productReviews` | `get_product_reviews`; when off, catalog tools also omit ratings and review counts (Django ratings use a 1–10 scale) |
| `catalogue` + `productAlerts` | `subscribe_product_alert` |
| `catalogue` + `favourites` | `my_favourites` |
| `loyalty` | `my_loyalty_points` |
| `customerAccounts` | Every `account` tool, including `my_orders` (Django also folds it into reviews, favourites, and loyalty) |
| `promotions` | Chat coupon tools; when off, `checkout.ApplyDiscountCodes` refuses every code as `discount_code_invalid` and clears old cart coupons best-effort, ACP omits the discount extension, and UCP omits `dev.ucp.shopping.discount` (`ucp.BusinessCapabilities`) so UCP codes are ignored |

- Order lookup tools (other than `my_orders`) and `get_store_policies` stay open regardless of feature flags, because return terms still bind placed orders.
- Register feature-gated MCP tools with `onlyWith` in `internal/mcpsrv/server.go`. Per-store MCP servers (cached per feature set) neither list nor execute disabled tools, discovery omits them, and the chat bridge (built once with `EveryFeature`) filters through `mcpsrv.Offered`.
- Mark surface-specific tools on their definition (`tool.on`): `chatOnly` (coupon tools), `mcpOnly` (the six UCP tools requiring `meta`, and `create_cart`), and `account` (MCP-only linked-account tools).

## Store facts come from the store

Never hardcode store defaults when Django provides the fact:

- **`find_pickup_points`**: search only pickup carriers that the store's `/shipping/options` lists as `pickup_point` for the requested country, limited to supported networks (ACS, BOX NOW). Evaluate `FitsCart` only in chat (via the shopper's cart token); `/mcp` takes no cart so it excludes no carrier for cart size. If a store has no matching carrier, answer plainly rather than returning an error.
- **BOX NOW**: `lockers/nearest` requires city, street, and postal code. Call it only when all three are present; otherwise tell the model to ask for the missing fields.
- **`get_store_policies`**: read `RETURN_WINDOW_DAYS` and `RETURN_FEES` from `/settings/public` (`PUBLIC_SETTING_KEYS`). Omit `0` or `""` as unstated, and fail the call on missing or malformed values. Include `Links.ReturnPolicy` only while `/content-page/return-policy` returns a published page (a `404` means unpublished).
