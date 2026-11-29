---
paths:
  - "internal/adminmcp/**"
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
  bearer (401 + RFC 9728 challenge naming every scope in `Scopes` and
  `/.well-known/oauth-protected-resource/mcp/admin`), verifies one against
  Django `/agent/staff/me` (`identity.Verifier`, refused through
  `identity.Refuse`) and
  forwards it to `/api/v1/agent/staff/*` and `/api/v1/builder/*`, which check
  the scope, the role and the team on every call. A scope not granted or not
  open to the role is refused before Django is asked; a 403 from Django is
  reported as `agent_cannot_publish` when Django's code is
  `agent_cannot_publish`, else `not_allowed` here (the person needs to know
  it is their role), unlike `/mcp`. A 404 is checked against
  `/agent/staff/me` first, so a store that switched access off answers
  `access_off`, never "no data".
  Customer-written text, page copy, link labels, media alt text, version notes
  staff names (`by` / `updatedBy`) and an AI app's name (`agent`) come back as
  `{untrusted: true, source, text}` (`mcptool.Untrusted`). Staff tokens
  come from Django's staff issuer, never the store's own (that one signs in
  customers), and are bound to the store's `/mcp/admin` on its primary
  domain.
- **Draft-writing page-builder tools** (owner approved 2026-11-26): the
  store-admin server serves read tools (`admin:builder:read`, STAFF may read,
  except `check_page` which checks `admin:builder:write` because Django's
  `POST /builder/publish/check` is not a safe method while keeping its
  `ReadOnly` annotation) and draft-writing tools (`admin:builder:write`,
  ADMIN/OWNER only; `add_section`, `update_section`, `move_section`,
  `remove_section`, `set_texts`, `set_theme`, `restore_version`, plus
  `preview_link`).
  - **Release ordering**: `preview_link` sends `revisions`, which Django
    checks from #857 on, and the tools read the builder's languages from
    `GET /builder/catalogue` (`languages: {base, overlays}`), a Django
    change that ships after #857. The gateway release waits for both in
    production; the API contract check refuses it before.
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
    `block_version_outdated`). Settings are validated against the block's or
    theme's JSON Schema before any PUT (`TestSettingsAreCheckedAgainstTheBlockSchemaFirst`),
    every generated child included, and an overlay language's text is checked
    under that language (`/texts/<pointer>/<language>`). `add_section` takes
    `blocks` to start a block with its own children, because a preset's text
    comes from the editor's labels, which the catalogue does not carry.
  - **A block the store does not offer** (its feature off, so Django's
    catalogue leaves it out): after one refetch, `get_page` shows it opaque
    (`unavailable`, none of its copy) and every write on it is refused
    `block_not_offered` before the save; `remove_section` sends its removal.
    Until django#873 ships, Django refuses an app's save of any draft that
    still holds a block whose store feature is off (`feature_disabled`), so
    a page holding two such blocks cannot be changed by an app at all, and
    the real-stack test edits a page a person made instead of the seeded
    home page.
    A miss refetches the catalogue once per cached catalogue
    (`catalogueCache.refresh`), in every tool that looks a block up, and
    concurrent fetches for one store share one request.
  - The read tools take `admin:builder:write` in place of
    `admin:builder:read`, as Django's builder access does. A problem's
    reason from Django or a schema check comes back as `detail`, marked
    untrusted (it can quote page copy).
  - **No presence**: the gateway never sends builder presence heartbeats.
  - Any other write tool outside page-builder drafts still needs the owner's
    approval first (`grooveshop-docs/src/dev/flows/staff-mcp.md`).
