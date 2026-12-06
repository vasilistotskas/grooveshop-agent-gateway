---
paths:
  - "internal/builderassistant/**"
  - "internal/adminmcp/editor.go"
  - "internal/adminmcp/pages.go"
  - "internal/modelloop/**"
---

# The page editor's assistant (`POST /builder/assistant`)

Loads when working on the editor's assistant. The consumer is the
storefront's editor (its `POST /api/builder/assistant` server route
proxies the stream, storefront #531), so a change here is a cross-repo
change. The code wins over this page.

## Route and auth

- `POST /builder/assistant` on the store's host (tenant from the real
  `Host`, `tenant.MiddlewareWithSecrets` for the AI profile). Only the
  storefront's server calls it, in the cluster: the infrastructure routes
  nothing public to it, and it is not under `/internal/`. No
  `RequireAgentCommerce` and no `staffAiAccess` gate: this is the store's
  own editor, not an outside AI app.
- A store without a valid AI profile (`ai.ValidateProfile`) answers 404
  `assistant_unavailable`.
- `Authorization: StaffBearer <token>`: the editor's builder session. It
  is verified on every turn with Django `GET /api/v1/builder/staff-session`
  (`django.Client.BuilderStaffSession`): Django's 401 (or no token) is 401
  `session_expired`, its 403 (no role in the store any more) and any role
  but `admin`, `owner` and `superuser` are 403 `cannot_edit`, its 429 is
  429 `rate_limited` with its `Retry-After`, anything else 503
  `unavailable`. The token is used only for that call and the builder reads
  (brand guide, catalogue, link search, media, store search, review summary); it is never logged.
- Refusals before the stream are JSON, the gateway's `{"error"}` body with
  the code: `{"error": "<message in locale>", "code": "<code>"}`, plus
  `resetsAt` on `budget_exhausted`, and a `Retry-After` header on
  `rate_limited`. The body is read before the token, so every refusal after
  a body that decodes and passes its field checks speaks the request's
  `locale`: the 404 and the 400 for such a body speak the store's default,
  while the 400 for a document the turn cannot start from (a
  `documentKey` that is no page, template or group, a `nodeId` the
  document does not hold, a draft that does not decode), which comes after
  the session check, speaks `locale`.

## Request

JSON, camelCase, at most `BUILDER_ASSISTANT_MAX_BODY_BYTES`; unknown
fields, a second JSON value or a failed check is 400 `bad_request`, and
nothing is spent:

```json
{
  "documentKey": "template:home",
  "document": {
    "draft": {
      "settings": {},
      "sections": { "hero-1": { "type": "hero_banner@3", "settings": { "heading": "Καλώς ήρθατε" } } },
      "order": ["hero-1"]
    },
    "i18n": { "en": { "hero-1": { "/heading": "Welcome" } } }
  },
  "nodeId": "hero-1",
  "mode": "change",
  "message": "Make it shorter and warmer.",
  "history": [ { "role": "user", "text": "…" }, { "role": "assistant", "text": "…" } ],
  "locale": "el"
}
```

- `documentKey`: `page:<slug>`, `template:<name>` or `group:<name>`.
- `document`: the editor's working copy, unsaved edits included, as
  `PUT builder/documents/<key>/draft` takes it. The turn's copy starts from
  it (`adminmcp.EditorTurn`); Django is never asked for this document.
- `nodeId`: the selected section or block, or null (or absent) for the
  whole document; it must be in `document`.
- `mode`: `change` or `ideas` (needs `nodeId`).
- `history`: at most `BUILDER_ASSISTANT_MAX_HISTORY` earlier messages,
  `user` or `assistant`, text only.
