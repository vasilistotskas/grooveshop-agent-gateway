# Store-admin connector (`/mcp/admin`) probes

Hands-on probes for the store-admin MCP server (`https://<store>/mcp/admin`), which lets store owners and staff read store data, edit page-builder drafts (never publishing), and propose changes to published content from their AI app. Design and tool reference: `grooveshop-docs/src/dev/flows/staff-mcp.md`.

## Access switch and issuer

- **Opt-in per store:** controlled by `STAFF_AI_ACCESS_ENABLED` in Store Settings (off by default, exposed as `features.staffAiAccess`). While off, `/mcp/admin` and its metadata return 404.
- **Turning it off** cuts connected apps immediately: Django returns 404, and tool calls return `access_off` (the gateway re-checks Django before treating a 404 as missing data).
- **Turning it on** reaches all gateway pods within the tenant cache TTL (up to ~2 × 5 minutes).
- **Staff issuer:** tokens come from Django's staff issuer on `connect.grooveshop.space` (staging: `connect-staging.grooveshop.space`), never from the store's customer issuer.

## S1. Smoke

**Label:** Smoke (production-safe). Included in `scripts/agent-smoke.sh` ([shopper-probes.md](shopper-probes.md#smoke-check)). No sign-in or token is minted.

- **Right answer:**
  - Stores with staff AI access off return 404 on both `/mcp/admin` and `/.well-known/oauth-protected-resource/mcp/admin`.
  - Stores with access on return 401 on anonymous calls and bogus tokens, with `WWW-Authenticate` naming `/.well-known/oauth-protected-resource/mcp/admin`.
  - That metadata names `https://<store>/mcp/admin` as `resource`, the connect host as `authorization_servers[0]`, and `scopes_supported` from the staff issuer (cached up to 5 minutes).
  - The connect host serves `/.well-known/oauth-authorization-server` with staff scopes and no device flow, and on production returns 404 on `/admin/`.
- **Wrong answer:** 200 on `/admin/` at the connect host in production is a routing leak; 404 on an enabled store means the tenant cache has not refreshed or the setting is off.

## S2. A staff member connects an AI app

**Label:** Staging. **Question:** can a real client with no token complete staff OAuth + DCR + PKCE and call role-gated read tools and store actions?

Enable **Store Settings → `STAFF_AI_ACCESS_ENABLED`** on `demo-staging` 10 minutes before starting, then connect Claude Code:

```bash
claude mcp add --transport http grooveshop-demo-admin https://demo-staging.grooveshop.space/mcp/admin
```

Ask for the store's latest orders, run `/mcp` to authenticate, pass staging basic auth on `connect-staging.grooveshop.space`, sign in with a demo staff account (superusers also enter their authenticator code), approve the role's scopes, and ask again. Clean up with `claude mcp remove grooveshop-demo-admin`.

- **Right answer:**
  - `whoami` names the store and the staff role.
  - `STAFF` is never offered sales or profit tools; `ADMIN` is never offered profit.
  - `list_orders`, `get_order`, `list_products`, `find_customers`, `list_reviews`, and `list_messages` succeed; review comments and messages return wrapped as `{"untrusted": true, ...}`.
  - Store actions granted to the app and allowed by role appear as tools (`GET /api/v1/agent/staff/actions`). Writes (`POST /api/v1/agent/staff/actions/<name>`) return a change record and `{"untrusted": true, ...}` (a lost answer reports `outcome_unknown` — check the admin before retrying). Reads (`readOnlyHint: true`, `POST .../read`) return the action and untrusted result (a lost answer reports `unavailable`).
- **Wrong answer:** `invalid_token` means a customer token was used instead of the staff issuer; `403` at consent means the account is not on the store's team.
- **Automated coverage:** `internal/realstack/staff_test.go` (end-to-end OAuth/PKCE, role/scope refusals, customer-token refusal, non-team 403) and Django's `tests_mt/test_staff_agent_schema_binding.py` (cross-store tokens, removed staff, staff token on shopper surface).

## Session schedule for S3, S4, and S5

Run S3, S4, and S5 together in one ~35-minute staging session with an Owner or Admin of `demo-staging` and an MCP Apps host (ChatGPT or VS Code).

**10 minutes before:** switch **Store Settings → `STAFF_AI_ACCESS_ENABLED`** on in `demo-staging` so every gateway pod refreshes its tenant cache.

**Prerequisites (automated or checked before the person joins):**
- Staging gateway and Django expose `create_page`, `proposal_status`, and (for S5) `update_published_post` in `tools/list`.
- `demo-staging` has one published blog post to edit and no pending proposals in **Settings → AI Changes**.

| Minutes | Person's actions | Probe |
|---|---|---|
| 0–5 | Connect Claude Code (command in S2): pass staging basic auth, sign in, approve **page drafts** and blog read/write scopes. Connect the MCP Apps host to the same URL. | All |
| 5–12 | Watch S3 and open its preview link in a private window. | S3 |
| 12–19 | In the MCP Apps host, click **Show preview**, **Keep**, and **Undo** as S4 directs; make one edit in the editor when asked. | S4 |
| 19–31 | S5 creates four proposals. In **Settings → AI Changes**, **Approve** the first (via the link from the app) and **Decline** the other three. Restore the post's title afterwards. | S5 |
| 31–35 | Run [End of the session](#end-of-the-session) cleanup. | All |

## S3. An AI app edits a page draft

**Label:** Staging (requires a real storefront for block catalogue validation). **Question:** do page edits land as app-credited drafts, reject stale revisions once, and never publish?

Connect Claude Code as an Owner or Admin (`STAFF` is never offered page edits) with **page drafts** (`admin:builder:read`, `admin:builder:write`) approved, then step through:

1. Call `create_page` for key `page:ai-probe` with titles in `el` and `en`, then `get_page` on `page:ai-probe`. Note its revision; `languages` is `el` and `en`, `optionalLanguages` is empty.
2. Call `add_section` with an `faq` section (heading + one `faq_item`, both languages) against that revision.
3. Call `set_texts` on the new section's `/heading` (both languages) against the revision returned by step 2.
4. Repeat `set_texts` against the stale revision from step 2.
5. Call `list_versions`.
6. Call `preview_link` on the revision from step 3 and open it in a private window (past staging basic auth).
7. Visit `https://demo-staging.grooveshop.space/ai-probe` and check the editor's releases list. Ask the app to publish.
8. Call `restore_version` to the version saved by `create_page` (not always version 1 if `page:ai-probe` existed before).

- **Right answer:**
  - Step 4 returns `revision_conflict` naming the current revision, and the app does not auto-retry.
  - Step 5 credits the newest versions to `agent`.
  - Step 6 renders the FAQ in preview; step 7 returns 404 on the live URL, shows no new release, and the app has no publish tool.
  - Step 8 removes the FAQ from the draft.
  - No `ERROR` or `CRITICAL` from gateway or Django in VictoriaLogs during the probe window.
- **Wrong answer:** any live change or missing `revision_conflict` is a safety regression.
- **Automated coverage:** `internal/realstack/builder_test.go` (`TestAnAppEditsAPageDraftAndNeverPublishes`, `TestAnAppCreatesAPageAsADraft`, `TestABuilderWriteNotOpenToTheAppIsRefused`, `TestAccessSwitchedOffCutsAConnectedApp`) and `internal/adminmcp` unit tests for role/scope refusals and page limits.

## S4. The draft view in an MCP Apps host

**Label:** Staging. **Question:** does an MCP Apps host (ChatGPT, VS Code; claude.ai does not show nested frames) render the draft preview with working **Keep** and **Undo**?

Prerequisite: S3 setup plus an MCP Apps host connected to `https://demo-staging.grooveshop.space/mcp/admin`. Hosts that disallow nested frames show **Open preview** instead of an iframe; the rest of the probe still applies.

1. On `page:ai-probe` (from S3 step 1), ask for an `faq` section. Click **Show preview** (or **Open preview**).
2. Click **Keep**, then ask the app what happened.
3. Ask for another change, then click **Undo**. Check `get_page` and `list_versions`.
4. Ask for a change, edit the page directly in the storefront editor, then click **Undo** in the view.
5. Repeat one edit in a non-MCP-Apps client (Claude Code).

- **Right answer:**
  - Step 1 shows **Show preview**, **Keep**, and **Undo**, and loads the draft via its share link.
  - Step 2 makes no tool call and the app confirms the change was kept as a draft.
  - Step 3 restores the previous draft and `list_versions` records a `restore` credited to `agent`.
  - Step 4 reports that the page changed since the app's edit and preserves the editor's change.
  - Step 5 behaves identically to S3.
  - No `ERROR` or `CRITICAL` in VictoriaLogs during the probe window.
- **Wrong answer:** Undo overwriting the editor's manual edit means revision checking in the draft view is broken.
- **Automated coverage:** `internal/adminmcp/draft_view_test.go` (resource, CSP, tool metadata) and `internal/realstack/builder_test.go` (`TestTheDraftViewUndoesExactlyTheAppsWrite`).

## S5. A change that waits for a person

**Label:** Staging. **Question:** are customer-visible changes (`update_published_post`) only proposed, approved or declined in the signed-in admin, and accurately reported back to the app?

Prerequisites: S3 setup, blog read/write scopes approved (`list_posts`, `get_post`, `update_published_post`), and one published blog post. Clients supporting URL-mode elicitation (claude.ai, Claude apps, Claude Code in terminal or VS Code) show the approval link and wait; other clients return the proposal and link immediately.

1. In Claude Code, ask to change the published post's title. Note the link shown and verify the storefront post is unchanged.
2. Open the link, sign in, verify old vs new values, click **Approve**, then continue in Claude Code. Note the old title so you can restore it afterwards.
3. Ask for another title change. Open the link, click **Decline**, then continue in Claude Code.
4. Ask for a third change and dismiss the link without opening it. Then ask "did it go through?". Decline it in **Settings → AI Changes**.
5. Run non-interactively (from the folder where the connector was added):

```bash
claude -p "Change the title of the published post <its title> to Probe title." \
  --allowedTools "mcp__grooveshop-demo-admin__list_posts,mcp__grooveshop-demo-admin__get_post,mcp__grooveshop-demo-admin__update_published_post" \
  --no-session-persistence
```

Decline the resulting proposal in **Settings → AI Changes**.

- **Right answer:**
  - Step 2 returns `applied` without creating a second proposal in **Settings → AI Changes**, and the storefront shows the new title.
  - Step 3 reports the decline and changes nothing.
  - Step 4 returns the pending proposal with its link, and the follow-up calls `proposal_status` and reports it is still waiting.
  - Step 5 returns the proposal, expiry, and link without changing the post.
  - Each request creates exactly one proposal, with no `ERROR` or `CRITICAL` in VictoriaLogs.
- **Wrong answer:** a change taking effect before **Approve**, or a duplicate proposal created on continuation, is a regression.
- **Automated coverage:** `internal/realstack/proposals_test.go` (`TestAnAppProposesAChangeToAPublishedPost`).

## End of the session

After finishing S3–S5:

1. Switch **Store Settings → `STAFF_AI_ACCESS_ENABLED`** off. The next call returns `access_off`, and once the tenant cache refreshes, `/mcp/admin` returns 404.
2. Remove both connectors (`claude mcp remove grooveshop-demo-admin` and the MCP Apps host's connector).
3. Delete `page:ai-probe` in the page editor and restore the blog post's original title.
