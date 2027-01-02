# Agent protocols runbook

How to check by hand that MCP, UCP, ACP and the store-admin connector work, and how to operate the gateway. For a
person or an agent who has just deployed, or who follows up a report from a platform.

**After any production change, run the [smoke check](runbook/shopper-probes.md#smoke-check).** It takes a minute.

The blocks marked `bash runbook` are run as written against a real Django by `internal/realstack`
(`TestRunbookCommandsRunAsWritten`): nightly, before each release, and on a pull request that touches these
pages. Every other block is checked to be valid shell that sets its own variables.

## Where a probe may run

| Label | Where |
|---|---|
| **Smoke** | Anywhere, production included. It only reads discovery and feeds, and sends MCP `initialize` and `tools/list`. It makes no cart, order or form |
| **Staging** | Staging or local. Never production |
| **Local** | The local Docker stack only. It logs errors on purpose, which would block a production deploy |

## Pages

| Page | For |
|---|---|
| [setup.md](runbook/setup.md) | The shell helpers, a signing platform for staging, and the gateway in local Docker. Start here |
| [shopper-probes.md](runbook/shopper-probes.md) | The smoke check, and the MCP, UCP and ACP probes |
| [staff-mcp-probes.md](runbook/staff-mcp-probes.md) | The probes of `/mcp/admin`, and the plan for one session with a person |
| [failure-flows.md](runbook/failure-flows.md) | What a wrong call must answer, and behaviour that looks wrong and is right |
| [operations.md](runbook/operations.md) | Releases that move a Redis key, a checkout stuck in progress, signing keys |

## Which probe answers which question

| Question | Label | Probe |
|---|---|---|
| Do all public surfaces answer, and agree with each other? | Smoke | [Smoke check](runbook/shopper-probes.md#smoke-check) |
| Do the discovery documents match the tools? | Smoke | [M3](runbook/shopper-probes.md#m3-discovery-documents) |
| Is `/mcp/admin` closed when off, and challenged when on? | Smoke | [S1](runbook/staff-mcp-probes.md#s1-smoke) |
| Can a guest's agent fill a cart and get a checkout link? | Staging | [M1](runbook/shopper-probes.md#m1-browse-and-fill-a-cart) |
| Can a client link a shopper's account and read `my_*`? | Staging | [M2](runbook/shopper-probes.md#m2-link-an-account-and-read-my_) |
| Can a real agent shop without a script? | Staging | [M4](runbook/shopper-probes.md#m4-a-real-agent-shops-by-itself) |
| Does UCP place a cash-on-delivery order and read it back? | Staging | [U1](runbook/shopper-probes.md#u1-buy-with-cash-on-delivery) |
| Does an online payment hand over to Viva's page? | Staging | [U2](runbook/shopper-probes.md#u2-hosted-payment-hands-off-to-the-buyer) |
| Do order webhooks arrive signed? | Local | [U3](runbook/shopper-probes.md#u3-signed-order-webhook) |
| Does a UCP cancel work? | Staging | [U4](runbook/shopper-probes.md#u4-cancel) |
| Do Cloudflare and Traefik leave a signed request unchanged? | Staging | [U5](runbook/shopper-probes.md#u5-a-signed-request-through-the-edge) |
| Does ACP place and cancel an order? | Staging | [A1 and A2](runbook/shopper-probes.md#acp-probes) |
| Can staff connect an AI app? | Staging | [S2](runbook/staff-mcp-probes.md#s2-a-staff-member-connects-an-ai-app) |
| Can that app edit a page draft, and never publish? | Staging | [S3](runbook/staff-mcp-probes.md#s3-an-ai-app-edits-a-page-draft) |
| Does the draft preview work, with Keep and Undo? | Staging | [S4](runbook/staff-mcp-probes.md#s4-the-draft-view-in-an-mcp-apps-host) |
| Does a change to what customers see wait for a person? | Staging | [S5](runbook/staff-mcp-probes.md#s5-a-change-that-waits-for-a-person) |

## Probes without a recorded run

| Probe | What it needs |
|---|---|
| The sign-in of M2 | The staging basic auth and a demo account |
| A1, A2 | The demo store's ACP token, which an automated session may not read from the database |
| S2 to S5 | A member of the demo store's team. S4 also needs an app that runs MCP Apps |
| S1 on a store with the access on | Such a store. With the access off it has run |
| U3 through Django's outbox, U5 | The local stack for U3, and a signing platform for U5 |

The real-stack test covers the same flows except the edge, a real AI app and the draft view's buttons.
