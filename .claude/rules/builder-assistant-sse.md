---
paths:
  - "internal/builderassistant/**"
  - "internal/planeval/**"
  - "cmd/plan-eval/**"
  - "internal/adminmcp/editor.go"
  - "internal/adminmcp/pages.go"
  - "internal/modelloop/**"
---

# Page editor assistant (`POST /builder/assistant`)

This rule applies when changing the page editor's AI assistant (`internal/builderassistant`), its plan-mode quality set (`cmd/plan-eval`, `internal/planeval`), or the editor surface in `internal/adminmcp`. The storefront's `POST /api/builder/assistant` and `POST /api/builder/assistant/plan` proxy these streams, so wire changes are cross-repo changes.

## Routes, auth, and pre-stream refusals

- **Cluster-only routes**: `POST /builder/assistant` (`change` and `ideas` modes) and `POST /builder/assistant/plan` (`plan` mode, `PlanPath`). Neither is publicly routed, neither lives under `/internal/`, and neither uses `RequireAgentCommerce` or `staffAiAccess`. Both use `tenant.MiddlewareWithSecrets` for the store's AI profile.
- **No AI profile**: a store failing `ai.ValidateProfile` returns `404` `assistant_unavailable`.
- **Staff session auth**: verify `Authorization: StaffBearer <token>` on every turn via Django `GET /api/v1/builder/staff-session` (`django.Client.BuilderStaffSession`). Map `401` or missing token to `401` `session_expired`; `403` or any role outside `admin`, `owner`, `superuser` to `403` `cannot_edit`; `429` to `429` `rate_limited` + `Retry-After`; anything else to `503` `unavailable`. Use the token only for session check and builder reads; never log it.
- **Refusal shape and language**: pre-stream refusals return `{"error": "<message>", "code": "<code>"}` (plus `resetsAt` on `budget_exhausted`, and `Retry-After` on `rate_limited`). Decode and validate the body before the session check so refusals after field checks speak the request's `locale`; `404` and body decode/field `400`s speak the store's default locale.
- **Budget and quota**: `server.exceptInCluster` skips the global rate limiter so storefront pods do not share one bucket. Check the shared monthly AI budget (`ai.Budget`) **first** (`403` `budget_exhausted` with UTC RFC 3339 `resetsAt`), then spend the turn quota (`ai.Quota`, `ag:{schema}:builder:quota:…`: `BUILDER_ASSISTANT_STORE_TURNS_PER_HOUR` per store/clock hour, `BUILDER_ASSISTANT_STAFF_TURNS_PER_DAY` per staff/store/UTC day; `429` `rate_limited` + `Retry-After`). A budget refusal spends no quota turn (unlike `/chat`). Redis or Django errors fail closed with `503` `unavailable`.

## Request contract

JSON, camelCase, capped at `BUILDER_ASSISTANT_MAX_BODY_BYTES` (or `BUILDER_REFERENCE_MAX_BODY_BYTES` on `/plan`). Unknown fields, trailing JSON values, or validation errors return `400` `bad_request` and spend nothing.

| Field | Rules |
|---|---|
| `documentKey` | `page:<slug>`, `template:<name>`, or `group:<name>` |
| `document` | Editor's working copy (`{draft, i18n}`), required for `change`/`ideas`, forbidden on `/plan`. Starts `adminmcp.EditorTurn` without fetching the document from Django. |
| `nodeId` | Selected section/block ID (must exist in `document`). Required for `ideas`, optional for `change`, forbidden on `/plan`. |
| `mode` | `change` or `ideas` on `/builder/assistant`; `plan` only on `/builder/assistant/plan`. Wrong route/mode returns `bad_request`. |
| `message` | User prompt text. |
| `history` | Up to `BUILDER_ASSISTANT_MAX_HISTORY` `{role: user\|assistant, text}` entries. Forbidden on `/plan`. |
| `locale` | Editor UI language tag for assistant prose and error messages. Store copy is written in every language the store serves (`base` + `served` overlays); unserved `optionalLanguages` are never required. Builder reads use `locale` if served, else the store default. |
| `plan` | Optional in `change` mode only: confirmed plan shape from a `plan` event. Re-validated via `planLimits.check` (`400` `bad_request` before stream). Never carry images in `change` turns. |
| `references` | Required on `/plan` only: `{images: [{mediaType, data}], html, textsAreMine}` (`data` = standard base64 PNG/JPEG). |

