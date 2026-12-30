---
paths:
  - "internal/adminmcp/**"
  - "internal/builderassistant/**"
  - "internal/django/client_staff.go"
  - "internal/django/client_builder.go"
---

# Store-admin MCP server (`/mcp/admin`)

Loads when working on the staff server. It must not import
`internal/mcpsrv`: what the two servers share lives in
`internal/mcptool` and `internal/identity`. The code wins over this page.

- `internal/adminmcp` — `/mcp/admin`, a separate MCP server with its own
  tools and middleware. It is not behind `tenant.RequireAgentCommerce`:
  its gate is the store's `staffAiAccess` feature
  (`StoreFeatures.StaffAIAccess`), off by default because what the
  app reads goes to its provider. Without it `RequireStaff` and the
  resource metadata answer 404 (`TestAStoreWithAccessOffServesNothing`),
  and a store without customer accounts still serves its staff. `RequireStaff` refuses a call without a staff
  bearer (401 + RFC 9728 challenge naming every scope the staff issuer
  offers and `/.well-known/oauth-protected-resource/mcp/admin`, whose
  `scopes_supported` is the same list), verifies one against
  Django `/agent/staff/me` (`identity.Verifier`, refused through
  `identity.Refuse`) and
  forwards it to `/api/v1/agent/staff/*` and `/api/v1/builder/*`, which check
  the scope, the role and the team on every call. A scope not granted or not
  open to the role is refused before Django is asked; a 403 from Django is
  reported as `agent_cannot_publish` when Django's code is
  `agent_cannot_publish`, else `not_allowed` here (the person needs to know
  it is their role), unlike `/mcp`; a store action's refusals keep
  Django's own code (below). A 404 is checked against
  `/agent/staff/me` first, so a store that switched access off answers
  `access_off`, never "no data".
  Customer-written text, page copy, link labels, media alt text, brand guide
  text, version notes, staff names (`by` / `updatedBy`) and an AI app's name
  (`agent`) come back as `{untrusted: true, source, text}` (`mcptool.Untrusted`). Staff tokens
  come from Django's staff issuer, never the store's own (that one signs in
  customers), and are bound to the store's `/mcp/admin` on its primary
  domain.
