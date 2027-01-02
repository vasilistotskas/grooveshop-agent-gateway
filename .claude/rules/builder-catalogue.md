---
paths:
  - "internal/adminmcp/builder_anchor_test.go"
  - "internal/adminmcp/builder_catalogue.go"
  - "internal/adminmcp/builder_icons*.go"
  - "internal/adminmcp/builder_placement.go"
  - "internal/adminmcp/builder_purpose_test.go"
  - "internal/adminmcp/builder_short_form*.go"
  - "internal/adminmcp/builder_static_test.go"
  - "internal/adminmcp/builder_tools.go"
  - "internal/django/client_builder.go"
  - "scripts/sync-builder-catalogue.mjs"
  - "testdata/fixtures/django/builder_*"
---

# The block catalogue

Read this before you change how the gateway reads the page builder's catalogue, or how a tool shows blocks, icons,
fixed parts or working parts. The tools that use it are in [adminmcp-builder.md](adminmcp-builder.md).

The storefront owns the blocks and publishes them as a catalogue. Django checks it, leaves out what a store does not
offer, and serves it on `GET /builder/catalogue` with the store's limits and languages.

## Reading and caching

- A store's catalogue is cached in memory for 5 minutes (`catalogueTTL`). It is dropped when Django answers
  `unknown_block_type`, `unknown_block_version` or `block_version_outdated`.
- A miss refetches it once for each cached catalogue (`catalogueCache.refresh`), in every tool that looks a
  block up. Concurrent fetches for one store share one request.
- The fetch outlives a caller that gives up, and ends at the shutdown cut (`httpmw.UntilShutdown`).
- The stores of one design share one parsed catalogue (`designCatalogue`). Find it by a digest of the whole
  content, **never by the storefront's `hash`**, which stays the same for a store that Django left blocks out
  for. Limits and languages stay each store's own (`parsedCatalogue`). Guards:
  `TestStoresOfOneDesignShareOneCatalogue`, `TestStoresReadAtOnceShareOneCatalogue`.
- Refuse a catalogue without `base`, or without a `served` language (`parseCatalogue`).

## The short form

A catalogue writes what many blocks share only once. `readBlocks` writes it out again, so settings are checked
against the whole schema, and `get_block` shows the whole schema.

| Key | Used as | Holds |
|---|---|---|
| `$defs` | `{"$ref": "#/$defs/<name>"}` in a block's schema | A shape many settings share |
| `childGroups` | `@<name>` in `children.allowed` | A list of block types |

- Both keys are required, and empty where nothing is shared.
- A missing key, a name that stands for nothing and a `$ref` in any other place break the catalogue, as in
  Django (`builder/short_form.py`).
- One difference from Django: a group's member that is not among the blocks is one that Django left out for
  this store. It is neither listed nor allowed.
- **Keep `testdata/fixtures/django/builder_catalogue_short.json` where it is, with the test that reads it.**
  The deploy gate (`scripts/check-api-contract.py` in `grooveshop-infrastructure`) lets a storefront with this
  form out only beside a gateway release that carries that file.
- Refresh the full snapshot and the placement cases with `node scripts/sync-builder-catalogue.mjs`, from the
  sibling storefront checkout. The smaller Django sample is recorded by hand, for single tool tests.

## What `list_blocks` shows

- Sections first: those the page may hold, and what goes in them, fixed parts included.
- A group of blocks only by its name, in `children.allowed` and in `groups` (name, count, purpose). Call again
  with `group` (`element`, or `@element` as `children.allowed` shows it) for its blocks. So the answer does not
  grow with the number of elements. An unknown group is `unknown_group`, which names those there are.
- `purpose` says what a block looks like and when to use it. `list_blocks` and `get_block` show it. Never
  refuse a block without one: the storefront enforces it, and the tools leave the field out.

## Icons

