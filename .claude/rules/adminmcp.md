---
paths:
  - "internal/adminmcp/**"
  - "internal/builderassistant/**"
  - "internal/django/client_staff.go"
  - "internal/django/client_builder.go"
---

# Store-admin MCP server (`/mcp/admin`)

This rule applies when changing `/mcp/admin`, its store-action proxy, its page-builder tools, or the shared editor surface. `internal/adminmcp` must never import `internal/mcpsrv`; shared code lives in `internal/mcptool` and `internal/identity`.

## Access, auth, and staff issuer scopes

- **Feature gate**: `/mcp/admin` is gated on `StoreFeatures.StaffAIAccess` (off by default), never `RequireAgentCommerce` or `customerAccounts`. When off, `RequireStaff` and `/.well-known/oauth-protected-resource/mcp/admin` return `404` (`TestAStoreWithAccessOffServesNothing`).
- **Staff bearer**: `RequireStaff` requires a bearer from Django's staff issuer (bound to the store's primary domain `/mcp/admin`), verifies it via `identity.Verifier` against `/agent/staff/me`, refuses via `identity.Refuse`, and forwards it to `/api/v1/agent/staff/*` and `/api/v1/builder/*`.
- **Scopes from Django (`StaffIssuer`, `issuer.go`)**: read `scopes_supported` from Django's staff issuer RFC 8414 metadata (`django.StaffIssuerScopes` with `X-Forwarded-Host: <STAFF_CONNECT_HOST>`), strip `offline_access` (MCP protected resources must not advertise it), and cache for `5m` (`issuerScopesTTL`). Never hardcode a fallback list: unreadable or empty metadata answers `503` (`TestTheIssuersScopesAreReadOnceAndNeverMadeUp`, `TestAnAnonymousCallIsChallengedWithTheIssuersScopes`). `Scope*` constants name only scopes checked by the gateway's own tools.
- **Role and scope refusals**: refuse missing scopes or disallowed roles before calling Django (`TestAScopeNotGrantedIsRefusedWithoutAskingTheStore`). Map Django `403` to `agent_cannot_publish` if Django returns that code, else `not_allowed`. On Django `404`, re-check `/agent/staff/me` first so a store that turned access off answers `access_off` instead of "no data".
- **Untrusted text**: wrap customer text, page copy, link labels, media alt text, brand guide text, version notes, staff names (`by`/`updatedBy`), and AI app names (`agent`) in `mcptool.Untrusted` (`TestCustomerTextComesBackMarkedUntrusted`, `TestBuilderTextComesBackMarkedUntrusted`).

## Store actions and approval proposals (`actions.go`, `proposals.go`)

Store writes (outside builder drafts) and registry reads live in Django's action registry (`GET /agent/staff/actions`) and require no gateway release to add.

