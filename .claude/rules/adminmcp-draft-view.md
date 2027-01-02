---
paths:
  - "internal/adminmcp/draft_view.go"
  - "internal/adminmcp/draft_view.html"
  - "internal/adminmcp/draft_view_test.go"
---

# The draft view (MCP Apps)

Read this before you change the preview that an AI app shows after it edits a page. It is an MCP Apps view (extension
`io.modelcontextprotocol/ui`): a small page the client frames beside the tool's result.

## How a tool gets the view

- The tools that change or share a draft carry `_meta.ui.resourceUri` `ui://admin/draft-preview`, through their
  surface's `draftView`. The editor's assistant has none.
- Every client gets the `_meta`. An older client states what it supports only in `initialize`, which a
  stateless server never sees. A client without MCP Apps ignores it and reads the same result.
- Leave `visibility` at its default, the model and the app, so that the view can call its tools.

## What the view may do

- It calls `preview_link`, `list_versions` and `restore_version`, and nothing else
  (`TestTheDraftViewCallsOnlyOurDraftTools`).
- It makes a preview link only when the person presses Show preview. Edits must not use up the store's open
  links (`TestTheDraftViewMakesAPreviewLinkOnlyWhenAsked`).
- Its one declared origin is the store's primary domain, in `frameDomains`, where `preview_link` builds the
  share link. Keep the script and style inline: no other origin is declared.
- It frames the share link only when the host lists that origin in
  `hostCapabilities.sandbox.csp.frameDomains`. Otherwise it offers the link through `ui/open-link`. claude.ai
  shows no nested frame. The storefront lets any https page frame its share-preview page.

| Button | What it does |
|---|---|
| Keep | Calls no tool. The draft stays a draft, and the view tells the model (`ui/update-model-context`) |
| Undo | Restores the version before the app's own save |

**Undo** works in these steps, because Django keeps the draft that a write replaced as the version before the
app's own:

1. Read `list_versions`. Go on only when the newest version is a checkpoint of an app.
2. Restore the one before it, with the write's own revision as `If-Match`. A save made since is then a
   `revision_conflict`, and is never undone.

Offer Undo only after a content write whose revision moved. Do not offer it after `restore_version`, which
records no version when it restores what the draft already held, nor when the host does not name the tool
(`hostContext.toolInfo`).