An icon setting's schema says `format: "builder-icon"`. The names are in the catalogue's `iconSets`, as
`i-<set>-<name>`. There are too many for an answer or a prompt, so `find_icons` searches them.

- It answers at most 20 names, by the same rule as the editor's picker (`app/utils/builderIcons.ts` in the
  storefront).
- The icons a shop usually takes (the catalogue's `icons`) come first among equals. Only these are also found
  by their `labels`, which is where Greek words match.
- A query may be a whole name, `i-<set>-truck` or `<set>:truck`. Punctuation separates words, and a set's name
  is no word of its icons.
- Older and retired names of a set are offered too, because `iconSets` does not mark them.
- `get_block` says to find the name with `find_icons`.

Every settings check holds an icon to the sets, as Django does (`builder/icons.py`):

| The setting | Result |
|---|---|
| A name that no set has | `unknown_icon`, with the nearest names |
| Text without the shape of a name | `invalid_settings` alone |
| Any name, when the catalogue has no `iconSets` | Not checked |
| A name the stored draft already holds | Left alone wherever it is put (`pages.readDraft`). For the editor's assistant, that is the copy as the turn started |

No other `format` is asserted.

## Fixed parts

A block with `static` in the catalogue (`slot: blockType`) holds exactly one child of that type in each slot,
such as a second button.

- The child's id is derived from its parent's (`staticPartID`): `<parentId>-<slot>` while that fits 64
  characters, else the FNV-1a 64 hash of the parent id as 16 hex digits, then `_<slot>`. The storefront
  (`staticChildId`) and Django (`static_child_id`) derive the same one, and
  `TestAStaticPartsIdIsDerivedAsTheStorefrontAndDjangoDeriveIt` holds all three to one vector.
- `add_section` makes the parts with the block, each from its own default preset. `blocks` replaces the
  preset's children, never the parts. They count towards the limit, as Django counts them.
- `get_block` lists them as `parts`. `get_page`, and a section a write answers with, show each part among the
  blocks with its `slot`.
- A part is changed and hidden (`disabled`) by its id. Moving or removing its section carries it along.
- Refuse `move_section` and `remove_section` on a part before any save: problem `static_part` at `/id`
  (`refuseStaticPart`).
- A child of a block the store does not offer may be such a part too, and the catalogue can no longer say.
  Refuse to move or remove it alone: `parent_not_offered`. The parent can be removed as a whole.
- The editor's prompt says the same.

## Working parts

Some sections are what a page is for: the form of the contact page, or the menu of the header. The catalogue
names them: `anchorOf` on a block, and `groupAnchors` for the header and footer.

- A document keeps its working part exactly once, at the top level and shown. It may move.
- `parseDesign` adds the keys of `groupAnchors`, such as `group:footer`, to `catalogueBlock.AnchorOf`. A
  `groupAnchors` entry without its block breaks the catalogue.
- `get_page`, `list_blocks` and `get_block` show `anchorOf`, and the tools' descriptions and the editor's
  prompt say what it means.
- **Only Django enforces the rule** (`builder/anchors.py`), so that no second copy can drift. Pass on
  `anchor_missing`, `anchor_hidden` and `anchor_repeated` with its reason and what to do instead
  (`invalidDocumentHint`).
- The assistant's copy never reaches Django. There the prompt states the rule, and the storefront's editor
  offers no change that breaks a page's working part.

## Where a section may go

`placementAllowed` mirrors the storefront's rule, and the storefront's `placement-cases.json` holds it.

- A page's working part goes on that page under either key, `template:contact` and `page:contact`.
- `groupAccepts` lets the header or footer take extra sections besides its own, without restricting those to
  it.
- `templateAccepts` lists everything a page type takes besides its working part. Every other section is
  refused there.
- A name in these lists without a block is one whose feature the store has off, so it is no fault.
- No tool starts the first draft of a template. One that ever does must start from the catalogue's
  `templateDefaults`, which holds the working part.
