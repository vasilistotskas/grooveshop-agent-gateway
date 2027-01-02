# Shopper probes: smoke, MCP, UCP, and ACP

Hands-on probes for the public shopper surfaces: discovery, feeds, MCP commerce and account tools, UCP checkout and webhooks, and ACP checkout. Source `scripts/agent-lib.sh` and set `GW`, `STORE`, and `UCP_PROFILE` first ([setup.md](setup.md)).

## Smoke check

**Label:** Smoke (production-safe). **Time:** about 1 minute. **Question:** do all public agent surfaces still answer and agree with each other after a deploy?

Checks discovery documents, feeds, ACP auth refusal, MCP `initialize` and `tools/list`, ARD capabilities vs `tools/list`, OAuth metadata and JWKS, `/mcp/admin` gating, and that a store with its catalogue off stays off.

From the repository root:

```bash
bash scripts/agent-smoke.sh production   # or staging
```

- **Right answer:** `SMOKE PASSED`, exit 0.
- **Wrong answer:** any `FAIL` line names the exact check that broke (status code, missing tool, ARD/tools drift, missing JWKS key, or `/mcp/admin` mismatch).
- **Expected store differences:** a store with loyalty enabled serves one extra tool (`my_loyalty_points`). A store with its catalogue and cart off serves only `get_order`, `get_store_policies`, `track_order` (plus `my_orders` if customer accounts are on) and returns 404 on UCP, ACP, and feeds.

### Official client checks (production-safe)

```bash
# MCP Inspector
npx -y @modelcontextprotocol/inspector --cli https://webside.gr/mcp --transport http --method tools/list

# UCP profile schema validation (cargo install ucp-schema)
curl -s https://webside.gr/.well-known/ucp > profile.json
ucp-schema validate profile.json \
  --schema internal/ucp/spec/2026-08-25/profile.json \
  --def business_schema --response --op read --json
```

- **Right answer:** Inspector lists the store's tools without error, and `ucp-schema validate` outputs `{"valid":true}`. Every `spec` and `schema` URL in the profile returns 200.
- **Wrong answer:** schema validation errors mean the gateway's UCP profile drifted from the vendored `2026-08-25` schema.
- **Tool quirk:** `ucp-schema compose` accepts one root capability at a time; running it on the whole profile fails with `multiple root capabilities found`, which is a CLI limitation, not a gateway defect.

## MCP probes

### M1. Browse and fill a cart

**Label:** Staging. **Question:** can a guest agent browse products, build a cart, inspect delivery/payment options, and produce a storefront `/cart/claim` link?

```bash runbook
tool search_products '{"query":"θήκη","limit":3}' | j 't.products.map(p=>[p.id,p.name,p.effectivePrice].join(" | ")).join("\n")'
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
tool get_product "{\"productId\":$PID}" | j 'JSON.stringify({name:t.name,price:t.effectivePrice,stock:t.stock})'
CART=$(tool create_cart | j 't.cartId')
tool add_to_cart "{\"cartId\":\"$CART\",\"productId\":$PID,\"quantity\":2}" | j 'JSON.stringify({total:t.total,items:t.items.length})'
tool get_shipping_options "{\"countryCode\":\"GR\",\"cartId\":\"$CART\"}" | j 'JSON.stringify(t.options)'
tool get_payment_methods | j 'JSON.stringify(t.methods.map(m=>m.providerCode))'
tool get_checkout_link "{\"cartId\":\"$CART\"}" | j 't.url'
```

- **Right answer:** products with VAT-inclusive prices, a cart total with 1 line item, delivery options, payment provider codes, and a `/cart/claim?uuid=` URL.
- **Wrong answer:** empty search results mean broken search or mangled Greek encoding (check `scripts/agent-lib.sh` stdin usage); a 404 or missing link means tenant resolution or storefront link building failed.

### M2. Link an account and read `my_*`

