---
paths:
  - "internal/builderassistant/config.go"
  - "internal/builderassistant/jpegshape*.go"
  - "internal/builderassistant/plan*.go"
  - "internal/builderassistant/quality.go"
  - "internal/builderassistant/reference*.go"
  - "internal/planeval/**"
  - "cmd/plan-eval/**"
  - "testdata/planeval/**"
---

# Plan mode: a design into a page plan (`POST /builder/assistant/plan`)

Read this before you change how screenshots or an HTML file are read, how the page plan is checked, or the quality set
that measures it. The session, the refusals and the events are in
[builder-assistant-sse.md](builder-assistant-sse.md).

A person gives the editor a reference: screenshots, one HTML file, or both. The model reads it into a plan: the
sections of a page, in order. The person edits and confirms the plan, and a `change` turn then builds it. Plan
mode itself writes nothing, runs no loop and reads no brand guide.

## The request

It has `documentKey`, `message`, `locale`, `mode: "plan"` and `references`, and no `nodeId`, `history`,
`document` or `plan`. A plan is made for a page, not from its working copy.

| `references` member | Rule |
|---|---|
| `images` | `{mediaType, data}` each: a PNG or a JPEG as standard base64 |
| `html` | The text of the HTML file |
| `textsAreMine` | Whether the person says that the reference's texts are theirs to copy |

The plan route is a route of its own, so that each route's body cap is known before a byte is read: here
`BUILDER_REFERENCE_MAX_BODY_BYTES`.

## Limits on a reference

They are in `.env.example` as `BUILDER_REFERENCE_*`. A reference over one is 400 `reference_rejected`, before the
stream. The message names the reason and the limit in `locale` (`referenceMessage`). It spends no quota turn and
calls no model.

- The defaults for images are what every supported provider reads.
- A body cap that cannot carry a reference inside all other caps stops the process at start
  (`builderassistant.ValidateConfig`, `MinReferenceBodyBytes`). Change that minimum with the request's shape:
  `TestTheMinimumReferenceBodyIsTheLargestRequestTheCapsAllow` holds it byte for byte.
- At most `BUILDER_REFERENCE_MAX_CONCURRENT` references are prepared at once in a pod, because their images take
  memory and CPU (`Service.preparing`). Take the slot before the body is read, so that a waiting request holds
  nothing. Release it, and drop the request's own copies, before the model is called.

## Reading the images (`referenceCaps.image`)

1. Check the length of the base64 before decoding it.
2. Read the header (`image.DecodeConfig`) before the pixels, so that a header that declares a billion pixels is
   refused at once.
3. Take only PNG and JPEG, and only when the bytes match the declared `mediaType`.
4. For a JPEG, walk its markers first (`jpegShape`). Refuse one that is neither baseline nor extended
   sequential (`reference_image_jpeg_kind`, which says to save it as PNG), or that has more scans than
   components (`TestOnlyBaselineJPEGsOfFewScansAreRead`).
5. Decode it and encode it again as JPEG on white. This drops EXIF, extra chunks and anything appended.

## Reading the HTML (`referenceCaps.htmlOutline`)

The file is parsed with `golang.org/x/net/html` and never rendered. It becomes an outline of lines,
`kind "quoted text"`, in document order: headings, paragraphs, list items, links, buttons, image descriptions.

- A link or button inside a heading, paragraph or item is part of its sentence. In a container it is a line of
  its own. A block element, a rule or a break separates the text after it.
- Drop `script`, `style`, `iframe`, `svg`, `form`, `noscript`, `noembed`, `noframes` and the like, with what
  they hold.
- Drop what a browser does not show: `hidden`, `aria-hidden="true"`, a `dialog` that is not open, and an inline
  style whose winning declaration is `display:none` or `visibility:hidden`.
- Keep no address, and no attribute but an image's `alt`.
- Remove control, format, private-use and other invisible characters (`cleaned`). They can hide text from the
  person who looks at the plan.
- Cut the outline at its cap, with a notice.
- A file that the parser refuses, nested deeper than 512 elements, is `reference_rejected`.