- **The scopes a client asks for are Django's** (`StaffIssuer`,
  `issuer.go`): the staff issuer's RFC 8414 metadata's
  `scopes_supported` (Django's `STAFF_CLIENT_SCOPES`) less
  `offline_access`, which a protected resource SHOULD NOT name (a refresh
  token is no resource requirement; the client adds it itself when the
  issuer lists it: MCP 2026-07-28, basic/authorization, "Refresh
  Tokens"), read in the cluster from the root of `DJANGO_BASE_URL`'s
  host with `X-Forwarded-Host: <STAFF_CONNECT_HOST>`
  (`django.StaffIssuerScopes`) and kept 5 minutes (`issuerScopesTTL`). The
  gateway holds no list: a scope Django adds is asked for with no gateway
  release. Unreadable or empty (`offline_access` alone included), the
  challenge and the metadata answer 503,
  never a list made up here (`TestTheIssuersScopesAreReadOnceAndNeverMadeUp`,
  `TestAnAnonymousCallIsChallengedWithTheIssuersScopes`). The
  `Scope*` constants name only the scopes the gateway's own tools check.
  allauth fixes a token's scopes at consent, so a person connected before
  a scope was added connects again to grant it.
- **The store's actions** (gateway#275, gateway#287, django#986,
  `actions.go`): every write beside the builder's drafts and every
  registry read is declared once in Django's action registry (its
  `docs/agent-actions.md`); the server lists each action
  `GET /agent/staff/actions` returns for the token as a tool, so a new
  action is a Django-only change. The tool is the action's name, Django's
  title and description (in the request's language), its `inputSchema`
  as Django wrote it (JSON Schema 2020-12, resolved first as the SDK
  resolves it; the SDK checks the arguments against it), and the hints
  only Django knows, `destructiveHint`, `idempotentHint` and
  `readOnlyHint`, all three required on every entry (an entry without one
  fails the catalogue's decode, `django.StaffAction.UnmarshalJSON`: a
  hint read as false where none was sent would misstate what the action
  does or which route it runs on). A read sets `ReadOnlyHint: true`,
  omits `DestructiveHint` (`*bool` with `omitempty`; meaningful only when
  `ReadOnlyHint` is false) and keeps Django's `IdempotentHint` (a plain
  `bool` in the SDK without `omitempty`); a write passes Django's
  destructive hint as it is and its idempotent hint only in tier A (each
  call of another tier adds a proposal); `openWorldHint` follows the tier,
  C alone reaching people outside the store (`actionAnnotations`). A call goes through `handlers.call` with the
  action's scope (refused before Django is asked), then:
  - for a read (`readOnlyHint` true), `POST /agent/staff/actions/<name>/read`
    once with the arguments as given (`django.ReadStaffAction`),
    answering `ActionReadOut` (action and the action's output as JSON
    text marked `mcptool.Untrusted`, with no state or change record);
  - for a write (`readOnlyHint` false), `POST /agent/staff/actions/<name>`
    once with the arguments as given (`django.RunStaffAction`), answering
    `ActionOut` (action, state, the change's record id, and for an applied
    change the action's output as JSON text marked `mcptool.Untrusted`:
    the store's data can hold text anyone wrote).
  Django's refusals, its 4xx answers, keep its code and detail
  (`actionErr`) on both routes: `scope_not_granted` (connect again),
  `permission_denied` (the role), `unknown_action` (drops the set the
  request was served from), a 400's `fields` as problems at their JSON
  pointers with the message marked untrusted (the detail is then a fixed
  sentence, never the messages again unmarked), a 409's code; a 401 or
  429 as `upstreamErr`. Any other failure once a write was sent (a
  timeout, a dropped connection, a 5xx, a 200 that cannot be read) is
  `outcome_unknown`: Django commits a change before it writes the answer,
  so the hint says to check the store before calling again, never to
  retry; for a listed tier other than A it says the change may be waiting
  as a proposal, which reading the item does not show, and names the
  admin's AI Changes list. For a read, nothing changed, so a lost answer falls through to
  `upstreamErr`'s ordinary `unavailable` error with `retryAfter`. A write
  run Django neither applied nor proposed is never reported as done.
  - **What is listed**: `withActions` reads the set before the SDK picks
    the request's server, so `serverCache` keys a server on the set too
    (the catalogue's version and the names). The set is cached per store,
    language, `actionsVersion` (from `/agent/staff/me`, which the verifier
    already reads), role and the scopes the token holds and the role opens,
    which decide what Django lists, for 5 minutes (`actionSetTTL`: a store
    feature an action needs is not in the key). A drop during a read keeps
    that read out of the cache (one counter, `actionCache.drops`). A
    catalogue that cannot be
    read is refused as an unverifiable token is (`refuseActions`: 401
    challenge, 404, 429, else 503).
  - **A tier B or C action waits for a person** (gateway#285, django#987,
    `proposals.go`): Django runs nothing and answers 202 with a proposal,
    its expiry and `adminUrl`, where someone on the store's team who holds
    the action's permission approves or declines it in their own signed-in
    admin. This server has no route to
    decide it. Django's answer, not the listed tier, picks the flow. An
    entry of a tier this server does not know is left out and logged, as is
    one named like one of the server's own tools (`ownToolNames`) or whose
    schema is not an object or does not resolve.
    - **A client that opens links** (`elicitation.url` in the call's
      `req.ClientCapabilities()`, so protocol 2026-07-28; forms only is not
      enough) is answered `CallToolResult{InputRequests, RequestState}`
      (SEP-2322): one URL-mode request to the plain admin page, never signed
      in for anyone, with a message in the store's language.
    - **The request state** is the proposal's id, its expiry and an HMAC
      over them and the store, the person, the action and a digest of the
      arguments (`stateSigner`), as MCP 2026-07-28 (basic/patterns/mrtr,
      server requirements) asks of a state that decides what is answered.
      The key is derived from `SIGNING_KEY_ENCRYPTION_KEY`
      (`Deps.StateSecret`), which every pod shares. A state replayed or
      mixed up with another call's reads and runs nothing. It outlives its
      proposal by a day (`stateOutlivesProposal`), so a change approved in
      time, or one that lapsed, is answered by Django when the call comes
      back late; past that it reads and runs nothing.
    - **The call that comes back** carries a state or input responses (this
      server never asks for input without a state) and never runs the
      action again, whatever its tier is by then: it reads
      `GET /agent/staff/proposals/<id>`. Only `applied` is reported as
      done. Still waiting after `accept` (which only says the link was
      opened) is `awaiting_approval`; the request is not sent again, Claude
      would show it twice with no explanation. Still waiting after
      `decline` or `cancel` is the ordinary proposal result with the link:
      a client also answers so when it cannot show the request (a link with
      an `xn--` host in Claude's chat, a run with nobody there:
      claude.com/docs/connectors/building/elicitation). Declined in the admin
      is `proposal_declined`, undecided in time `proposal_expired`. A
      proposal that cannot be read is named in the hint, so it is not
      proposed twice; one the store says is not this connection's sends the
      person to the admin's list (an app connected again is another app).
    - **Every other client** gets the proposal and the link as the result,
      with a `note` that nothing has changed yet.
      `ServerSession.Elicit` is refused on 2026-07-28 and cannot reach a
      2025-11-25 client from a stateless server (gateway#275).
    - `proposal_status` reads a proposal by id, in any client, with no scope
      of its own.
    - 409 `too_many_proposals` says to decide the waiting changes first.
      A lost answer to the run stays `outcome_unknown`.
  - Guards: `TestTheStoresActionsAreListedAsTools`,
    `TestACatalogueEntryThisServerCannotServeIsNotListed`,
    `TestAnActionsHintsAreDjangos`, `TestAnActionWithoutAHintIsNotDecoded`,
    `TestATokenWithoutTheActionsScopeIsNeverServedAnotherTokensSet`,
    `TestAnActionsScopeNotGrantedIsRefusedFirst`,
    `TestAnActionRunsThroughDjangoWithItsArguments`,
    `TestAReadActionRunsOnTheReadRouteWithItsArguments`,
    `TestDjangosRefusalsOfARunArePassedOn`,
    `TestDjangosRefusalsOfAReadActionArePassedOn`,
    `TestARunWhoseAnswerWasLostIsOutcomeUnknown`,
    `TestAReadActionWhoseAnswerWasLostIsUnavailable`,
    `TestActionSetsAreCachedPerStoreVersionRoleAndScopes`,
    `TestTheActionSetKeyCountsOnlyScopesTheRoleOpens`,
    `TestASetDroppedWhileReadIsNotKept`,
    `TestACatalogueThatCannotBeReadIsRefused`,
    `TestAnActionThatWaitsForAPersonIsListed`,
    `TestAProposalIsApprovedOnTheAdminPage`,
    `TestAWaitingProposalNamesWhereItWaits`,
    `TestAClientThatCannotOpenLinksGetsTheProposal`,
    `TestAProposalWithoutAPageIsNotReportedAsDone`,
    `TestTooManyWaitingProposalsSaysWhatToDo`,
    `TestAProposalThatCannotBeReadIsNamed`,
    `TestALostAnswerToAProposalPointsAtTheAdminList`,
    `TestAProposalOfAnotherConnectionIsNotSentToItsStatus`,
    `TestAForeignRequestStateRunsNothing`,
    `TestAnExpiredRequestStateNamesItsProposal`,
    `TestARequestStateHoldsForItsCallAlone`,
    `TestInputResponsesWithoutAStateRunNothing`,
    `TestProposalStatusReadsAProposal`,
    `TestAnAppProposesAChangeToAPublishedPost` (real stack, including
    the admin's decision and a link opened while the proposal waits).
- **Draft-writing page-builder tools** (owner approved 2026-11-26): the
  store-admin server serves read tools (`admin:builder:read`, STAFF may read:
  `list_pages`, `get_page`, `list_blocks`, `get_block`, `find_link_targets`,
  `find_media`, `find_icons`, `get_brand_guide`, `search_store`, `review_summary`
  (listed, and named in the server's instructions, only while the store has
  product reviews on: the server cache keys on it; Django's 404 to a call
  without a product is read as reviews switched off),
  `list_versions`;
  `review_summary` and `list_reviews` get no `isVerifiedPurchase` from
  Django (only the public product reviews carry it), so both descriptions
  say a review is never to be called a verified purchase
  (`reviewBuyerUnknown`), and the editor's prompt says it too;
  except `check_page` which checks `admin:builder:write` because Django's
  `POST /builder/publish/check` is not a safe method while keeping its
  `ReadOnly` annotation) and draft-writing tools (`admin:builder:write`,
  ADMIN/OWNER only; `create_page`, `add_section`, `update_section`,
  `move_section`, `remove_section`, `set_texts`, `set_theme`,
  `restore_version`, plus `preview_link`).
  - **A new page** (`create_page`, gateway#274, `builder_create_page.go`):
    its key (always `page:<slug>`: the theme, groups and templates are
    fixed, never created by an app, and `template:*` is refused), its title in every language a text is
    owed in (`requiredLanguages`; written as the page's `seoTitle`, the
    editor's new-page form's own field) and optionally first sections in
    `add_section`'s shape (`NewSectionIn`, one `newSection` for both,
    checked against the catalogue; their problems are named
    `/sections/<i>/...`). It saves the first draft through the draft
    endpoint with `If-Match: "0"` (Django's `NEW_DOCUMENT_REVISION`),
    which creates the document. Django's answers, read from its code
    (`builder/services/drafts.py`): a key in use is a 409
    `revision_conflict`, reported as `conflict` with the page's revision
    and the way on (`createPageErr`); the page limit is a 400
    `invalid_document` whose problem is `too_many_pages`. **A page's
    address**: the storefront serves a published `page:<slug>` at
    `/<slug>`, unless a route, a language code or a service already
    answers it. Which those are is Django's to say, from the catalogue's
    `reservedSegments` (`Catalogue.serves_page`): a 400 `invalid_document`
    whose problem is `page_address_not_served`, reported at `/key` with
    the key rule as the hint. The gateway holds no list of them. It refuses
    itself, before any save, only a slug of the wrong shape and one of the
    catalogue's `templates` (`customSlug`): Django takes `page:home`, a
    page type the storefront already serves by a route of its own. Both are `invalid` on
    `/key`, and the result always names `path`. The
    result does not make a preview link (the draft view makes one on
    demand, and the store's open links are capped): it names
    `preview_link` and the revision. Not offered to the editor's
    assistant, which cannot create a document. Guards:
    `TestCreatePage*`, `TestAnAppCreatesAPageAsADraft` (real stack).
  - **A block's purpose** (gateway#280): the storefront's `defineBlock`
    requires a `purpose` per block (what it looks like and when to use
    it), which the catalogue carries and Django passes on;
    `catalogueBlock.Purpose` decodes it and `list_blocks` and `get_block`
    show it (so does the editor's assistant, which runs the same tools).
    The gateway never refuses a block without one: a catalogue from before
    that release carries none and the tools omit the field; the storefront
    enforces it. Guards: `TestBlocksShowTheirPurpose`,
    `TestABlockWithoutAPurposeShowsNone`.
  - **Languages**: a text is written in `base` (where the draft's settings
    live) and in each overlay the store serves (`overlays` ∩ `served`,
    `parsedCatalogue.requiredLanguages`); `get_page` lists them as
    `languages`. An overlay the store does not serve (`optionalLanguages`)
    may be written, never required: the storefront never shows it. A
    language in neither is `unknown_locale`. A catalogue without `base` or
    with no `served` language is refused (`parseCatalogue`).
  - **Never publishes**: no tool calls a publish, rollback, schedule or
    delete-page route (`TestNoToolReachesARouteThatPublishes`). A person
    publishes in the editor.
  - **Revision concurrency**: every draft write requires the model's
    `revision` and sends it verbatim as `If-Match` (never substituting the
    revision just read); `preview_link` sends both `documents` and
    `revisions`. A 409 `revision_conflict` is reported once and never retried
    (`TestEveryWriteSendsTheRevisionItWasGiven`,
    `TestARevisionConflictIsReportedAndNotRetried`).
  - **Catalogue and schema check**: block definitions and limits come from
    Django `GET /builder/catalogue` (cached in memory per schema for 5 min,
    dropped on `unknown_block_type` / `unknown_block_version` /
    `block_version_outdated`). The stores of one design hold one parsed
    catalogue (`designCatalogue`, gateway#320), found by a digest of the
    whole content, never by the storefront's `hash`, which is the same for
    a store Django left blocks out for; limits and languages stay each
    store's (`parsedCatalogue`). Guards:
    `TestStoresOfOneDesignShareOneCatalogue`,
    `TestStoresReadAtOnceShareOneCatalogue`. Settings are validated against the block's or
    theme's JSON Schema before any PUT (`TestSettingsAreCheckedAgainstTheBlockSchemaFirst`),
    every generated child included, and an overlay language's text is checked
    under that language (`/texts/<pointer>/<language>`). `add_section` takes
    `blocks` to start a block with its own children, because a preset's text
    comes from the editor's labels, which the catalogue does not carry. It
    refuses an entry past its list's limit (`too_many_blocks`), and
    `blocks` longer than it: a block's own `maxBlocks` and the catalogue's
    `maxBlocksPerNode`, whichever is lower, or `maxSectionsPerDocument` at
    the top (`childLimit`); and a block that would nest deeper than the
    store's `maxDepth`, or than the `maxDepth` of a block it goes in
    (`levelsBelow`, problem `max_depth_exceeded` at `/parent`, or at
    `/type` for a section). The
    shared catalogue fetch outlives a caller that gives up but ends at the
    shutdown cut (`httpmw.UntilShutdown`).
  - **Icons** (gateway#326, `builder_icons.go`): an icon setting's schema
    says `format: "builder-icon"`, and the names are the catalogue's
    `iconSets` (`{set: [names]}`, the name `i-<set>-<name>`), too many for
    any answer or prompt. `find_icons` searches them by words and answers at
    most 20, by the search rule of the editor's picker (the storefront's
    `app/utils/builderIcons.ts`): the catalogue's `icons`, the ones a shop
    usually takes, first among equals, and found by their `labels` too,
    which is where Greek comes from. A query may also be a whole name
    (`i-<set>-truck`, or `<set>:truck`), any punctuation parts its words,
    and a set's name is no word of its icons. The older and the retired
    names of a set are offered and accepted: `iconSets` lists them
    unmarked, so they stay offered until the catalogue marks them.
    `get_block` says to find the name with `find_icons`. Every settings
    check holds an icon setting to the sets, whole name, through a schema
    vocabulary of its own (no other `format` is asserted): `unknown_icon`
    at the setting, with the nearest names by Django's rule
    (`builder/icons.py`). As Django does, a text without the shape of a name
    is `invalid_settings` alone, a catalogue without `iconSets` checks
    nothing, and a name the stored draft holds is left alone wherever it is
    put (`pages.readDraft`): on `/mcp/admin` the draft just read, for the
    editor's assistant the copy as the turn started. Guards:
    `TestAnIconNoSetHasIsRefusedBeforeTheSave`,
    `TestAnIconThePageHoldsIsLeftAlone`,
    `TestAnIconTheTurnStartedWithStaysAllowed`, `TestANewBlocksIconIsChecked`,
    `TestAnIdeasIconIsChecked`, `TestACatalogueWithoutIconSetsChecksNoName`,
    `TestNoOtherFormatIsAsserted`, `TestASearchFindsIconsByWords`,
    `TestAnIconSettingSaysWhereItsNamesAre`.
  - **The short form** (storefront#891, `builder_short_form.go`): a
    catalogue writes a shape many settings share once, under `$defs`
    (`{"$ref": "#/$defs/<name>"}` in a block's schema), and a list of
    block types once, under `childGroups` (`@<name>` in
    `children.allowed`). `readBlocks` writes both out, so settings are
    checked against, and `get_block` shows, the whole schema, and
    `Children.Allowed` is the whole list. Both keys are required (empty
    where nothing is shared); a catalogue without one, a name that stands
    for nothing and a `$ref` in any other place break the catalogue, as in
    Django (`builder/short_form.py`), with one difference: a group's member
    that is not among the blocks is one Django left out for this store, so
    it is neither listed nor allowed. The deploy gate
    (grooveshop-infrastructure, `scripts/check-api-contract.py`) lets a
    storefront with this form out only beside a gateway release that
    carries `testdata/fixtures/django/builder_catalogue_short.json`: keep
    that file where it is, with the test that reads it. Refresh the full
    snapshot and placement cases with `node scripts/sync-builder-catalogue.mjs`
    from the sibling storefront checkout. The smaller Django sample is a
    hand-recorded subset for individual tool tests. Guards:
    `TestTheStorefrontsCatalogueIsWrittenOut`,
    `TestANameThatStandsForNothingBreaksTheCatalogue`,
    `TestAGroupsMemberTheStoreLacksIsNeitherListedNorPlaced`.
  - **`list_blocks` gives sections first**: the sections the page may
    hold and what goes in them (fixed parts included), a group only by its
    name in `children.allowed` and in `groups` (name, count, purpose), and
    a group's own blocks when called with `group` (`element`, or `@element`
    as `children.allowed` shows it). So its answer does not grow with the
    elements. An unknown group is refused `unknown_group`,
    naming those there are. Guard:
    `TestListBlocksGivesSectionsFirstAndAGroupWhenAsked`.
  - **Static parts** (gateway#249): a block whose catalogue entry has
    `static` (`slot: blockType`, `catalogueBlock.Static`) holds one child
    of that type per slot, under a derived id (`staticPartID`:
    `<parentId>-<slot>` while it fits 64 characters, else the parent id's
    FNV-1a 64 as 16 hex digits then `_<slot>`, the storefront's
    `staticChildId` and Django's `static_child_id`, held to their shared
    vector in `TestAStaticPartsIdIsDerivedAsTheStorefrontAndDjangoDeriveIt`).
    `add_section` makes them with the block, each from its own default
    preset (`instantiateBlock`), and `blocks` replaces the preset's
    children, never the parts, which count towards the limit, as Django
    counts them. `get_block` lists them as `parts`; `get_page`, and a
    section a write answers, show each part among the section's blocks
    with its `slot`. A part is changed and hidden (`disabled`) by its id, and
    `move_section` / `remove_section` refuse it, problem `static_part` at
    `/id`, before any save (`refuseStaticPart`; Django would answer
    `static_child_missing` to a removal); moving or removing its section
    carries it. The editor's prompt says the same. A child of a block the
    store does not offer may be such a part, which the catalogue then no
    longer names, so moving or removing it alone is refused too, problem
    `parent_not_offered`, naming the parent, which can be removed as a
    whole.
  - **Working parts of pages and groups** (gateway#313, #331). The
    catalogue gives page names in each block's `anchorOf`. `parseDesign`
    appends the document keys from `groupAnchors` (such as `group:footer`)
    to `catalogueBlock.AnchorOf` and refuses a missing block. The store's
    header and footer appear on every page. Each document keeps its own
    working part exactly once, at the top level and shown. It may move.
    `groupAccepts` lets a group take extra sections alongside its own
    without restricting those sections to groups. `templateAccepts` lists
    all a page type takes beside its anchor (`message`), so every other
    section is refused there. A name in these lists without a block is one
    whose feature the store has off.
    `get_page`, `list_blocks` and `get_block` show `anchorOf`, and the
    tools' descriptions and the editor's prompt say what it means. The rule
    is Django's alone (`builder/anchors.py`): no tool refuses first, so
    there is no second copy to drift. Django's `anchor_missing`,
    `anchor_hidden` and `anchor_repeated` come back with its reason and
    what to do instead (`invalidDocumentHint`). The editor's copy never
    reaches Django: there the prompt states the rule, and the storefront's
    editor offers no change that breaks a page's (storefront#835; the
    header's and the footer's: storefront#962). The anchor
    goes on its page under either key, `template:contact` and
    `page:contact` (`placementAllowed`, held to the storefront's
    `placement-cases.json`). No tool starts a template's first draft
    (`create_page` takes only `page:` keys); one that ever does starts from
    the catalogue's `templateDefaults`, which holds the anchor. Guards:
    `TestAPagesWorkingPartIsNamed`,
    `TestGroupWorkingPartsAreNamed`, `TestGroupRulesExtendTheBlocksPageRules`,
    `TestFreeSectionAboveTheFooterOnlyWhereAccepted`,
    `TestAPageTypeThatListsItsSectionsTakesNoOther`,
    `TestAnAcceptedSectionTheStoreLacksIsNoFault`,
    `TestMissingGroupAnchorBreaksTheCatalogue`,
    `TestDjangosRefusalToRemoveTheWorkingPartSaysWhatToDo`,
    `TestTheWorkingPartsHintFollowsDjangosCodes`,
    `TestListBlocksFollowsPlacement`,
    `TestAnAppKeepsThePagesWorkingPart` (real stack).
  - **A block the store does not offer** (its feature off, so Django's
    catalogue leaves it out): after one refetch, `get_page` shows it opaque
    (`unavailable`, none of its copy) and every write on it is refused
    `block_not_offered` before the save; `remove_section` sends its removal.
    Django keeps such a stored block and refuses only an app introducing
    one (`feature_disabled`, django#873).
    A miss refetches the catalogue once per cached catalogue
    (`catalogueCache.refresh`), in every tool that looks a block up, and
    concurrent fetches for one store share one request.
  - The read tools take `admin:builder:write` in place of
    `admin:builder:read`, as Django's builder access does. A problem's
    reason from Django or a schema check comes back as `detail`, marked
    untrusted (it can quote page copy).
  - **No presence**: the gateway never sends builder presence heartbeats.
  - **The draft view** (MCP Apps, `io.modelcontextprotocol/ui`, spec
    2026-01-26, `draft_view.go`, `draft_view.html`): the tools that change
    or share a draft (`preview_link`, `create_page`, the six content writes
    and `restore_version`) carry `_meta.ui.resourceUri` `ui://admin/draft-preview`,
    visibility left at the default (model and app), through the surface's
    `draftView` (nil on the editor's servers, which serve no view). The
    resource is `text/html;profile=mcp-app`, and its `resources/read`
    `_meta.ui.csp` declares one origin, the store's primary domain
    (`storefront.Origin(t.PrimaryHost())`, where `preview_link` builds the
    share link) as `frameDomains`, and nothing else: the view's script and
    style are inline. A client without MCP Apps ignores the `_meta` and reads
    the same results as before. A client on protocol 2025-11-25 or earlier
    states its capabilities only in `initialize`, which a stateless server
    never sees (one on 2026-07-28 states them on every call,
    `req.ClientCapabilities()`), so the tools always carry it, which the
    spec allows ("Resource Discovery", text-only fallback). The view calls only
    `preview_link`, `list_versions` and `restore_version`
    (`TestTheDraftViewCallsOnlyOurDraftTools`), and calls `preview_link` only
    when the person presses Show preview
    (`TestTheDraftViewMakesAPreviewLinkOnlyWhenAsked`) so edits never use up
    the store's open preview-link cap. It frames the share link only
    when the host lists that origin in `hostCapabilities.sandbox.csp.frameDomains`,
    else offers it through `ui/open-link`: claude.ai frames no nested iframe
    today (anthropics/claude-ai-mcp#40), and the storefront's share-preview
    page lets any https page frame it (`frame-ancestors https:`, no
    `X-Frame-Options`, storefront#539).
    **Keep** calls nothing: the draft stays a draft, and the view tells the
    model through `ui/update-model-context`. **Undo** is offered after a content
    write whose revision moved (Django leaves the draft it replaced as the
    version before the app's own): it reads `list_versions`, refuses unless the
    newest is an app's checkpoint, and restores the one before it with the
    write's revision as `If-Match`, so a save since is a `revision_conflict`,
    never undone. Undo is not offered after `restore_version` (a restore of
    what the draft held records no version) or when the host names no tool
    (`hostContext.toolInfo`).
  - Any other write the gateway itself would serve, outside page-builder
    drafts and the store's actions, still needs the owner's approval first
    (`grooveshop-docs/src/dev/flows/staff-mcp.md`).
- **The page editor's assistant** (`POST /builder/assistant`,
  `.claude/rules/builder-assistant-sse.md`) runs the same page tools, one
  tool layer: every tool reaches documents, drafts, the catalogue, link
  targets and media through a `pages` value its server's `surface` gives
  it. On `/mcp/admin` (`adminSurface`) that is Django with the AI app's
  `Bearer`. For the assistant (`Editor`, `editorSurface`) the catalogue,
  link and media reads go to Django with the editor's `StaffBearer`
  session, while the edited document is the turn's copy (`EditorTurn`, on
  the bridge's context through `WithEditorTurn`): `get_page` reads it, and
  a draft save is checked by the tools exactly as on `/mcp/admin`, then
  replaces it and moves its revision by one (it starts at 1), a stale
  revision answered `revision_conflict`. Another document is `not_found`.
  With a node selected, a save that changes anything outside it and its
  children, or moves or removes it, is refused `outside_selection`
  (`changedOnlyWithin`). Offered: `get_page`, `list_blocks`, `get_block`,
  `find_link_targets`, `find_media`, `find_icons`, `search_store`,
  `review_summary` (offered only while the store has product reviews on), and
  in `change` mode
  `add_section`, `update_section`, `move_section`, `remove_section`,
  `set_texts` (the editor reads the store's brand guide from its system
  prompt instead of calling `get_brand_guide`); in
  `ideas` mode `offer_ideas` instead of the writes, which applies 1 to 3
  versions of the selected node (settings replaced, texts in the base
  and every language the store serves, `missing_language` otherwise) each to its
  own copy with `update_section`'s and `set_texts`' checks and offers them only when all are valid. No tool there reaches a
  Django write route (`TestNoEditorToolReachesADjangoWriteRoute`,
  `TestTheEditorWritesOnlyInsideTheSelection`). A 404 there is not
  checked against `/agent/staff/me`: the editor has no access switch.
  `Editor.SectionTypes` answers the assistant's plan mode (and the check of
  a confirmed plan) the top-level section types the turn's document may
  hold, with each block's `purpose`, and the store's limit on sections.

## How to add a staff tool

Each step names the guard that fails when it is skipped.

**A staff tool** (`internal/adminmcp/server.go`): `mcptool.Add` with
`mcptool.ReadOnly`, called through `handlers.call` with its read scope
(refused before Django is asked), against a route under
`/api/v1/agent/staff/*` or `/api/v1/builder/*`; customer-written text,
page copy, link labels, media alt text and brand guide text come back
`mcptool.Untrusted`.
**A draft-writing builder tool** (approved by the owner, 2026-11-26; `create_page` is the one that makes a document, against `If-Match: "0"`):
`mcptool.Adds` or `mcptool.Changes`, gated on `ScopeBuilderWrite`,
validating against the store's `GET /builder/catalogue` schema before
sending `If-Match` with the caller's revision (never retrying 409, never
calling a publish/schedule/delete route). Any other write tool needs the
owner's approval first. Guards: `TestEveryToolReadsOrWritesADraft`,
`TestNoToolReachesARouteThatPublishes`,
`TestEveryWriteSendsTheRevisionItWasGiven`,
`TestARevisionConflictIsReportedAndNotRetried`,
`TestSettingsAreCheckedAgainstTheBlockSchemaFirst`,
`TestAScopeNotGrantedIsRefusedWithoutAskingTheStore`,
`TestCustomerTextComesBackMarkedUntrusted`,
`TestBuilderTextComesBackMarkedUntrusted`, the admin
`TestToolOutputsListNothingAsEmptyArrays`.
**A store action** needs no gateway code: it is declared in Django's
action registry, and the server lists it from the catalogue (above).