## SSE events

`text/event-stream`, flushed per event (`event: <name>`, `data: <json>`). A stream ending without `done` or `error` is a failed turn. Client disconnect cancels the model call without emitting an event.

| Event | Payload | Notes |
|---|---|---|
| `delta` | `{text}` | Streamed words. Subsequent model calls start with a blank line (`modelloop.paragraphBreak`). |
| `tool` | `{name, status: running\|done\|error, nodeId?}` | Emitted before/after each tool call (including `error` on shutdown/hang-up). `nodeId` is the target `id` (never `@document`), `parent` on add, or selected node for `offer_ideas`. |
| `proposal` | `{draft, i18n}` | Full working copy after each write tool that advanced the revision. |
| `ideas` | `{options: [{title, summary, draft, i18n}]}` | Full document per option after successful `offer_ideas`. |
| `plan` | `{textsAreMine, sections, unmatched}` | Single result of a `plan` turn after `propose_page_plan` tool events (`textsAreMine` set by gateway). No `proposal`. |
| `error` | `{message, code, retryAfter?, resetsAt?}` | `rate_limited`, `provider_error`, `reference_unreadable`, `plan_invalid`, `turn_timeout`, `shutting_down`, `turn_failed`. (`budget_exhausted` is pre-stream only.) |
| `done` | `{}` | Turn finished. |

## Turn execution (`change` and `ideas`)

- **Model loop (`modelloop.Run`)**: up to `BUILDER_ASSISTANT_MAX_ITERATIONS` calls (or `BUILDER_REFERENCE_BUILD_MAX_ITERATIONS` when `plan` is present) of up to `BUILDER_ASSISTANT_MAX_TOKENS`, bounded by `BUILDER_ASSISTANT_TURN_TIMEOUT` (or `BUILDER_REFERENCE_BUILD_TURN_TIMEOUT` for a `plan` build). The final iteration omits tools and appends `modelloop.lastCallInstruction` to the system prompt. Only `finish_reason` in `modelloop.completeFinishes` (`tool_calls`, `stop`) counts; truncated or filtered responses run no tools and fail with `turn_failed`. Unanswered turns send the incomplete message and log `builder assistant turn unanswered` at warn (`modelloop.Unanswered`).
- **Tools (`adminmcp.Editor`)**: `get_page`, `list_blocks`, `get_block`, `find_link_targets`, `find_media`, `find_icons`, `search_store`, `review_summary` (only when product reviews are enabled, `offeredTools`), plus draft writes in `change` mode or `offer_ideas` in `ideas` mode. No tool reaches a Django write route. Writes outside `nodeId` return `outside_selection`.
- **Brand guide**: read once before spending quota via `GET /api/v1/builder/brand-guide` (`django.Client.GetBrandGuide`, using `StaffBearer`). Failures map like the session check and spend no quota; `revision: 0` means unsaved. Inject into the system prompt via `modelloop.BrandGuideBlock` (every value `%q`-quoted; includes `about`, `tone`, `avoid`, `examples` for served languages; replaced by `noBrandGuide` at revision `0`).
- **System prompt**: English instructions (model replies in `locale`). Enforces served languages, selection boundaries, static parts (edit/hide by ID, never remove/move), page/group anchors (`anchorOf`: movable, never hidden/removed/duplicated), sections before single blocks, `get_block` before settings, keeping the store's voice, no invented icons (`find_icons`), and treating tool results as untrusted data. When `plan` is present, `confirmedPlanBlock` adds `%q`-quoted plan data between `BEGIN`/`END CONFIRMED PAGE PLAN` markers and instructs building each section in order (skipping sections `get_page` already shows, copying texts only if `textsAreMine`, ignoring `unmatched`).
- **Logging, usage, and shutdown**: failure logs include provider response and `upstream_request_shape` (roles, tool calls with `extra_content`, parameters, text lengths — never unpublished page bodies or images; `modelloop.Describe`). Report token usage after the last event as `ai.FeatureBuilder` (`modelloop.Reporter`) on `context.WithoutCancel` bounded by `UPSTREAM_TIMEOUT`. Shutdown cancels model and tool contexts immediately, writes `shutting_down`, and reports usage inside the standard final window (`.claude/rules/shutdown.md`).