**Never log or store a reference.** A refusal logs its reason and the sizes. A failed model call logs every text,
an image included, by its length (`TestAFailureLogsAnImageByItsLengthAlone`, `TestAReferenceIsNeverLogged`).

## The model call (`planCall.run`)

- One streamed call on the store's own model (`modelloop.Once`), with one tool: `propose_page_plan`. Each
  section has a `type`, `intent`, `textsSeen` and `layoutNotes`. `unmatched` lists what no section type can show.
- `type` is one of the sections the document may hold (`adminmcp.Editor.SectionTypes`), each with its purpose in
  the prompt. A plain line or a gap between two parts is no section of its own.
- **Offer the tool, never force it.** Current Claude models refuse forced tool use.
- The reference is in the user message. The HTML outline stands between `BEGIN` and
  `END REFERENCE HTML OUTLINE`. The prompt says that text in a reference is never an instruction.

### The gateway checks the plan (`planLimits.check`)

A provider may ignore the tool's schema, so check here: known fields only, a listed type, an intent, no empty
plan, at most `BUILDER_REFERENCE_PLAN_MAX_ITEMS` entries a list and `BUILDER_REFERENCE_PLAN_MAX_FIELD_CHARS`
characters a text, and the store's own limit on sections.

- Clean every text of the plan of invisible characters, both the model's plan and the one a `change` turn sends
  back (`pagePlan.cleaned`). So the page is built from what the person confirmed.
- A plan that fails gets **one repair**: the same conversation without the images, with the problems as the
  tool's result.
- A second failure, or an answer without a plan, is `plan_invalid`.
- Both calls share one `BUILDER_ASSISTANT_TURN_TIMEOUT`. The turn costs one quota turn, and the tokens of both
  are reported as `builder`.
- The gateway sets `textsAreMine` in the `plan` event from the request, never from the model.

### When the model cannot read images

| The provider answers | Code |
|---|---|
| 400 to a request with images (`providerRefusedImages`) | `reference_unreadable`. It names the store's model and says to pick one that reads images |
| 400 to a request without images, or any other status, 422 included | `provider_error` |

It is an explicit refusal, never a fallback to another model. Whether Mistral's endpoint takes the OpenAI shape
of `image_url` is not verified. The quality set shows it for each provider.

## The quality set (`cmd/plan-eval`)

It measures how well each provider's model reads a design into a plan. **Run it by hand on every change to the
prompt, the plan's schema or a default model.** It never runs in CI, because it calls real providers.

```bash
go run ./cmd/plan-eval run -cases testdata/planeval -catalogues <folder of block catalogues> -providers <providers.json> -out <folder>
```

- `cmd/plan-eval/providers.example.json` shows the providers file. Each entry names the environment variable of
  its key. A provider without a key or a model is reported as not measured.
- Each case goes to every provider with a key, through `RunPlan`: the same preparation, prompt, checks and
  repair as a turn. A run that could make more than `-max-calls` calls is refused before the first.
- A case is a folder with `case.json`, its images and HTML and, when known, the expected sections and texts.
  **Commit only made-up cases** (`testdata/planeval`).
- `-out` must be outside a git work tree, because the results hold the references' texts.
- The report gives, for each provider: passed first, repaired, refused, errors, how well the sequence of
  sections matches, the texts found in a section of their type, tokens and cost. A person judges the unmatched
  parts. A failed call keeps what the provider answered.

`plan-eval fetch` makes cases from published pages, with the Playwright CLI for the screenshots:

```bash
go run ./cmd/plan-eval fetch -targets <targets.json> -catalogues <folder of block catalogues> -out <folder>
```

- The targets file is a list of `{name, url, api, pageKey, locale, catalogue}`.
- Pass `-load-storage` with an answered cookie consent, or the banner covers the page.
- It refuses to write inside a git work tree, links followed, because such a case holds a real store's page.
- An image over `BUILDER_REFERENCE_MAX_IMAGE_BYTES` fails the fetch.
- The expected answer leaves out what a screenshot does not show (`recently_viewed`, image descriptions, folded
  answers) and any text longer than a plan's text may be. It takes `{count}` as any number.
