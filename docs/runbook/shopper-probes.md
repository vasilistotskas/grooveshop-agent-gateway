# Shopper probes: smoke, MCP, UCP and ACP

Probes of everything a shopper's agent uses: discovery, feeds, the shop tools, linked accounts, and checkout over UCP
and ACP. Each says what it proves, what you must see, and what a wrong answer means.

Except for the smoke check, set up your shell first ([setup.md](setup.md)). The labels say where a probe may run
([index](../agent-protocols-runbook.md#where-a-probe-may-run)).

## Smoke check

**Label:** Smoke. **Takes:** a minute. **Proves:** after a production change, every agent surface still answers and
agrees with the others.

From the repository's root:

```bash
bash scripts/agent-smoke.sh production   # or staging
```

It checks the discovery documents, the feeds, ACP's refusal without a token, MCP `initialize` and `tools/list`,
that the advertised tools are the listed ones, the OAuth documents and their key, `/mcp/admin`, and that a store
with its catalogue off stays off.

- **Right:** `SMOKE PASSED`, exit 0.
- **Wrong:** each `FAIL` line names the check that broke.

Stores differ on purpose. One with loyalty on lists one tool more. One with its cart and catalogue off lists only
`get_order`, `get_store_policies` and `track_order`, with `my_orders` while its customer accounts are on, and
answers 404 on UCP, ACP and the feeds.

### With the official tools

These are safe on production too:

```bash
# MCP Inspector
npx -y @modelcontextprotocol/inspector --cli https://webside.gr/mcp --transport http --method tools/list

# UCP profile schema validation (cargo install ucp-schema)
curl -s https://webside.gr/.well-known/ucp > profile.json
ucp-schema validate profile.json \
  --schema internal/ucp/spec/2026-08-25/profile.json \
  --def business_schema --response --op read --json
```

- **Right:** Inspector lists the store's tools, and `ucp-schema` prints `{"valid":true}`. Every `spec` and
  `schema` URL in the profile answers 200.
- **Wrong:** a schema error means that the store's profile no longer fits the vendored spec.
- `ucp-schema compose` takes one root capability at a time. On a whole profile it stops with "multiple root
  capabilities found". That is the tool, not a fault of the gateway.

## MCP

### M1. Browse and fill a cart

**Label:** Staging. **Proves:** an agent can shop as a guest, up to the store's own checkout page.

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

- **Right:** products with prices that include VAT, a cart with a total, delivery options, payment methods, and a
  `/cart/claim?uuid=` link.
- **Wrong:** no search results mean that search is down, or that the Greek word was mangled on its way.

### M2. Link an account and read `my_*`

**Label:** Staging. **Proves:** a client that starts without a token can link a shopper's account and read their
orders.

1. An anonymous `my_orders` is a 401 with a challenge.
2. The client reads the store's metadata and registers itself.
3. The shopper signs in and approves.
4. The client redeems the code with PKCE and calls again.

In Claude Code:

```bash
claude mcp add --transport http grooveshop-demo https://demo-staging.grooveshop.space/mcp
```

Ask for your orders, then use `/mcp` to sign in. In the browser answer the staging basic auth, sign in with a demo
account and approve. Ask again. Remove it afterwards with `claude mcp remove grooveshop-demo`.

With MCP Inspector, from a terminal that can open a browser:

```bash
npx -y @modelcontextprotocol/inspector --cli https://demo-staging.grooveshop.space/mcp --transport http --method tools/call --tool-name my_orders
```

- **Right:** `my_orders`, `my_loyalty_points` and `my_favourites` return that shopper's data.
- **`unknown tool` (-32602), without a challenge:** the store has customer accounts off. A bearer that the client
  still sends is ignored.
- **404 with a bearer, 200 without:** accounts were switched off minutes ago, and this pod's copy of the store
  still says on. It ends within two `TENANT_CACHE_TTL`s.
- **401 at `/identity/o/authorize`:** expected on staging until you answer the basic auth.

An automated session may not put the staging password in a file, so a person signs in. The real-stack test
(`internal/realstack/signin_test.go`) runs the whole flow, and the refusal of a token made for another resource.

### M3. Discovery documents

**Label:** Smoke. The [smoke check](#smoke-check) covers it: `/mcp/server-card`, `/.well-known/ard.json` and
`/.well-known/ai-catalog.json` answer 200, and their capabilities are exactly the listed tools.

### M4. A real agent shops by itself

**Label:** Staging. **Proves:** a real agent finds its way through the tools without a script. It leaves one guest
cart and places no order.

Save as `mcp.json`:

```json
{"mcpServers":{"grooveshop":{"type":"http","url":"https://demo-staging.grooveshop.space/mcp"}}}
```

```bash
T=mcp__grooveshop__search_products,mcp__grooveshop__get_product,mcp__grooveshop__create_cart,mcp__grooveshop__add_to_cart,mcp__grooveshop__get_cart,mcp__grooveshop__get_shipping_options,mcp__grooveshop__get_checkout_link
claude -p "Find a USB-C cable at this store, tell me its price with VAT, put one in a cart, tell me the delivery options to Greece, and give me the link to finish checkout. Do not place an order." \
  --mcp-config mcp.json --strict-mcp-config --allowedTools "$T" --model haiku --no-session-persistence
```

- **Right:** a product, its price, delivery options and a `/cart/claim` link, without tool errors.
- **Wrong:** repeated tool errors mean that a tool's schema or description does not say enough.

## UCP

UCP runs over `/mcp`: the five checkout tools and `get_order`, each with `meta.ucp-agent.profile`.

`get_order` serves only a signed request, by the platform whose signed `create_checkout` placed the order. So run
U1 and U5 signed ([setup](setup.md#with-a-signature)).

### U1. Buy with cash on delivery

**Label:** Staging. **Proves:** a checkout goes from nothing to a placed order, which reads back with the same
totals.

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

- **Right:** `incomplete`, `ready_for_complete`, `completed` with an order, the same totals from `get_order`, and
  `PENDING`. The same complete with the same key returns the same order.
- **It stops at `get_order` with `signature_missing`:** the calls were not signed.

When the update stays `incomplete`, its `messages` say why:

| Message | Cause |
|---|---|
| `missing` at `address_region`, with a list of codes | The region was left out, or is not one of the country's |
| `missing` at the destination | `fulfillment` was left out. An update replaces the whole checkout, except the payment method |
| `street_number_missing`, `street_number_is_postcode` | Django could not split the street line. Write the number after the street, and a floor in `extended_address` |
| `pickup_point_unknown` | The store's catalogue does not hold the point |
| `payment_method_changed`, `payment_fee_added` | The complete named a method that changes the total. Select it with `update_checkout`, then complete with a **new** key |

To pick up at a point instead, choose the `pickup` method: its `line_item_ids` name the lines, and its
`selected_destination_id` is a point it lists or a `destinationId` from `find_pickup_points`, such as
`boxnow:GR:25`. Send no address.

`internal/realstack/order_create_test.go` covers a pickup at an ACS point and at a BOX NOW locker, a street without
a number, and a cart changed after it was shown.

### U2. Hosted payment hands off to the buyer

**Label:** Staging. **Proves:** an online payment is handed to the buyer on Viva's page. **Never open the link,** so
that no payment is made.

```bash
VIVA="<the viva_wallet id from get_payment_methods>"
BUYER='{"first_name":"Runbook","last_name":"Buyer","email":"runbook+ucp@example.com","phone_number":"+306912345678"}'
FUL='{"methods":[{"type":"shipping","line_item_ids":[],"destinations":[{"street_address":"Πανεπιστημίου 12","extended_address":"2ος όροφος","address_locality":"Αθήνα","postal_code":"10431","address_country":"GR","address_region":"GR-I"}],"groups":[{"id":"parcel","selected_option_id":"flat_rate"}]}]}'
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
R=$(tool create_checkout "{\"meta\":$(ucp_meta),\"checkout\":{\"line_items\":[{\"item\":{\"id\":\"$PID\"},\"quantity\":1}],\"buyer\":$BUYER,\"fulfillment\":$FUL,\"pay_way_id\":$VIVA}}")
ID=$(j 't.id' <<<"$R")
tool complete_checkout "{\"meta\":$(ucp_meta "$(uuid)"),\"id\":\"$ID\",\"checkout\":{\"payment\":{}}}" | j 'JSON.stringify({status:t.status,continue_url:t.continue_url,messages:(t.messages||[]).map(m=>m.code)})'
```

- **Right:** `requires_escalation`, a `continue_url` on Viva's **demo** host, the error `payment_required` that
  says until when the link can be paid, and `expires_at`, when the store will have decided the order. `"payment":{}`
  names no instrument, so the method that the checkout holds is used.
- **`continue_url` on Viva's live host:** staging has live credentials. Stop, and report it.
- **`payment_link_failed`:** Viva refused to open the page. Read the logs of the gateway and Django.

### U3. Signed order webhook

**Label:** Local. **Proves:** an order event reaches the platform, signed so that it can prove the sender. Staging has
no public address to receive one.

1. Serve a profile whose `dev.ucp.shopping.order` capability has `config.webhook_url` pointing at a small HTTP
   server on Django's network.
2. Place an order as in U1. Its event waits in Django's outbox.
3. Send what is due, in `manage.py shell`:

```python
from django_tenants.utils import schema_context
from agent.outbox import deliver_due

with schema_context("demo"):
    print(deliver_due())  # {'delivered': 1}
```

Check at the receiving end:

- `Content-Digest` is the SHA-256 of the raw body.
- The signature, rebuilt from `Signature-Input`, verifies as ES256 with the key of the same `kid` in the store's
  `/.well-known/ucp`.
- `Webhook-Id` is the id of the outbox row, and `Webhook-Timestamp` its `occurred_at`.
- The body is the whole order.
- Answer 503 once: the row stays `pending`, and the next attempt carries the same two headers.

**Wrong:** `{'delivered': 0}` means that no event was written, or that none is due yet.

### U4. Cancel

**Label:** Staging. **Proves:** an open checkout can be canceled.

```bash runbook
PID=$(tool search_products '{"query":"θήκη","limit":1}' | j 't.products[0].id')
R=$(tool create_checkout "{\"meta\":$(ucp_meta),\"checkout\":{\"line_items\":[{\"item\":{\"id\":\"$PID\"},\"quantity\":1}]}}")
tool cancel_checkout "{\"meta\":$(ucp_meta "$(uuid)"),\"id\":\"$(j 't.id' <<<"$R")\"}" | j 't.status'
```

- **Right:** `canceled`.
- **`checkout_closed`:** it was already canceled, or has placed its order.
- **`conflict`:** its order is being placed.

### U5. A signed request through the edge

**Label:** Staging. **Proves:** Cloudflare and Traefik pass a signed request on unchanged. A signature covers its
`Host`, path, `Content-Type` and body.

Set up a signing platform ([setup](setup.md#with-a-signature)), then:

```bash
. scripts/agent-lib.sh
export GW=https://demo-staging.grooveshop.space STORE=demo-staging.grooveshop.space
export UCP_SIGNING_KEY="<the key file keygen wrote>" UCP_PROFILE="<the raw URL of the published profile>"
UNKNOWN=00000000-0000-4000-8000-000000000000
tool get_order "{\"meta\":$(ucp_meta),\"id\":\"$UNKNOWN\"}" | j 't.messages[0].code'
UCP_SIGNING_KEY= tool get_order "{\"meta\":$(ucp_meta),\"id\":\"$UNKNOWN\"}"
```

- **Right:** the signed call prints `not_found`: the signature verified, and the order is not this platform's. The
  unsigned one prints the error `signature_missing`, which comes with HTTP 401.
- **`signature_invalid` or `digest_mismatch` on the signed call:** something on the way changed what was signed.
  The log does not say what, so compare the request as sent with what the pod received.

## ACP probes

ACP needs the store's `acp_bearer_token`. Without it every call is 401. The `acp` helper sends `API-Version`, and
every POST needs an `Idempotency-Key`, its last argument.

```bash
export ACP_TOKEN="<the demo tenant's acp_bearer_token>"
```

An automated session may not read that token from the database, so a person gives it.

### A1. Buy with cash on delivery

**Label:** Staging. **Proves:** a platform can create a session, fill it, complete it and read it back.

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

- **Right:** `HTTP 201`, three times `HTTP 200`, then `completed`, an order and a `continue_url` on
  `/checkout/success/`. The region in `state` matches in capitals and without its accent.
- **401:** the token is missing or wrong.
- **400 `invalid` at `$.currency`:** the store sells in another currency.

### A2. Cancel

**Label:** Staging. **Proves:** an open session can be canceled once.

Create a session as in A1, then run `acp POST "/checkout_sessions/$ID/cancel" '' "$(uuid)"` twice, each time with a
new key.

- **Right:** 200 with `canceled`, then 405.
- **405 at once:** the session had already placed its order.