- **Catalogue decoding and caching**: every entry must declare `destructiveHint`, `idempotentHint`, and `readOnlyHint` (`django.StaffAction.UnmarshalJSON` fails otherwise). Skip and log unknown tiers, names colliding with `ownToolNames`, or invalid/non-object schemas. `withActions` caches sets for `5m` (`actionSetTTL`) per store, language, `actionsVersion` (from `/agent/staff/me`), role, and granted scopes opened by that role; `actionCache.drops` prevents an in-flight read from caching a dropped set. Unreadable catalogues fail via `refuseActions` (`401`/`404`/`429`/`503`).
- **Annotations (`actionAnnotations`)**: reads set `ReadOnlyHint: true`, omit `DestructiveHint`, and keep `IdempotentHint`. Writes pass `DestructiveHint` as-is and `IdempotentHint` only in tier A (other tiers create proposals). Only tier C sets `openWorldHint`.
- **Execution and errors**: check the action's scope first, then call once via `handlers.call`:
  - Read (`readOnlyHint: true`): `POST /agent/staff/actions/<name>/read` (`ReadStaffAction`) → `ActionReadOut` (output marked `Untrusted`). Lost answer → `unavailable` with `retryAfter`.
  - Write (`readOnlyHint: false`): `POST /agent/staff/actions/<name>` (`RunStaffAction`) → `ActionOut` (applied output marked `Untrusted`). Lost answer (`5xx`, timeout, dropped connection, unreadable `200`) → `outcome_unknown` (never retry; for non-tier-A, point to the admin's AI Changes list).
  - Django `4xx` refusals keep Django's code via `actionErr` (`scope_not_granted`, `permission_denied`, `unknown_action` which drops the cached set, `400` `fields` as `problems` with `Untrusted` messages, `409` including `too_many_proposals`).
- **Tier B/C proposals**: Django's `202` response (not the listed tier) triggers proposal handling. `/mcp/admin` never approves or declines proposals; staff decide at `adminUrl`.
  - Clients supporting URL elicitation (`elicitation.url` in `req.ClientCapabilities()`) receive `CallToolResult{InputRequests, RequestState}` (SEP-2322) pointing to `adminUrl` with an HMAC-signed `stateSigner` state (key derived from `SIGNING_KEY_ENCRYPTION_KEY`, binding store, person, action, argument digest, proposal ID, and expiry; outlives proposal by 1 day via `stateOutlivesProposal`).
  - Returning calls with a state or input responses never re-run the action; they check `GET /agent/staff/proposals/<id>`. Report done only on `applied`; still waiting after `accept` → `awaiting_approval` (never resend elicitation); still waiting after `decline`/`cancel` → ordinary proposal result with link; declined → `proposal_declined`; expired → `proposal_expired`. Foreign, tampered, or expired states run nothing.
  - Other clients receive the proposal and `adminUrl` with a note that nothing changed yet (never call `ServerSession.Elicit` from a stateless server). `proposal_status` reads any proposal by ID without a scope.

## Page-builder tools

Read tools (`admin:builder:read`, STAFF+): `list_pages`, `get_page`, `list_blocks`, `get_block`, `find_link_targets`, `find_media`, `find_icons`, `get_brand_guide`, `search_store`, `review_summary` (listed only when product reviews are on), `list_versions`, plus `check_page` (requires `admin:builder:write` because Django's `POST /builder/publish/check` is non-safe, while keeping `ReadOnly` annotation). Read tools accept `admin:builder:write` in place of `admin:builder:read`. `review_summary` and `list_reviews` state that verified-purchase status is unknown (`reviewBuyerUnknown`).

Draft-writing tools (`admin:builder:write`, ADMIN/OWNER): `create_page`, `add_section`, `update_section`, `move_section`, `remove_section`, `set_texts`, `set_theme`, `restore_version`, plus `preview_link`.

- **Never publishes**: no tool calls publish, rollback, schedule, delete-page, or presence heartbeat routes (`TestNoToolReachesARouteThatPublishes`). Any new non-builder, non-action write tool requires owner approval first.
- **Revision concurrency**: every draft write requires `revision` and sends it verbatim as `If-Match` (never substituting a freshly read revision); `preview_link` sends `documents` and `revisions`. Report `409` `revision_conflict` once without retrying (`TestEveryWriteSendsTheRevisionItWasGiven`, `TestARevisionConflictIsReportedAndNotRetried`).
- **`create_page` (`builder_create_page.go`)**: accepts only `page:<slug>` (rejects malformed slugs and catalogue `templates` before saving as `invalid` on `/key`; leaves reserved segment checks to Django's `page_address_not_served`), requires title (`seoTitle`) in all `requiredLanguages`, validates optional `sections` (`NewSectionIn`), and saves with `If-Match: "0"`. Maps `409` to `conflict` (`createPageErr`), `too_many_pages` via `invalid_document`, returns `path` and revision without creating a preview link, and is not offered to the editor assistant.
- **Languages**: require `base` plus `overlays ∩ served` (`requiredLanguages`, shown as `languages` on `get_page`). Allow unserved `optionalLanguages` optionally; reject unknown locales as `unknown_locale`. Refuse catalogues missing `base` or `served`.
- **Catalogue and schema validation**: fetch `GET /builder/catalogue` (cached `5m` per schema; refreshed once on `unknown_block_type`/`unknown_block_version`/`block_version_outdated` via `catalogueCache.refresh`; detached fetch ends at `httpmw.UntilShutdown`). Share parsed block definitions (`designCatalogue`) across stores of the same design by content digest (never storefront `hash`), keeping per-store limits and languages in `parsedCatalogue` (`TestStoresOfOneDesignShareOneCatalogue`). Validate settings and generated children against JSON Schema before any `PUT` (`TestSettingsAreCheckedAgainstTheBlockSchemaFirst`), enforce `childLimit` (`too_many_blocks`) and `levelsBelow` (`max_depth_exceeded`). Show `catalogueBlock.Purpose` when present without rejecting catalogues lacking it.
- **Short form (`builder_short_form.go`)**: require `$defs` and `childGroups` (may be empty); `readBlocks` expands `$ref` (`#/$defs/<name>`) and `@<group>` in `children.allowed`, dropping group members absent from the store's blocks. Keep `testdata/fixtures/django/builder_catalogue_short.json` and its test (infrastructure deploy gate depends on it). Refresh snapshots from the sibling storefront with `node scripts/sync-builder-catalogue.mjs`.
- **`list_blocks` grouping**: return sections first and groups by summary (`groups`); expand a group's blocks only when called with `group` (`element` or `@element`), rejecting unknown groups with `unknown_group` (`TestListBlocksGivesSectionsFirstAndAGroupWhenAsked`).
- **Icons (`builder_icons.go`)**: `find_icons` searches `iconSets` (up to 20 results, matching `app/utils/builderIcons.ts` with catalogue `icons` and Greek `labels` prioritized). Validate `format: "builder-icon"` settings against `iconSets` (`unknown_icon` with nearest suggestions, skipping validation if `iconSets` is absent or if the stored draft already holds that icon name). Assert no other `format`.
- **Static parts**: derive static child IDs via `staticPartID` (matching storefront `staticChildId` and Django `static_child_id`, `TestAStaticPartsIdIsDerivedAsTheStorefrontAndDjangoDeriveIt`). `add_section` instantiates them from default presets; `blocks` replaces preset children, never static parts. Allow editing/hiding by ID; refuse `move_section`/`remove_section` on a static part (`static_part`) or child of an unoffered block (`parent_not_offered`) before saving.
- **Anchors (`anchorOf`, `groupAnchors`, `groupAccepts`, `templateAccepts`)**: `parseDesign` appends `groupAnchors` keys to `catalogueBlock.AnchorOf` (failing if a block is missing). Enforce placement (`placementAllowed`, tested against storefront `placement-cases.json`) and surface `anchorOf` in reads, but leave anchor presence/visibility enforcement to Django (`builder/anchors.py`) and map `anchor_missing`/`anchor_hidden`/`anchor_repeated` via `invalidDocumentHint`.
- **Unoffered blocks**: after one catalogue refresh, `get_page` renders blocks absent from the store's catalogue as opaque (`unavailable`), writes refuse with `block_not_offered`, and `remove_section` still allows removal.

## MCP Apps draft view (`draft_view.go`, `draft_view.html`)

- Draft-writing tools and `preview_link` carry `_meta.ui.resourceUri: "ui://admin/draft-preview"` via `draftView` (`nil` on the editor assistant).
- Resource `text/html;profile=mcp-app` sets `_meta.ui.csp.frameDomains` to `storefront.Origin(t.PrimaryHost())` only (inline script/style).
- The view calls only `preview_link`, `list_versions`, and `restore_version` (`TestTheDraftViewCallsOnlyOurDraftTools`), creating a preview link only when the user clicks Show preview (`TestTheDraftViewMakesAPreviewLinkOnlyWhenAsked`). It frames the link only if the host lists that origin in `hostCapabilities.sandbox.csp.frameDomains`, else uses `ui/open-link`.
- **Keep** sends `ui/update-model-context` without calling a tool. **Undo** (offered only after content writes whose revision moved, never after `restore_version` or when `hostContext.toolInfo` is absent) checks that the newest version is an app checkpoint and calls `restore_version` with the write's revision as `If-Match`.

## Shared editor surface (`editor.go`, `pages.go`)

`POST /builder/assistant` runs the same page tools through `editorSurface` (`Editor`) instead of `adminSurface`:

- Reads (catalogue, links, media, store search, review summary) call Django with `StaffBearer`.
- Document reads and draft saves operate on the in-memory `EditorTurn` (starting at revision `1`, incrementing by `1`, returning `revision_conflict` on stale revision, `not_found` for other documents, and `outside_selection` via `changedOnlyWithin` if anything outside `nodeId` changes).
- `ideas` mode replaces writes with `offer_ideas` (1–3 variants validated in all `requiredLanguages`). No editor tool reaches a Django write route (`TestNoEditorToolReachesADjangoWriteRoute`, `TestTheEditorWritesOnlyInsideTheSelection`), and `404`s do not re-check `/agent/staff/me`. `Editor.SectionTypes` supplies section types, purposes, and limits to plan mode.

## How to add a staff tool

1. **Read tool** (`internal/adminmcp/server.go`): register with `mcptool.Add` + `mcptool.ReadOnly`, gate through `handlers.call` with its scope, call `/api/v1/agent/staff/*` or `/api/v1/builder/*`, and wrap untrusted text with `mcptool.Untrusted`.
2. **Draft-writing builder tool**: use `mcptool.Adds` or `mcptool.Changes`, gate on `ScopeBuilderWrite`, validate against `GET /builder/catalogue`, send caller `revision` as `If-Match` (no 409 retry, no publish/schedule/delete). Any other non-action write tool needs owner approval first.
3. **Store action**: declare in Django's action registry — no gateway code required.

Guards: `TestEveryToolReadsOrWritesADraft`, `TestNoToolReachesARouteThatPublishes`, `TestEveryWriteSendsTheRevisionItWasGiven`, `TestARevisionConflictIsReportedAndNotRetried`, `TestSettingsAreCheckedAgainstTheBlockSchemaFirst`, `TestAScopeNotGrantedIsRefusedWithoutAskingTheStore`, `TestCustomerTextComesBackMarkedUntrusted`, `TestBuilderTextComesBackMarkedUntrusted`, `TestToolOutputsListNothingAsEmptyArrays`.