**Label:** Staging. **Question:** can a client with no token complete OAuth + DCR + PKCE and read a shopper's `my_orders`, `my_loyalty_points`, and `my_favourites`?

Flow: anonymous `my_orders` returns 401 with `WWW-Authenticate` (`resource_metadata` + scopes) → client reads metadata → Dynamic Client Registration (DCR) → shopper signs in and approves consent → client redeems PKCE code → retries `my_*`.

With Claude Code:

```bash
claude mcp add --transport http grooveshop-demo https://demo-staging.grooveshop.space/mcp
```

Ask Claude Code for your orders, run `/mcp` to authenticate, complete staging basic auth + demo account sign-in + consent in the browser, then ask again. Clean up with `claude mcp remove grooveshop-demo`.

With MCP Inspector (from a terminal that can open a browser):

```bash
npx -y @modelcontextprotocol/inspector --cli https://demo-staging.grooveshop.space/mcp --transport http --method tools/call --tool-name my_orders
```

- **Right answer:** `my_orders`, `my_loyalty_points`, and `my_favourites` return the signed-in shopper's data.
- **Wrong answer:**
  - `unknown tool` (`-32602`) with no 401 challenge: the store has `features.customerAccounts` turned off (bearers sent anyway are ignored).
  - `404` on a call carrying a bearer right after turning customer accounts off: a pod's tenant cache (up to ~2 × `TENANT_CACHE_TTL`) still thinks accounts are on while Django returns 404; anonymous calls are unaffected.
  - `401` on `/identity/o/authorize` on staging: expected until you pass staging basic auth in the browser.
- **Automated coverage:** `internal/realstack/signin_test.go` (`TestRealSignInLinksAnAccount`, `TestAuthorizeRefusesAResourceThatIsNotTheStore`).

### M3. Discovery documents

