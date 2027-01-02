---
paths:
  - "internal/adminmcp/actions.go"
  - "internal/adminmcp/actions_test.go"
  - "internal/adminmcp/proposals.go"
  - "internal/adminmcp/proposals_test.go"
  - "internal/django/client_staff_actions.go"
---

# Store actions on `/mcp/admin`

Read this before you change how the gateway lists or runs the actions that Django declares, or how a change waits for a
person's approval. Who may call the server is in [adminmcp.md](adminmcp.md).

Every write besides page drafts, and every registry read, is declared once in Django's action registry
(`docs/agent-actions.md` in `grooveshop-django-api`). The gateway lists what
`GET /agent/staff/actions` returns for the token, each as a tool. So a new action is a change in Django only.

## From Django's entry to a tool

- The tool takes the action's name, Django's title and description in the request's language, and
  `inputSchema` as Django wrote it. The SDK checks the arguments against that schema.
- All three hints are required: `destructiveHint`, `idempotentHint`, `readOnlyHint`. An entry without one
  fails the decoding of the whole catalogue (`django.StaffAction.UnmarshalJSON`). A missing hint read as
  `false` would misstate what the action does, or send it to the wrong route.
- These entries are left out and logged: one of a tier this server does not know, one named like a tool of
  the server's own (`ownToolNames`), and one whose schema is not an object or does not resolve.

`actionAnnotations` turns the hints into the tool's annotations:

| Annotation | A read | A write |
|---|---|---|
| `ReadOnlyHint` | `true` | `false` |
| `DestructiveHint` | Left out, because it means nothing on a read | Django's |
| `IdempotentHint` | Django's | Django's in tier A only. In the other tiers each call adds a proposal |
| `OpenWorldHint` | By tier | By tier. Only tier C reaches people outside the store |

## Which actions are listed

- `withActions` reads the set before the SDK picks the server for the request, and `serverCache` keys a
  server on the set too.
- The set is cached for `actionSetTTL` (5 minutes) by what decides what Django lists: the store, the
  language, `actionsVersion` from `/agent/staff/me`, the role, and the scopes that the token holds and the
  role opens. A store feature that an action needs is not in that key, so switching one takes up to 5 minutes.
- A set dropped while it is being read is not cached (`actionCache.drops`).
- A catalogue that cannot be read is refused like a token that cannot be verified (`refuseActions`): 401
  challenge, 404, 429, else 503.

## Running an action

Check the action's scope first, before Django is asked. Then send the arguments as given, **once**.

| | A read | A write |
|---|---|---|
| Route | `POST /agent/staff/actions/<name>/read` (`ReadStaffAction`) | `POST /agent/staff/actions/<name>` (`RunStaffAction`) |
| Answer | `ActionReadOut`: the action and its output | `ActionOut`: the action, its state, the id of the change record, and the output once applied |
| The answer was lost: a timeout, a dropped connection, a 5xx, a 200 that cannot be read | `unavailable` with `retryAfter`, because nothing changed | `outcome_unknown` |

- The output is JSON text marked `mcptool.Untrusted`, because the store's data can hold text anyone wrote.
- **Never say "retry" after `outcome_unknown`.** Django commits a change before it writes the answer. The hint
  says to check the store first. For a tier other than A it says that the change may be waiting as a proposal,
  and names the admin's AI Changes list, because reading the item does not show that.
- Never report a write as done when Django neither applied nor proposed it.

Django's refusals keep its code and detail on both routes (`actionErr`):

| Django answers | The tool |
|---|---|
| `scope_not_granted` | Says to connect again |
| `permission_denied` | Says that it is the role |
| `unknown_action` | Also drops the set this request was served from |
| 400 with `fields` | Gives them as `problems` at their JSON pointers, each message marked untrusted. The detail is then a fixed sentence, so that no message appears unmarked |
| 409 | Keeps the code. `too_many_proposals` says to decide the waiting changes first |
| 401, 429 | As any Django failure (`upstreamErr`) |

## Tier B and C: a person decides

Django runs nothing. It answers 202 with a proposal, its expiry and `adminUrl`, the page where someone on the
team who holds the action's permission approves or declines it. **This server has no route to decide.**

Django's answer picks this flow, never the listed tier.

### A client that opens links

It states `elicitation.url` in the call's own `req.ClientCapabilities()`, which only protocol 2026-07-28 does.
Forms alone are not enough.

1. The call is answered with `CallToolResult{InputRequests, RequestState}`: one request to open the plain
   admin page, with a message in the store's language. Nobody is signed in by that link.
2. The client calls again with the state and how the person answered.
3. The gateway reads `GET /agent/staff/proposals/<id>`. It **never runs the action again**, whatever the
   action's tier is by then.

| The proposal | The person's answer | The tool says |
|---|---|---|
| Applied | Any | Done. Only this state is reported as done |
| Still waiting | `accept`, which only says that the link was opened | `awaiting_approval`. The request is not sent again, because the client would show it twice without a reason |
| Still waiting | `decline` or `cancel` | The ordinary proposal with its link. A client also answers this when it cannot show the request, such as a link whose host starts with `xn--` in Claude's chat |
| Declined in the admin | Any | `proposal_declined` |
| Not decided in time | Any | `proposal_expired` |
| Cannot be read | Any | An error that names the proposal, so that it is not proposed twice |
| Not this connection's | Any | Sends the person to the admin's list. An app that was connected again is another app |

### The request state

- It holds the proposal's id, its expiry and an HMAC over them, the store, the person, the action and a digest
  of the arguments (`stateSigner`). So a state that is replayed, or sent with another call, reads and runs
  nothing.
- Its key is derived from `SIGNING_KEY_ENCRYPTION_KEY` (`Deps.StateSecret`), which every pod shares, so any
  pod can answer the second call.
- It outlives its proposal by a day (`stateOutlivesProposal`), so a late call still learns how the change
  ended. Past that it reads and runs nothing.
- Input responses without a state run nothing. This server never asks for input without one.

### Every other client

- It gets the proposal and the link as the result, with a `note` that nothing has changed yet.
- Do not use the SDK's `ServerSession.Elicit`. Protocol 2026-07-28 refuses it, and a stateless server cannot reach an
  older client with it.

`proposal_status` reads a proposal by its id, in any client, without a scope of its own.

## Tests

The guards are in `actions_test.go` and `proposals_test.go`, named after the rule each one holds.
`TestAnAppProposesAChangeToAPublishedPost` in `internal/realstack` runs the whole flow on a real Django, with
the admin's decision.
