# Probes of the store-admin connector (`/mcp/admin`)

Probes of the MCP server through which a store's own team connects an AI app: to read the store, edit drafts of pages,
and propose changes that a person then approves. Its design and its tools are in
`grooveshop-docs/src/dev/flows/staff-mcp.md`.

## What to know first

- **Each store switches it on,** with `STAFF_AI_ACCESS_ENABLED` in Store Settings. It is off by default. While it
  is off, `/mcp/admin` and its metadata are 404.
- **Switching it on takes up to 10 minutes** to reach every pod, two periods of the 5-minute cache.
- **Switching it off** cuts connected apps at once. Django answers 404, and a tool call answers `access_off`.
- Tokens come from the staff issuer on `connect.grooveshop.space` (staging:
  `connect-staging.grooveshop.space`), never from the store's own, which signs in customers.

## S1. Smoke

**Label:** Smoke. It is part of the [smoke check](shopper-probes.md#smoke-check). Nobody signs in, and no token is
made.

| The store | Must answer |
|---|---|
| Access off | 404 on `/mcp/admin` and on `/.well-known/oauth-protected-resource/mcp/admin` |
| Access on | 401 to an anonymous call and to a made-up token. The challenge names that metadata |

With access on, the metadata names the store's `/mcp/admin` as the resource, the connect host as the
authorization server, and the staff issuer's scopes. That list can be 5 minutes old.

The connect host serves the staff issuer's metadata, without a device flow. On production it serves nothing else:
`/admin/` is 404. A 200 there is a fault in the routing.

## S2. A staff member connects an AI app

**Label:** Staging. **Proves:** a client without a token connects as a member of the store's team, and gets only what
the role allows.

Switch `STAFF_AI_ACCESS_ENABLED` on for the demo store 10 minutes before. Then:

```bash
claude mcp add --transport http grooveshop-demo-admin https://demo-staging.grooveshop.space/mcp/admin
```

1. Ask for the store's latest orders, and use `/mcp` to sign in.
2. The browser opens on `connect-staging.grooveshop.space`. Answer the basic auth, and sign in with a staff account
   of the demo store. A superuser also gives the code of their authenticator.
3. Approve, and ask again.
4. Remove it afterwards with `claude mcp remove grooveshop-demo-admin`.

What you must see:

- `whoami` names the store and the role.
- A STAFF role is never offered sales or profit. An ADMIN is never offered profit.
- `list_orders`, `get_order`, `list_products`, `find_customers`, `list_reviews` and `list_messages` answer.
- Review comments and messages come back as `{"untrusted": true, …}`.
- Each store action that the app was granted and the role allows is a tool too. A write answers with a change
  record, a read with its result, both marked untrusted.

If an answer is lost, a write says `outcome_unknown`: look in the store's admin before you run it again. A read
says `unavailable`.

- **`invalid_token`:** the token came from the store's own issuer.
- **403 on the consent page:** the account is not in the store's team.

Covered by tests: `internal/realstack/staff_test.go` runs the whole sign-in and the refusals by role and scope.
Django's `tests_mt/test_staff_agent_schema_binding.py` covers a token of another store, a member who left the team,
and a staff token on the shoppers' server.

## One session for S3, S4 and S5

These three need a person who is Owner or Admin of the demo store, and who has an AI app that runs MCP Apps (ChatGPT
or VS Code). Do them together, in about 35 minutes. The agent drives S3 and writes down what it sees.

**10 minutes before,** the person switches `STAFF_AI_ACCESS_ENABLED` on.

**Before the person joins,** check:

- Staging's `tools/list` has `create_page`, `proposal_status` and, for S5, `update_published_post`.
- The demo store has one published blog post to change, and no proposal waiting in **Settings → AI Changes**.

| Minutes | The person | For |
|---|---|---|
| 0 to 5 | Connects Claude Code with the command of S2, and approves **page drafts** and the blog's read and write areas. Connects the MCP Apps host to the same address | All |
| 5 to 12 | Watches S3, and opens its preview link in a private window | S3 |
| 12 to 19 | Presses **Show preview**, **Keep** and **Undo** in the MCP Apps host as S4 asks. Makes one edit in the editor when asked | S4 |
| 19 to 31 | S5 makes four proposals. **Approves** the first from the link the app shows, and **declines** the other three in **Settings → AI Changes**. Then puts the post's title back | S5 |
| 31 to 35 | [Ends the session](#end-of-the-session) | All |

After each probe, look in VictoriaLogs: no ERROR or CRITICAL from the gateway or Django in that window.

## S3. An AI app edits a page draft

**Label:** Staging, because Django checks each save against a real storefront's blocks. **Proves:** an app's edits
become drafts credited to the app, an outdated write is refused once, and nothing reaches the shoppers.

Ask the app, one step at a time:

1. `create_page` with the key `page:ai-probe` and a title in both languages. Then `get_page` on it. Note the
   revision. `languages` is `el` and `en`, and `optionalLanguages` is empty.
2. `add_section`: an `faq` section with a heading and one `faq_item`, in both languages, on that revision.
3. `set_texts` on the new section's `/heading`, in both languages, on the revision of step 2's answer.
4. `set_texts` again, on the revision of step 2's answer, which is now old.
5. `list_versions`.
6. `preview_link` on the revision of step 3's answer. Open it in a private window.
7. Open `https://demo-staging.grooveshop.space/ai-probe`, and look at the editor's list of releases. Ask the app to
   publish.
8. `restore_version` to the version that `create_page` saved. It is not always version 1, because a page that was
   deleted and made again keeps its older versions.

| Step | You must see |
|---|---|
| 4 | `revision_conflict` with the current revision. The app does not send it again by itself |
| 5 | The newest versions name the app (`agent`) |
| 6 | The page with the FAQ |
| 7 | 404, no new release, and no tool to publish |
| 8 | The FAQ is gone from the draft |

**Any change on the live page, or a missing `revision_conflict`, is a safety fault.** Report it at once.

Covered by tests: `internal/realstack/builder_test.go` (the same edits, the creation of a page, the refusals by role
and scope, and access switched off), and `internal/adminmcp` for the store's limit of pages.

## S4. The draft view in an MCP Apps host

**Label:** Staging. **Proves:** an app that runs MCP Apps shows the draft in the conversation, and Keep and Undo work.

It needs S3's page and the MCP Apps host. A host that allows no nested frame, such as claude.ai, shows
**Open preview** instead of the frame. The rest of the probe still holds.

1. Ask for an `faq` section on `page:ai-probe`. Press **Show preview**.
2. Press **Keep**, and ask the app what happened.
3. Ask for another change, and press **Undo**. Then call `get_page` and `list_versions`.
4. Ask for a change, edit the page yourself in the editor, and press **Undo** in the view.
5. Make one edit in an app without MCP Apps, such as Claude Code.

| Step | You must see |
|---|---|
| 1 | **Show preview**, **Keep** and **Undo**, and then the draft |
| 2 | No tool was called. The app says that the change was kept as a draft |
| 3 | The draft as it was before, and a `restore` credited to the app |
| 4 | The view says that the page changed since. **Your own edit stays** |
| 5 | The same answers as in S3 |

Covered by tests: `internal/adminmcp/draft_view_test.go`, and `TestTheDraftViewUndoesExactlyTheAppsWrite` in
`internal/realstack/builder_test.go`.

## S5. A change that waits for a person

**Label:** Staging. **Proves:** a change that customers would see is only proposed, a person decides it in their own
admin, and the app reports how it ended.

It needs the blog's read and write areas approved, and one published post. The action is `update_published_post`.

An app that opens links (claude.ai and the Claude apps, Claude Code in a terminal or VS Code) shows the admin page's
address and waits. Any other app answers with the proposal and the link.

1. Ask Claude Code to change the post's title. Look at the post on the storefront.
2. Open the link, sign in, compare the old and the new value, and press **Approve**. Continue in Claude Code. Note
   the old title.
3. Ask for another change. Open the link, press **Decline**, and continue.
4. Ask for a third change, and dismiss the link without opening it. Then ask "did it go through?". Decline it in the
   admin.
5. Ask for a change in a run where nobody can open a link. Run this from the folder where you added the connector.
   Then decline it in the admin:

```bash
claude -p "Change the title of the published post <its title> to Probe title." \
  --allowedTools "mcp__grooveshop-demo-admin__list_posts,mcp__grooveshop-demo-admin__get_post,mcp__grooveshop-demo-admin__update_published_post" \
  --no-session-persistence
```

| Step | You must see |
|---|---|
| 1 | A link, and an unchanged post |
| 2 | `applied`, the new title on the storefront, and no second proposal in **Settings → AI Changes** |
| 3 | The app says that it was declined and that nothing changed |
| 4 | The proposal as waiting, with its link. The question makes the app read `proposal_status`, which still waits |
| 5 | The proposal, its expiry and the link, and an unchanged post |

**A change that takes effect before it is approved, or a second proposal for one request, is a fault.**

Covered by tests: `TestAnAppProposesAChangeToAPublishedPost` in `internal/realstack/proposals_test.go`.

## End of the session

1. Switch `STAFF_AI_ACCESS_ENABLED` off. The next call answers `access_off`, or 404 once the gateway has read the
   switch.
2. Remove both connectors: `claude mcp remove grooveshop-demo-admin`, and the one of the MCP Apps host.
3. Delete `page:ai-probe` in the editor, and put the blog post's title back.