**Label:** Smoke. Covered by the [smoke check](#smoke-check): `/mcp/server-card`, `/.well-known/ard.json`, and `/.well-known/ai-catalog.json` return 200, and ARD capabilities match `tools/list` exactly.

### M4. A real agent shops by itself

**Label:** Staging. **Question:** can an unscripted AI agent discover and use the MCP tools without errors? Leaves one guest cart and places no order.

Save as `mcp.json`:

```json
{"mcpServers":{"grooveshop":{"type":"http","url":"https://demo-staging.grooveshop.space/mcp"}}}
```

```bash
T=mcp__grooveshop__search_products,mcp__grooveshop__get_product,mcp__grooveshop__create_cart,mcp__grooveshop__add_to_cart,mcp__grooveshop__get_cart,mcp__grooveshop__get_shipping_options,mcp__grooveshop__get_checkout_link
claude -p "Find a USB-C cable at this store, tell me its price with VAT, put one in a cart, tell me the delivery options to Greece, and give me the link to finish checkout. Do not place an order." \
  --mcp-config mcp.json --strict-mcp-config --allowedTools "$T" --model haiku --no-session-persistence
```

- **Right answer:** returns a product, its VAT-inclusive price, delivery options to Greece, and a working `/cart/claim` URL, with no tool errors.
- **Wrong answer:** repeated tool errors indicate unclear tool schemas or descriptions.

## UCP probes

UCP runs over `/mcp` using the five canonical checkout tools plus `get_order`, each carrying `meta.ucp-agent.profile`.

`get_order` requires an RFC 9421 signature from the platform whose signed `create_checkout` placed the order, and a signed checkout answers only its signer. Set `UCP_SIGNING_KEY` and a matching `UCP_PROFILE` ([setup.md](setup.md#signed-platform-setup-required-for-u1-get_order-and-u5)) before running U1 or U5.

### U1. Buy with cash on delivery

**Label:** Staging. **Question:** does UCP checkout progress from creation to a placed cash-on-delivery order and read back matching totals?

```bash runbook
BUYER='{"first_name":"Runbook","last_name":"Buyer","email":"runbook+ucp@example.com","phone_number":"+306912345678"}'
FUL='{"methods":[{"type":"shipping","line_item_ids":[],"destinations":[{"street_address":"Πανεπιστημίου 12","extended_address":"2ος όροφος","address_locality":"Αθήνα","postal_code":"10431","address_country":"GR","address_region":"GR-I"}],"groups":[{"id":"parcel","selected_option_id":"flat_rate"}]}]}'
COD='{"instruments":[{"handler_id":"grooveshop_payments","type":"cash_on_delivery","selected":true}]}'
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')

LINES="[{\"item\":{\"id\":\"$PID\"},\"quantity\":1}]"

R=$(tool create_checkout "{\"meta\":$(ucp_meta),\"checkout\":{\"line_items\":$LINES}}")
ID=$(j 't.id' <<<"$R"); j 't.status' <<<"$R"
tool update_checkout "{\"meta\":$(ucp_meta),\"id\":\"$ID\",\"checkout\":{\"line_items\":$LINES,\"buyer\":$BUYER,\"fulfillment\":$FUL,\"payment\":$COD}}" | j 't.status'
KEY=$(uuid)
R=$(tool complete_checkout "{\"meta\":$(ucp_meta "$KEY"),\"id\":\"$ID\",\"checkout\":{\"payment\":$COD}}")
ORDER=$(j 't.order.id' <<<"$R"); j 't.status+" "+t.order.label' <<<"$R"
tool get_order "{\"meta\":$(ucp_meta),\"id\":\"$ORDER\"}" | j 'JSON.stringify({id:t.id,checkout_id:t.checkout_id,totals:t.totals.map(x=>x.type+"="+x.amount)})'
tool track_order "{\"orderUuid\":\"$ORDER\"}" | j 't.status'
```

- **Right answer:** `incomplete`, `ready_for_complete`, `completed` with an order label, `get_order` with identical totals (`subtotal`, `fulfillment`, `fee`, `total`), and `PENDING` from `track_order`. Replaying `complete_checkout` with the same `$KEY` returns the same order.
- **Wrong answer:**
  - `signature_missing` at `get_order`: `UCP_SIGNING_KEY` was not set.
  - `incomplete` after `update_checkout`: check `messages` — omitting `address_region` lists valid region codes; omitting `fulfillment` clears delivery because `update_checkout` is a full replacement (payment selection is kept if omitted).
  - `street_number_missing` (or `street_number_is_postcode`) at `$.fulfillment.methods[0].destinations[0].street_address`: Django could not split the house number from `street_address` (put floor/flat in `extended_address`).
  - `pickup_point_unknown` at `$.fulfillment.methods[1].selected_destination_id`: the pickup point ID is not in the store's catalogue. For pickup, use `type: "pickup"` with `line_item_ids` and a `selected_destination_id` from the listed ACS points or `find_pickup_points` (e.g. `boxnow:GR:25`), with no shipping address.
  - `payment_method_changed` or `payment_fee_added`: `complete_checkout` never places an order at an unshown total. Select the method via `update_checkout` first, then complete with a new idempotency key (the old key keeps the refusal).
- **Automated coverage:** `internal/realstack/order_create_test.go` covers ACS Smartpoint COD pickup, BOX NOW online pickup, missing house number refusal, and mid-checkout `cart_changed` refusal.

### U2. Hosted payment hands off to the buyer

**Label:** Staging. **Question:** does an online payment method hand off to Viva's hosted checkout page instead of attempting agent payment? Never open the returned link so no payment is made.

```bash
VIVA="<the viva_wallet id from get_payment_methods>"
BUYER='{"first_name":"Runbook","last_name":"Buyer","email":"runbook+ucp@example.com","phone_number":"+306912345678"}'
FUL='{"methods":[{"type":"shipping","line_item_ids":[],"destinations":[{"street_address":"Πανεπιστημίου 12","extended_address":"2ος όροφος","address_locality":"Αθήνα","postal_code":"10431","address_country":"GR","address_region":"GR-I"}],"groups":[{"id":"parcel","selected_option_id":"flat_rate"}]}]}'
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
R=$(tool create_checkout "{\"meta\":$(ucp_meta),\"checkout\":{\"line_items\":[{\"item\":{\"id\":\"$PID\"},\"quantity\":1}],\"buyer\":$BUYER,\"fulfillment\":$FUL,\"pay_way_id\":$VIVA}}")
ID=$(j 't.id' <<<"$R")
tool complete_checkout "{\"meta\":$(ucp_meta "$(uuid)"),\"id\":\"$ID\",\"checkout\":{\"payment\":{}}}" | j 'JSON.stringify({status:t.status,continue_url:t.continue_url,messages:(t.messages||[]).map(m=>m.code)})'
```

- **Right answer:** `requires_escalation`, `continue_url` on Viva's **demo** host (`demo.vivapayments.com`), message `payment_required` with severity `requires_buyer_input` stating when the link expires, and `expires_at` matching `paymentDecidedBy`. Passing `"payment":{}` uses the `pay_way_id` stored on the checkout.
- **Wrong answer:** a `continue_url` on Viva's production host means staging has live credentials (stop immediately); `payment_link_failed` means Viva rejected session creation (check gateway/Django logs).

### U3. Signed order webhook

**Label:** Local. **Question:** are order events delivered from Django's outbox with a valid RFC 9421 ES256 signature and `Content-Digest`? Staging has no public sink to receive webhooks.

1. Serve a platform profile whose `dev.ucp.shopping.order` capability sets `config.webhook_url` to a local HTTP sink on Django's Docker network.
2. Place an order as in U1.
3. Deliver due outbox rows from `manage.py shell`:

```python
from django_tenants.utils import schema_context
from agent.outbox import deliver_due

with schema_context("demo"):
    print(deliver_due())  # {'delivered': 1}
```

- **Right answer:** the sink receives the order payload with:
  - `Content-Digest` matching the SHA-256 of the raw body;
  - `Signature` / `Signature-Input` verifying as ES256 against the matching `kid` JWK in `/.well-known/ucp`;
  - `Webhook-Id` equal to the outbox row ID and `Webhook-Timestamp` equal to `occurred_at`;
  - returning `503` once leaves the row `pending`, and the retry sends the same `Webhook-Id` and `Webhook-Timestamp`.
- **Wrong answer:** signature verification failure means a signing key mismatch or body mutation; `{'delivered': 0}` means the outbox row was not created or is not yet due.

### U4. Cancel

**Label:** Staging. **Question:** does `cancel_checkout` cancel an open UCP checkout?

```bash runbook
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
R=$(tool create_checkout "{\"meta\":$(ucp_meta),\"checkout\":{\"line_items\":[{\"item\":{\"id\":\"$PID\"},\"quantity\":1}]}}")
tool cancel_checkout "{\"meta\":$(ucp_meta "$(uuid)"),\"id\":\"$(j 't.id' <<<"$R")\"}" | j 't.status'
```

- **Right answer:** `canceled`.
- **Wrong answer:** `checkout_closed` means the checkout was already canceled; `conflict` means an order is in progress or placed.

### U5. A signed request through the edge

**Label:** Staging. **Question:** do Cloudflare and Traefik forward `Host`, path, `Content-Type`, and body bytes unchanged so RFC 9421 signatures verify?

Set up a signing platform ([setup.md](setup.md#signed-platform-setup-required-for-u1-get_order-and-u5)), then run:

```bash
. scripts/agent-lib.sh
export GW=https://demo-staging.grooveshop.space STORE=demo-staging.grooveshop.space
export UCP_SIGNING_KEY="<the key file keygen wrote>" UCP_PROFILE="<the raw URL of the published profile>"
UNKNOWN=00000000-0000-4000-8000-000000000000
tool get_order "{\"meta\":$(ucp_meta),\"id\":\"$UNKNOWN\"}" | j 't.messages[0].code'
UCP_SIGNING_KEY= tool get_order "{\"meta\":$(ucp_meta),\"id\":\"$UNKNOWN\"}"
```

- **Right answer:** the signed call prints `not_found` (signature verified, order not owned by this platform); the unsigned call returns HTTP 401 with JSON-RPC error `signature_missing`.
- **Wrong answer:** `signature_invalid` or `digest_mismatch` on the signed call means Cloudflare or Traefik altered a signed header or the body. Gateway logs do not record which component differed, so compare the sent request against what the pod received.

## ACP probes

ACP requires the tenant's `acp_bearer_token`, an `API-Version` header on every call (sent by the `acp` helper; missing returns 400 `missing_api_version`), and an `Idempotency-Key` on every POST. Without the token, every call returns 401.

```bash
export ACP_TOKEN="<the demo tenant's acp_bearer_token>"
```

### A1. Buy with cash on delivery

**Label:** Staging (requires the demo tenant's token). **Question:** can an ACP platform create a session, set buyer/address and fulfillment, complete with cash on delivery, and read the order back?

```bash runbook
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
R=$(acp POST /checkout_sessions "{\"line_items\":[{\"id\":\"$PID\",\"quantity\":1}],\"currency\":\"EUR\",\"capabilities\":{}}" "$(uuid)")
tail -1 <<<"$R"
ID=$(sed '$d' <<<"$R" | node -e 'let s="";process.stdin.on("data",c=>s+=c).on("end",()=>console.log(JSON.parse(s).id))')
LINE=$(sed '$d' <<<"$R" | node -e 'let s="";process.stdin.on("data",c=>s+=c).on("end",()=>console.log(JSON.parse(s).line_items[0].id))')

ADDR='{"name":"Runbook Buyer","line_one":"Πανεπιστημίου 12","city":"Αθήνα","state":"Αττική","country":"GR","postal_code":"10431"}'
acp POST "/checkout_sessions/$ID" "{\"buyer\":{\"first_name\":\"Runbook\",\"last_name\":\"Buyer\",\"email\":\"runbook+acp@example.com\",\"phone_number\":\"+306912345678\"},\"fulfillment_details\":{\"name\":\"Runbook Buyer\",\"address\":$ADDR}}" "$(uuid)" | tail -1

acp POST "/checkout_sessions/$ID" "{\"selected_fulfillment_options\":[{\"type\":\"shipping\",\"option_id\":\"flat_rate:home_delivery\",\"item_ids\":[\"$LINE\"]}]}" "$(uuid)" | tail -1
acp POST "/checkout_sessions/$ID/complete" '{"payment_data":{}}' "$(uuid)" | tail -1
acp GET "/checkout_sessions/$ID" | sed '$d' | node -e 'let s="";process.stdin.on("data",c=>s+=c).on("end",()=>{const d=JSON.parse(s);console.log(d.status,d.order?.id,d.continue_url)})'
```

- **Right answer:** `HTTP 201`, `HTTP 200`, `HTTP 200`, `HTTP 200`, then `completed`, an order ID, and a `continue_url` on `/checkout/success/`. Region names in `state` match regardless of case or Greek accents.
- **Wrong answer:** `401` means `ACP_TOKEN` is missing or wrong; `400 missing_api_version` means `API-Version` was omitted; `400 invalid` at `$.currency` means the store uses a different currency.

### A2. Cancel

**Label:** Staging. **Question:** does ACP cancel an open session and reject a second cancel?

Run `acp POST "/checkout_sessions/$ID/cancel" '' "$(uuid)"` against an open session ID from create.

- **Right answer:** `200` with status `canceled`, and `405` on a second cancel with a new key.
- **Wrong answer:** `405` on the first cancel means the session already placed or completed an order.
