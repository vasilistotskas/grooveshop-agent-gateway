# Agent protocols runbook

This runbook lists the hands-on probes and operational procedures for verifying MCP, UCP, ACP, and the store-admin connector (`/mcp/admin`) after a change in production or staging. Run the [smoke check](runbook/shopper-probes.md#smoke-check) after any production change.

Every block marked `bash runbook` is executed verbatim against a real Django by `internal/realstack` (`TestRunbookCommandsRunAsWritten`), which runs nightly, before every gateway release, and on pull requests that touch these files.

## Where each probe may run

| Label | Where it is safe |
|---|---|
| **Smoke** | Production, staging, or local. Read-only GET discovery/feeds and MCP `initialize` / `tools/list`. Creates no carts, orders, or forms. |
| **Staging** | Staging or local only. Never production. |
| **Local** | Local Docker stack only. Logs errors on purpose, which would block `promote.py production`. |

## Which probe answers which question

| Question | Label | Where to go |
|---|---|---|
| Do all public agent surfaces still answer and agree with each other? | Smoke | [Smoke check](runbook/shopper-probes.md#smoke-check) |
| How do I set up `scripts/agent-lib.sh`, a signed platform key, or local Docker? | — | [Setup](runbook/setup.md) |
| Can a guest agent browse, fill a cart, and get a `/cart/claim` link? | Staging | [M1. Browse and fill a cart](runbook/shopper-probes.md#m1-browse-and-fill-a-cart) |
| Can a client link a shopper account via OAuth + PKCE and call `my_*`? | Staging | [M2. Link an account and read `my_*`](runbook/shopper-probes.md#m2-link-an-account-and-read-my_) |
| Do `/mcp/server-card`, `ard.json`, and `ai-catalog.json` match `tools/list`? | Smoke | [M3. Discovery documents](runbook/shopper-probes.md#m3-discovery-documents) |
| Can a real AI agent shop unscripted? | Staging | [M4. A real agent shops by itself](runbook/shopper-probes.md#m4-a-real-agent-shops-by-itself) |
| Does UCP checkout place a cash-on-delivery order and read it back via `get_order`? | Staging | [U1. Buy with cash on delivery](runbook/shopper-probes.md#u1-buy-with-cash-on-delivery) |
| Does UCP online payment hand off to Viva via `requires_escalation`? | Staging | [U2. Hosted payment hands off to the buyer](runbook/shopper-probes.md#u2-hosted-payment-hands-off-to-the-buyer) |
| Do signed UCP order webhooks verify at the platform sink? | Local | [U3. Signed order webhook](runbook/shopper-probes.md#u3-signed-order-webhook) |
| Does UCP `cancel_checkout` cancel an open checkout? | Staging | [U4. Cancel](runbook/shopper-probes.md#u4-cancel) |
| Do Cloudflare and Traefik preserve RFC 9421 signed requests unchanged? | Staging | [U5. A signed request through the edge](runbook/shopper-probes.md#u5-a-signed-request-through-the-edge) |
| Does ACP checkout place a cash-on-delivery order and cancel cleanly? | Staging | [A1–A2. ACP probes](runbook/shopper-probes.md#acp-probes) |
| Is `/mcp/admin` gated cleanly when off and challenged properly when on? | Smoke | [S1. Store-admin smoke](runbook/staff-mcp-probes.md#s1-smoke) |
| Can staff connect an AI app, edit a page draft, use MCP Apps Keep/Undo, or approve a proposed change? | Staging | [S2–S5. Store-admin probes](runbook/staff-mcp-probes.md#s2-a-staff-member-connects-an-ai-app) |
| What should happen on bad tenants, stock loss, idempotency retries, cart locks, or mid-checkout edits? | Local | [Failure flows and expected behaviour](runbook/failure-and-edge-cases.md) |
| How do I deploy a release that bumps the checkout session key? | Ops | [Deploying a session-key move](runbook/operations.md#deploying-a-release-that-moves-the-checkout-session-key) |
| How do I inspect or clear a checkout stuck in `complete_in_progress`? | Ops | [A checkout stuck in progress](runbook/operations.md#a-checkout-stuck-in-progress) |
| How do I provision or rotate store webhook signing keys? | Ops | [The stores' signing keys](runbook/operations.md#the-stores-signing-keys) |