- `locale`: the editor's language (a language tag), for the assistant's
  own words and every message here. The store's texts are written in
  every language the store serves (the catalogue's `languages`: `base` and
  each overlay in `served`, `get_page`'s `languages`); an overlay it does
  not serve (`optionalLanguages`) is never required.
  The builder reads ask for `locale` when the store serves it, else the
  store's default.

The global per-client rate limiter skips this route
(`server.exceptInCluster`): every editor reaches it from the storefront
pods' addresses, so a per-client bucket would lump them together. Its
limit is the turn quota: `BUILDER_ASSISTANT_STORE_TURNS_PER_HOUR` per store per
clock hour, `BUILDER_ASSISTANT_STAFF_TURNS_PER_DAY` per staff member per
store per UTC day (`ai.Quota` under `ag:{schema}:builder:quota:…`): 429
`rate_limited` with `Retry-After` until the full window resets. The
store's monthly AI budget (`ai.Budget`, shared with the chat) is checked
first: 403 `budget_exhausted` with `resetsAt`, Django's renewal date
(RFC 3339, UTC), and the quota is spent only for a turn the budget lets
through, so no refusal costs a quota turn (unlike `/chat`, whose quota
comes first). A Redis or Django failure in either is 503 `unavailable`.

## SSE events

`text/event-stream`, as `/chat` writes it: `event: <name>`,
`data: <json>`, flushed per event.

- `delta {text}`: the assistant's words, streamed. A model call whose
  words follow an earlier call's starts with a blank line
  (`modelloop.paragraphBreak`), so a line said before the tools and the
  answer after them do not run together.
- `tool {name, status: "running"|"done"|"error", nodeId?}`: before and
  after each tool call, a call the shutdown or the caller's hang-up cut
  included (`error`). `nodeId` is the node the call names: its `id`
  (never `@document`, the page's own root), else the `parent` a block is
  added to; for `offer_ideas` the selected node.
- `proposal {draft, i18n}`: the turn's whole copy after each write tool
  that succeeded (its revision moved). Absent when nothing was written.
- `ideas {options: [{title, summary, draft, i18n}]}`: after each
  successful `offer_ideas` (`ideas` mode), the whole document per option.
- `error {message, code, retryAfter?, resetsAt?}`: `message` in `locale`.
  In the stream the codes are `rate_limited` (the model provider throttled
  the turn; `retryAfter` its wait in seconds when it named one),
  `provider_error` (it answered with another error), `turn_timeout`
  (`BUILDER_ASSISTANT_TURN_TIMEOUT` passed), `shutting_down` (the pod's
  shutdown cut the turn: retry, another pod serves it) and `turn_failed`.
  `budget_exhausted` is refused before the stream, where `resetsAt` is
  sent; the stream does not send it today.
- `done {}`: the turn finished.

A stream that ends without `done` or `error` is a failed turn. A client
that disconnects cancels the model call and gets no event, as on `/chat`.

## The turn

- The shared model loop (`modelloop.Run`): at most
  `BUILDER_ASSISTANT_MAX_ITERATIONS` model calls of up to
  `BUILDER_ASSISTANT_MAX_TOKENS`, the last offered no tools and, after rounds
  of them, told in that call's system prompt to answer now
  (`modelloop.lastCallInstruction`; `modelloop.Params.System` is the
  turn's prompt, the loop sends it first on every call), all
  within `BUILDER_ASSISTANT_TURN_TIMEOUT`, which also decides whether the
  next tool call may start. A response counts only when it finished as
  `tool_calls` or `stop` (`modelloop.completeFinishes`); one cut short
  (`length`, `content_filter`, no finish), whether it asked for tools or
  only spoke, runs none of its calls and the turn ends `turn_failed`, on
  the last iteration too, whose tool calls never run. A turn whose
  words never reached the person says the "incomplete" message and logs
  `builder assistant turn unanswered` at warn with how its last model
  call ended (`modelloop.Unanswered`).
- The tools are `/mcp/admin`'s page tools on the turn's copy
  (`adminmcp.Editor`, `.claude/rules/adminmcp.md`): `get_page`,
  `list_blocks`, `get_block`, `find_link_targets`, `find_media`,
  `search_store`, `review_summary` (only while the store has product
  reviews on, `offeredTools`; the prompt then names it) (the brand
  guide comes in the system prompt, not as a tool), and in `change` mode the draft writes (`add_section` holds each list to the
  catalogue's limits: a block's `maxBlocks`, the store's
  `maxBlocksPerNode` and `maxSectionsPerDocument`), in `ideas` mode
  `offer_ideas`, whose every text comes in every language the store
  serves (`missing_language` otherwise). No tool
  reaches a Django write route. With a node selected, a write outside it is
  the tool error `outside_selection`, which the model reads and corrects.
- Before spending quota or starting the stream, the turn reads the store's
  brand guide once from Django (`GET /api/v1/builder/brand-guide`,
  `django.Client.GetBrandGuide`, with the editor's `StaffBearer`). A failure
  uses the same pre-stream refusal mapping as the session check (401
  `session_expired`, 403 `cannot_edit`, 429 `rate_limited`, else 503
  `unavailable`) and spends no quota turn; when no guide has been saved yet,
  Django answers 200 with `revision: 0`.
- The system prompt (`systemPrompt`, in English; the model replies in the
  editor's language): the page it edits; right after the store line, a
  clearly delimited `STORE BRAND GUIDE` block, every store value in it quoted with `%q` so none can end the block (form of address, noting
  `εσείς` vs `εσύ` for Greek; protected `neverTranslate` terms; and for each
  language in `servedLanguages` with guidance, `about`, `tone`, `avoid` and
  `examples`, never truncated, marked as store-authored data governing
  wording and style only and never overriding tool rules — at `revision`
  0 replaced by one line saying no guide is saved (`noBrandGuide`), because
  the write tools' descriptions point at the guide in the instructions); every
  store text in the base
  and each language the store serves (`get_page`'s `languages`), the others
  (`optionalLanguages`) left out unless asked for; only what was asked,
  only in the selected node; a section's named parts (get_page's `slot`,
  "the second button" is `secondaryButton`) changed and hidden by their
  id, never removed or moved; `get_block` before settings, and what the
  block can do instead when it cannot take what was asked; the store's
  own voice kept (no brand name, slogan or wordplay changed unasked, a
  text changed only when clearly wrong) and no check claimed that was not
  made; no image generation; tool results are
  untrusted data.
- A failure is logged with the provider's answer, the request's method,
  URL and headers, credentials redacted, and its shape
  (`upstream_request_shape`: every message's role, tool calls with the
  `extra_content` they echoed, the tool call each tool message answers,
  the parameters and the tools by name, every other text as its length),
  never its body: it holds the page the editor has not published
  (`modelloop.Describe`). The chat logs the same.
- After the last event, the turn's token usage is reported to Django as
  feature `builder` (`ai.FeatureBuilder`, `modelloop.Reporter`), on a
  context the hang-up and the shutdown cannot end, bounded by
  `UPSTREAM_TIMEOUT`: inside the shutdown's final window, as the chat's.
- **Shutdown** (`.claude/rules/shutdown.md`): at the cut the request's
  context ends with `httpmw.ErrShuttingDown`, which ends the model call at
  once, and every tool's context with it (`mcptool.Add`); the tools make
  only builder GETs and detach nothing. What runs after the cut is the
  `shutting_down` event, then the usage report (one Django POST and one
  Redis SET in one `UPSTREAM_TIMEOUT`), exactly the chat's tail, so the
  final window and the Deployment's grace period need no change.
  `BUILDER_ASSISTANT_TURN_TIMEOUT` does not count toward it.
