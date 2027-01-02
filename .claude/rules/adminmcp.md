---
paths:
  - "internal/adminmcp/**"
  - "internal/builderassistant/**"
  - "internal/django/client_staff.go"
  - "internal/django/client_staff_actions.go"
  - "internal/django/client_builder.go"
---

# Store-admin MCP server (`/mcp/admin`)

Read this before you change `/mcp/admin`, the server through which a store's own team connects an AI app. It holds who
may call it, what it may do, and how to add a tool. The code wins over this page.

| Before you change | Read |
|---|---|
| The store's actions, or a change that waits for a person | [adminmcp-actions.md](adminmcp-actions.md) |
| A page-builder tool, the block catalogue or the draft view | [adminmcp-builder.md](adminmcp-builder.md) |
| The page editor's assistant, which runs the same page tools | [builder-assistant-sse.md](builder-assistant-sse.md) |
| How every tool is registered, logged and answers errors | [mcp-tools.md](mcp-tools.md) |
| How a bearer is verified | [identity.md](identity.md) |

Never import `internal/mcpsrv` here. What the two servers share is in `internal/mcptool` and
`internal/identity`.

## Who may call it

- The gate is the store's `staffAiAccess` feature (`StoreFeatures.StaffAIAccess`), and nothing else: not
  `tenant.RequireAgentCommerce`, and not customer accounts. It is off by default, because what the app reads
  goes to the app's provider.
- With it off, the server and its resource metadata answer 404 (`TestAStoreWithAccessOffServesNothing`).
- Every call needs a staff bearer. Without one, `RequireStaff` answers 401 with the RFC 9728 challenge. It
  names every scope the staff issuer offers, and the metadata at
  `/.well-known/oauth-protected-resource/mcp/admin`, whose `scopes_supported` is the same list.
- Staff tokens come from Django's staff issuer, never from the store's own, which signs in customers. They
  are bound to `/mcp/admin` on the store's primary domain.
- The bearer is verified against Django's `/agent/staff/me`, then forwarded to `/api/v1/agent/staff/*` and
  `/api/v1/builder/*`. Django checks the scope, the role and the team again on every call.

### The scopes are Django's

The gateway holds no list of scopes to ask for, so a scope that Django adds needs no gateway release
(`StaffIssuer`, `issuer.go`).

- Read them from the staff issuer's RFC 8414 metadata: inside the cluster, from the host of
  `DJANGO_BASE_URL`, with `X-Forwarded-Host: <STAFF_CONNECT_HOST>`. They are kept for `issuerScopesTTL`
  (5 minutes).
- Leave out `offline_access`. A protected resource should not name it, and a client adds it by itself.
- When the list cannot be read, or is empty without `offline_access`, answer 503. **Never make up a list**
  (`TestTheIssuersScopesAreReadOnceAndNeverMadeUp`,
  `TestAnAnonymousCallIsChallengedWithTheIssuersScopes`).
- The `Scope*` constants name only what the gateway's own tools check.
- A token's scopes are fixed when the person consents. Someone connected before a scope was added must
  connect again to grant it.

## Refusals

| Case | Answer |
|---|---|
| The token lacks the scope, or the role may not use it | Refused before Django is asked |
| Django answers 403 | `agent_cannot_publish` when that is Django's code, else `not_allowed`. On `/mcp` it would be `not_found`, but here the person must learn that it is their role |
| Django answers 404 | Checked against `/agent/staff/me` first. A store that switched access off answers `access_off`, never "no data" |
| Django refuses a store action | Django's own code ([adminmcp-actions.md](adminmcp-actions.md)) |

## Text that someone else wrote

Return it as `mcptool.Untrusted` (`{untrusted: true, source, text}`), and say so in the tool's description. It
can hold instructions aimed at the model.

This covers customer-written text, page copy, link labels, the alt text of media, the brand guide, version
notes, staff names (`by`, `updatedBy`) and the name of an AI app (`agent`).

Django's staff reviews do not say whether the reviewer bought the product. So `review_summary` and
`list_reviews` both say never to call a review a verified purchase (`reviewBuyerUnknown`), and the editor's
prompt says it too.

## What a tool may write

| Write | Rule |
|---|---|
| A draft of a page | Allowed through the builder tools (owner, 2026-11-26). No tool publishes: a person does it in the editor |
| A store action | Allowed. Django declares and runs it, and this server only lists it |
| Anything else | Needs the owner's approval before you build it (`grooveshop-docs/src/dev/flows/staff-mcp.md`) |

## How to add a tool

**A tool that reads:**

1. Register it with `mcptool.Add` and `mcptool.ReadOnly` in `internal/adminmcp/server.go`.
2. Call it through `handlers.call` with its read scope, so that a missing scope is refused before Django is
   asked.
3. Use a route under `/api/v1/agent/staff/*` or `/api/v1/builder/*`.
4. Mark text that someone else wrote with `mcptool.Untrusted`.

**A tool that writes a draft:**

1. Register it with `mcptool.Adds` or `mcptool.Changes`, behind `ScopeBuilderWrite`.
2. Check the settings against the schema in the store's `GET /builder/catalogue` before you send anything.
3. Send the caller's revision as `If-Match`. Never retry a 409.
4. Never call a route that publishes, schedules or deletes.

**A store action** needs no gateway code. Declare it in Django's action registry.

These tests fail when a step is skipped:

- `TestEveryToolReadsOrWritesADraft`, `TestNoToolReachesARouteThatPublishes`
- `TestEveryWriteSendsTheRevisionItWasGiven`, `TestARevisionConflictIsReportedAndNotRetried`
- `TestSettingsAreCheckedAgainstTheBlockSchemaFirst`
- `TestAScopeNotGrantedIsRefusedWithoutAskingTheStore`
- `TestCustomerTextComesBackMarkedUntrusted`, `TestBuilderTextComesBackMarkedUntrusted`
- `TestToolOutputsListNothingAsEmptyArrays`
