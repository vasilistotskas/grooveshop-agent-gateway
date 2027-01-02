---
paths:
  - "internal/adminmcp/builder_*.go"
  - "internal/adminmcp/editor*.go"
  - "internal/adminmcp/pages.go"
  - "internal/builderassistant/**"
  - "internal/django/client_builder.go"
---

# Page-builder tools

Read this before you change a tool that reads or edits a page draft. The same tools serve AI apps on `/mcp/admin` and
the page editor's assistant. The code wins over this page.

| Before you change | Read |
|---|---|
| What is read from the block catalogue: icons, groups, fixed parts, working parts, placement | [builder-catalogue.md](builder-catalogue.md) |
| The draft preview an app shows | [adminmcp-draft-view.md](adminmcp-draft-view.md) |
| Access, scopes, untrusted text | [adminmcp.md](adminmcp.md) |

## The tools

| | Scope | Tools |
|---|---|---|
| Read | `admin:builder:read`, also open to STAFF. `admin:builder:write` is accepted in its place, as in Django | `list_pages`, `get_page`, `list_blocks`, `get_block`, `find_link_targets`, `find_media`, `find_icons`, `get_brand_guide`, `search_store`, `review_summary`, `list_versions` |
| Check | `admin:builder:write`, because Django's `POST /builder/publish/check` is not a safe method. Still annotated `ReadOnly` | `check_page` |
| Write a draft | `admin:builder:write`, ADMIN and OWNER only | `create_page`, `add_section`, `update_section`, `move_section`, `remove_section`, `set_texts`, `set_theme`, `restore_version`, `preview_link` |

- List `review_summary`, and name it in the server's instructions, only while the store has product reviews
  on. The server cache keys on that. Read Django's 404 to a call without a product as reviews switched off.
- **Never publish.** No tool calls a route that publishes, rolls back, schedules or deletes a page
  (`TestNoToolReachesARouteThatPublishes`).
- Never send a builder presence heartbeat.

## Every write names the revision it was made from

- Each draft write requires the model's `revision`, and sends exactly that as `If-Match`. Never replace it with
  the revision just read: that would overwrite someone else's change
  (`TestEveryWriteSendsTheRevisionItWasGiven`).
- `preview_link` sends both `documents` and `revisions`.
- Report a 409 `revision_conflict` once, and never retry it
  (`TestARevisionConflictIsReportedAndNotRetried`).

## Check before you save

- Validate settings against the JSON Schema of the block or theme before any PUT, every generated child
  included (`TestSettingsAreCheckedAgainstTheBlockSchemaFirst`).
- Check a text of another language under that language: `/texts/<pointer>/<language>`.
- A problem's reason, from Django or from a schema check, goes in `detail`, marked untrusted. It can quote
  page copy.

`add_section` takes `blocks` to start a block with its own children. The text of a preset comes from the
editor's labels, which the catalogue does not carry. It refuses:

| Case | Problem | Limit |
|---|---|---|
| More entries than the list may hold, `blocks` included | `too_many_blocks` | The lower of the block's `maxBlocks` and the catalogue's `maxBlocksPerNode`. At the top level, `maxSectionsPerDocument` (`childLimit`) |
| A block nested too deep | `max_depth_exceeded` at `/parent`, or at `/type` for a section | The store's `maxDepth`, or that of a block it goes in (`levelsBelow`) |

## Languages

- A text is required in `base`, where the draft's settings live, and in each overlay that the store serves
  (`requiredLanguages`). `get_page` lists them as `languages`.
- An overlay the store does not serve (`optionalLanguages`) may be written and is never required, because the
  storefront never shows it.
- Any other language is `unknown_locale`.

## `create_page`

It saves the first draft of a new page with `If-Match: "0"`, which creates the document.

- The key is always `page:<slug>`. The theme, the groups and the templates are fixed, so an app never creates
  one.
- The title is required in every language of `requiredLanguages`. It is saved as the page's `seoTitle`, the field
  of the editor's own new-page form.
- First sections are optional, in the shape of `add_section` (`NewSectionIn`, `newSection`). Their problems
  are named `/sections/<i>/…`.
- The result names the page's `path`, its revision and `preview_link`. It makes no preview link itself, because
  the store's open links are capped.
- The editor's assistant does not get this tool: it cannot create a document.

| Refused | By | Answer |
|---|---|---|
| A slug of the wrong shape, or one of the catalogue's `templates` | The gateway, before any save (`customSlug`). Django would accept `page:home`, which the storefront already serves by a route of its own | `invalid` at `/key` |
| An address that a route, a language code or a service already answers | Django, from the catalogue's `reservedSegments` (`page_address_not_served`). **Keep no list of them here** | `invalid` at `/key`, with the key rule as the hint |
| A key in use | Django, 409 | `conflict`, with the page's revision and the way on (`createPageErr`) |
| Too many pages | Django, 400 `invalid_document` | The problem `too_many_pages` |

## A block the store does not offer

A feature that is off takes its blocks out of the store's catalogue, while a stored page may still hold one.

1. On a miss, refetch the catalogue once (`catalogueCache.refresh`).
2. Still missing: `get_page` shows the block as `unavailable`, with none of its copy.
3. Every write on it is refused as `block_not_offered` before the save. Only `remove_section` sends its
   removal.

Django keeps such a stored block, and refuses only an app that adds one (`feature_disabled`).

## One tool layer, two surfaces

Every tool reaches documents, drafts, the catalogue, links and media through the `pages` value of its server's
`surface`.

| | `adminSurface` (`/mcp/admin`) | `editorSurface` (the assistant, `Editor`) |
|---|---|---|
| Credential | The AI app's `Bearer` | The editor's session, `StaffBearer` |
| Catalogue, links, media | Django | Django |
| The document | Django's draft | The turn's copy in memory (`EditorTurn`, through `WithEditorTurn`) |
| Revision | Django's | Starts at 1 and moves by one with each save. A stale one is `revision_conflict` |
| Another document | Any | `not_found` |
| A 404 from Django | Checked against `/agent/staff/me` | Not checked, because the editor has no access switch |
| The brand guide | `get_brand_guide` | Already in the system prompt |

- With a node selected, a save that changes anything outside that node and its children, or moves or removes
  it, is `outside_selection` (`changedOnlyWithin`, `TestTheEditorWritesOnlyInsideTheSelection`).
- No tool of the editor reaches a Django write route (`TestNoEditorToolReachesADjangoWriteRoute`).

The assistant gets these tools:

| Mode | Tools |
|---|---|
| Both | `get_page`, `list_blocks`, `get_block`, `find_link_targets`, `find_media`, `find_icons`, `search_store`, and `review_summary` while reviews are on |
| `change` | Also `add_section`, `update_section`, `move_section`, `remove_section`, `set_texts` |
| `ideas` | Also `offer_ideas`, and no write |

- `offer_ideas` takes one to three versions of the selected node. Each replaces its settings, and its texts in
  the base and every language the store serves (`missing_language` otherwise).
- Each version is applied to its own copy, with the checks of `update_section` and `set_texts`. Nothing is
  offered unless every version is valid.
- `Editor.SectionTypes` gives the plan mode, and the check of a confirmed plan, the top-level sections the
  document may hold, each with its purpose, and the store's limit on sections.