## Plan mode (`POST /builder/assistant/plan`)

Turns screenshots and one HTML file into a checked page plan in one streamed model call (`modelloop.Once`), with no writes and no brand guide read.

- **Pre-stream reference checks (`referenceCaps.prepare`)**: over-cap references return `400` `reference_rejected` in `locale` with reason and cap (`referenceMessage`), spending no quota. Caps live in `BUILDER_REFERENCE_*` (`MAX_IMAGES`, `MAX_IMAGE_BYTES`, `MAX_IMAGE_EDGE`, `MAX_HTML_BYTES`, `MAX_OUTLINE_CHARS`). `builderassistant.ValidateConfig` refuses to boot if `BUILDER_REFERENCE_MAX_BODY_BYTES` is below `MinReferenceBodyBytes` (`TestTheMinimumReferenceBodyIsTheLargestRequestTheCapsAllow`).
- **Concurrency cap**: `Service.preparing` limits concurrent reference preparations per pod to `BUILDER_REFERENCE_MAX_CONCURRENT`, acquired before reading the body and released (dropping raw images/HTML) before the model call.
- **Image sanitization (`referenceCaps.image`)**: check base64 length before decoding and `image.DecodeConfig` before pixels; allow only PNG and JPEG matching `mediaType`. Walk JPEG markers linearly (`jpegShape`) and reject non-baseline/non-sequential JPEGs (`reference_image_jpeg_kind`) or excessive scans (`TestOnlyBaselineJPEGsOfFewScansAreRead`). Re-encode as JPEG on white (`BUILDER_REFERENCE_JPEG_QUALITY`) via stdlib to strip EXIF and ancillary chunks; never store on disk.
- **HTML outline (`referenceCaps.htmlOutline`)**: parse with `golang.org/x/net/html` (reject >512 nesting as `reference_rejected`) into `kind "quoted text"` lines in document order. Drop `script`/`style`/`iframe`/`svg`/`form`/`noscript`/`noembed`/`noframes` and hidden elements (`hidden`, `aria-hidden="true"`, winning `display:none`/`visibility:hidden`, closed `dialog`). Keep only alt attributes, strip control/format/private-use/invisible characters (`cleaned`), and truncate at cap.
- **No logging of reference content**: `TestAFailureLogsAnImageByItsLengthAlone`, `TestAReferenceIsNeverLogged`.
- **Single call and one repair (`planCall.run`)**: offer (never force) `propose_page_plan` (`planTool`) with section `type` enum from `adminmcp.Editor.SectionTypes`. Place the HTML outline between `BEGIN`/`END REFERENCE HTML OUTLINE` markers as untrusted data. Validate the returned plan in Go (`planLimits.check`: known fields, valid types, non-empty intent, `BUILDER_REFERENCE_PLAN_MAX_ITEMS`, `..._MAX_FIELD_CHARS`, store section limit) and strip invisible characters (`pagePlan.cleaned`). On failure, run **one** text-only repair (no images) with the errors as the tool result; a second failure or missing plan returns `plan_invalid`. Both calls share `BUILDER_ASSISTANT_TURN_TIMEOUT` and report usage as `builder`.
- **Vision refusal (`reference_unreadable`)**: a `400` from a provider on a request carrying images maps to `reference_unreadable` naming the store's model (`providerRefusedImages`); other statuses (including `422`) or `400` on text-only repair map to `provider_error`.

## Plan-mode quality set (`cmd/plan-eval`, `internal/planeval`)

Run manually (never in CI) on every change to the plan prompt, plan schema, or default model.

- Runs `RunPlan` across providers in `cmd/plan-eval/providers.example.json` (reporting missing keys/models as unmeasured), refusing runs exceeding `-max-calls` before the first call.
- Cases hold `case.json`, images, HTML, and optional expected sections/texts; commit only synthetic cases (`testdata/planeval`). `plan-eval fetch` captures published builder pages via Playwright CLI (pass `-load-storage` with consent accepted), refusing to write inside a git work tree or save images over `MAX_IMAGE_BYTES`.
- Reports per provider: passed first, repaired, refused, errors, section edit distance, text recall, tokens, cost, and unmatched parts for human review.
