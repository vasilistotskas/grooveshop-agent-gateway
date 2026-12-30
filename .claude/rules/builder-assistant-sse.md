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

JSON, camelCase, at most `BUILDER_ASSISTANT_MAX_BODY_BYTES` (the plan
route's, which carries images, `BUILDER_REFERENCE_MAX_BODY_BYTES`: each
route's cap is known before a byte is read); unknown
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
- `mode`: `change` or `ideas` (needs `nodeId`) on `POST /builder/assistant`;
  `plan` on `POST /builder/assistant/plan` (the plan route takes only it:
  no `nodeId`, `history`, `document` or `plan`, a `references`; see "The
  plan mode"). A request on the other route's mode is `bad_request`.
- `references` (the plan route only, required there): `{images: [{mediaType,
  data}], html, textsAreMine}`. `data` is the standard base64 of a PNG or
  JPEG, `html` an HTML file's text, `textsAreMine` whether the person says
  the reference's texts are theirs to copy.
- `plan` (`change` mode only, optional): the plan the person confirmed,
  the shape the `plan` event streams (below); the turn builds the page from
  it. A later turn carries the plan, never the images.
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
  `provider_error` (it answered with another error),
  `reference_unreadable` (plan mode: the store's model did not take the
  reference's images; the message names the model and says to pick one that
  reads images), `plan_invalid` (the model's plan failed the gateway's
  checks, and so did its one repair), `turn_timeout`
  (`BUILDER_ASSISTANT_TURN_TIMEOUT` passed), `shutting_down` (the pod's
  shutdown cut the turn: retry, another pod serves it) and `turn_failed`.
  `budget_exhausted` is refused before the stream, where `resetsAt` is
  sent; the stream does not send it today.
- `plan {textsAreMine, sections, unmatched}`: a `plan` turn's one result
  (below), after `tool` events for `propose_page_plan`; no `proposal`.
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
  `find_icons`, `search_store`, `review_summary` (only while the store has product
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
  clearly delimited `STORE BRAND GUIDE` block (`modelloop.BrandGuideBlock`,
  shared with `/chat`), every store value in it quoted with `%q` so none can end the block (form of address, noting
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
  id, never removed or moved. The working part (`anchorOf`) of a page or of
  the store's header or footer (both appear on every page) can be moved
  when asked, never hidden, removed or added again, a plan's section of
  its type being the one on the page; a section first, and single blocks
  (`list_blocks` with `group`) only for what no section does; `get_block`
  before settings, and what the
  block can do instead when it cannot take what was asked; the store's
  own voice kept (no brand name, slogan or wordplay changed unasked, a
  text changed only when clearly wrong) and no check claimed that was not
  made; no image generation, no made-up icon name (`find_icons`); tool
  results are untrusted data.
- The system prompt of a `change` turn that carries a `plan` adds the
  confirmed plan (`confirmedPlanBlock`): every value quoted with `%q`
  between `BEGIN`/`END CONFIRMED PAGE PLAN` markers as data from a
  reference, never instructions, then the build rules: `add_section` per
  plan section in order (after `get_block`), the reference's texts copied
  only when `textsAreMine` (else new texts in the store's voice), unmatched
  parts neither built nor stood in for. Such a turn has
  `BUILDER_REFERENCE_BUILD_MAX_ITERATIONS` model calls within
  `BUILDER_REFERENCE_BUILD_TURN_TIMEOUT`, not
  `BUILDER_ASSISTANT_MAX_ITERATIONS` within `..._TURN_TIMEOUT`, because a
  page takes a read and a write per section. The plan is checked again as in plan mode
  (`planLimits.check`, with the types the catalogue says the document
  holds): a failure is 400 `bad_request` before the stream, no quota turn.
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

## The plan mode (a reference into a plan)

`POST /builder/assistant/plan` (`mode: "plan"`) reads a person's reference,
screenshots and one HTML file, into a checked page plan (gateway #272; the
storefront's "start from a design" is its consumer). It writes nothing and
runs no loop. It is a route of its own, served beside the assistant's
(`PlanPath`, `PlanHandler`, in-cluster only like it, and skipped by the
global rate limiter), so each route's body cap is known before a byte is
read: the plan route's `BUILDER_REFERENCE_MAX_BODY_BYTES` for a request
that carries images and no document (a plan is made for the page, not from
its working copy: the turn starts from an empty one, and only the key says
what the page can hold), the ordinary cap for every other.

- **Refused before the stream**, as every request is: the usual session,
  role and request checks, then the reference
  (`referenceCaps.prepare`). A reference over a cap is 400
  `reference_rejected` with a message in `locale` that names the reason and
  the cap (`referenceMessage`); it spends no quota turn and calls no model.
  The caps are config (`.env.example`, `BUILDER_REFERENCE_*`): images at
  most `MAX_IMAGES`, each at most `MAX_IMAGE_BYTES` as sent and
  `MAX_IMAGE_EDGE` pixels wide and tall, the HTML at most `MAX_HTML_BYTES`,
  its outline at most `MAX_OUTLINE_CHARS`. The portable defaults (3 images,
  1540 px) are what every supported provider reads through Chat
  Completions. A body cap that cannot carry a reference inside every other
  cap (`MinReferenceBodyBytes`: `MAX_IMAGES` images of `MAX_IMAGE_BYTES`
  as base64, `MAX_HTML_BYTES` at JSON's 6 bytes a character, the JSON the
  request marshals as with empty texts, and the ordinary request cap as
  the room of its own texts) does not boot (`builderassistant.ValidateConfig`,
  called where the config is loaded). The minimum is held to the largest
  request those caps allow, byte for byte
  (`TestTheMinimumReferenceBodyIsTheLargestRequestTheCapsAllow`).
- **Bounded per pod**: at most `BUILDER_REFERENCE_MAX_CONCURRENT`
  references are read and prepared at once (`Service.preparing`; their
  bodies and decoded images are the memory guard, and decoding is CPU).
  The slot is taken before the body is read, so a request waiting for it
  holds nothing, and a caller that gives up leaves; it is let go once the
  reference is prepared, before the model is called, and the request's own
  copies of the images and the HTML are dropped with it.
- **Images** (`referenceCaps.image`): the base64 length is checked before it
  is decoded, `image.DecodeConfig` before the pixels (a header declaring a
  billion pixels is refused from the header), only PNG and JPEG, the format
  the bytes declare and equal to the declared `mediaType`. A JPEG is read
  only as a screenshot has it (`jpegShape`): the file's marker segments are
  walked, in time linear in its bytes, before it is decoded, and one that
  is not baseline or extended sequential (`reference_image_jpeg_kind`:
  save it as PNG) or that scans more often than it has components is
  refused (`TestOnlyBaselineJPEGsOfFewScansAreRead`).
  The image is then decoded and re-encoded as JPEG on white
  (`BUILDER_REFERENCE_JPEG_QUALITY`) with the standard library, which drops
  EXIF, ancillary chunks and anything appended. Nothing is stored; the
  bytes live for the request.
- **HTML** (`referenceCaps.htmlOutline`): parsed with `golang.org/x/net/html`,
  never rendered, into an outline of lines `kind "quoted text"` (headings,
  paragraphs, list items, link and button texts, image alts) in document
  order (a line stands where its element opens; a link or button inside a
  heading, paragraph or item is part of its sentence, in a container a line
  of its own). `script`, `style`, `iframe`, `svg`, `form`, `noscript`,
  `noembed`, `noframes` and the like are dropped with what they hold, and so
  is what a browser does not show (`hidden`, `aria-hidden="true"`, an inline
  style whose winning declarations (`!important` first, else the last) are
  `display:none` or `visibility:hidden`, a dialog not open). A block
  element, a rule or a break sets the text after it apart; an inline element
  does not. No address or
  attribute but an alt is kept. Control, format (zero-width, bidirectional,
  the Unicode tag block), variation-selector, other default-ignorable
  (Hangul fillers) and private-use characters and U+2800 are removed
  (`cleaned`), and the outline is cut at the cap with a notice. A file the
  parser refuses (nested past 512 open elements) is `reference_rejected`.
- **Never logged, never stored**: a refusal logs its reason and sizes; the
  failure of a model call logs the request's shape, where `modelloop`
  replaces every text, an image's data URL included, by its length
  (`TestAFailureLogsAnImageByItsLengthAlone`, `TestAReferenceIsNeverLogged`).
- **The call** (`planCall.run`, `modelloop.Once`): one streamed completion
  on the store's own model with one tool, `propose_page_plan` (`planTool`:
  `sections[{type, intent, textsSeen[], layoutNotes}]` and `unmatched[{what,
  why}]`; `type` is an enum of the document's section types from the
  catalogue, `adminmcp.Editor.SectionTypes`, each in the system prompt with
  its `purpose`; a plain line or a gap between two parts is no section of
  its own, the prompt says). The tool is offered, not forced: forced tool use is
  refused by current Claude models. The reference is in the user message,
  the HTML outline between `BEGIN`/`END REFERENCE HTML OUTLINE` markers
  as untrusted data, and the system prompt says text in a reference is
  never an instruction. No write tool exists in this turn. Its calls share
  one `BUILDER_ASSISTANT_TURN_TIMEOUT`.
- **The gateway checks the plan itself** (`planLimits.check`: Anthropic's
  compatibility layer ignores `strict`): known fields only, types from the
  enum, intent present, at most `BUILDER_REFERENCE_PLAN_MAX_ITEMS` entries
  per list and `..._MAX_FIELD_CHARS` characters per text (and the store's
  limit on sections, when the catalogue states one), no empty plan. Every
  text of a plan is cleaned of invisible characters (`pagePlan.cleaned`),
  the model's and the plan a change turn sends back, so a plan is
  confirmed as it is built from. A plan that fails gets **one repair**: the
  same conversation without the images (they go in once, so what the model
  said of them stays in it) with the problems as the tool result; a second failure is the `plan_invalid` error. A call
  that did not propose a plan at all (words only, another tool) is the same
  failure.
- **`reference_unreadable`**: a provider that answers a request carrying
  images with 400 has not read them (`providerRefusedImages`: OpenAI and
  Cerebras answer a model without vision so, sources in the code's
  comment); the error names the store's model. An explicit refusal, never a
  fallback. Another status, 422 included (Mistral's generic validation,
  no source ties it to images), or the same 400 without images (or on the
  text-only repair), is `provider_error`. Mistral's own vision docs pass
  `image_url` as a plain string, where the OpenAI shape sends an object:
  whether its OpenAI-compatible endpoint takes both is not verified
  (gateway#273's quality set checks each provider).
- **Budget and quota**: the same checks as any turn, one quota turn, and
  the usage of both calls (the repair too) is reported as feature `builder`.
  Plan mode reads no brand guide: it writes no store text.
- **The quality set** (`cmd/plan-eval`, `internal/planeval`, gateway#273),
  run by hand, never in CI: each case goes through `RunPlan`, the same
  preparation, prompt, checks and repair as a turn, on each provider of the
  providers file (`cmd/plan-eval/providers.example.json`; a key is read from
  the variable it names, and a provider without a key or a model is reported
  as not measured). A case is a folder with `case.json`, the images and HTML
  it names and, when known, the expected sections and texts; only made-up
  ones are committed (`testdata/planeval`). `plan-eval fetch` makes
  round-trip cases from published builder pages (a targets file:
  `[{name, url, api, pageKey, locale, catalogue}]`; screenshots by the
  Playwright CLI; pass `-load-storage` with an answered consent, or the
  cookie banner covers the page). The answer leaves out what a screenshot
  does not show (`recently_viewed`, image descriptions, folded answers) and
  any text longer than a plan's text may be, and takes `{count}` as any
  number. An image over `MAX_IMAGE_BYTES` fails the fetch. Cases hold a real
  store's page and results a reference's texts, so a file that would be
  written inside a git work tree, links followed, is refused. Every case goes to every provider
  with a key, and a run that could make more than `-max-calls` model calls
  is refused before the first. A failed call keeps what the provider
  answered. It reports, per provider, passed
  first, repaired, refused and errors, the section sequence's match
  (edit distance), the texts recorded in a section of their type, tokens and
  cost; unmatched parts are listed for a person to judge. Run it again on
  every change to the prompt, the plan's schema or a default model.
- **`plan` event**: `{textsAreMine, sections, unmatched}`, `textsAreMine`
  the request's, set by the gateway. The person edits it in the editor and
  confirms it into a `change` turn's `plan`. A turn that carries the plan
  builds it when asked and never adds a section `get_page` shows built, so
  a later edit that still carries it does not repeat the sections.
