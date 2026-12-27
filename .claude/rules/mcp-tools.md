---
paths:
  - "internal/mcptool/**"
  - "internal/mcpsrv/**"
  - "internal/adminmcp/**"
  - "internal/chat/bridge.go"
  - "internal/modelloop/bridge.go"
---

# MCP tools (`internal/mcptool`, and every tool on /mcp, the chat and /mcp/admin)

Loads when working on a tool of any of the three MCP servers. The code wins over this page.

- `internal/mcptool` — what the tools of both MCP servers answer with:
  `ToolError` and every code the gateway mints, the `Untrusted` marker
  (`MarkUntrusted`) for text a customer wrote, with the sentence a
  tool's description adds when it returns such text (`UntrustedNote`;
  `get_brand_guide` writes its own, `adminmcp.brandGuideUntrustedNote`,
  because the model follows that text for wording and style),
  and `Add`, through which every tool on /mcp, the chat and /mcp/admin
  is registered. On /mcp and the chat, `get_product_reviews` marks what
  the reviewer typed (their name and the comment): the chat reads it
  into a model that holds cart tools.
  - `Add` logs one info line per call that reaches the handler, "tool
    call", with `server` (`mcptool.ServerMCP`, `ServerChat`,
    `ServerAdmin` or `ServerBuilderAssistant`), the tool, the outcome (ok,
    the code, error or panic) and the duration. A refusal with problems
    also names them, each as its code, page and path (`problems`, at
    most `maxLoggedProblems`, then a count; a path segment that is not an
    identifier is logged as "…", as a path can hold a key the model made
    up), so a refused write is explained from the log. The context handler adds the request id and the store.
  - It never logs the arguments, the result, or a problem's message or
    detail, which can carry what the model wrote.
  - It counts the call on `gateway_tool_calls_total{server,tool,outcome}`.
    The outcome is the gateway's own: a code Django or a coupon refusal
    gave is counted as `refused` (`mcptool.OutcomeRefused`), the log line
    keeps it.
  - An unknown tool, and arguments that fail the input schema, are
    refused by the SDK before the handler, neither logged nor counted:
    on /mcp and /mcp/admin an outside agent could flood the log with
    them. The chat's and the editor's assistant's in-process bridge
    (`modelloop.Bridge.Call`) is the exception, for its model's own
    mistakes: `Recorder.Refused` logs a refused call at warn, "tool call
    arguments refused", once, with `server`, the tool, the outcome
    `invalid` and the one problem the validator reports, as its
    keyword and the failing schema's path (a missing property, the
    schema's own, named as the path's last segment; an unexpected one,
    named by the model, always "…"; never the arguments or the values
    the SDK's text quotes), and counts it as
    `invalid`. It recognises the SDK's text (`validating "arguments": `),
    which a handler's own failure never opens with.
  - A POST to /mcp or /mcp/admin is read once by `mcptool.ReadBody`
    (bounded as the SDK bounds it) before anything decodes it. A
    JSON-RPC batch is refused there with a 400 when the request's
    `Mcp-Protocol-Version` is 2025-06-18 or later, which removed
    batching (the SDK refuses one too, but only after decoding it), and
    where the protocol still has batches (2025-03-26, 2024-11-05, or no
    header, read as 2025-03-26) when it holds more than
    `MaxBatchMessages` (8, why in its comment).
  - A handler panic is recovered there (`.claude/rules/httpmw-obs.md`).
  - Each handler's context ends at the server's shutdown cut, with
    `httpmw.ErrShuttingDown`, on any protocol (`.claude/rules/shutdown.md`).
  - Every tool's annotations are `mcptool.ReadOnly`, `Adds`, `Replaces` or
    `Changes`, none open-world, each with the tool's title, which `Add`
    also sets as `Tool.Title` (a 2025-03-26 client, which the transport
    assumes for a request naming no version, reads only
    `annotations.title`).
  - `mcptool.Cacheable` lets a client keep `tools/list` for
    `TENANT_CACHE_TTL`: public on /mcp, private on /mcp/admin. A pod may
    serve a store's features up to about two TTLs old (a Redis hit gets
    a fresh memory TTL), so a client can list a switched feature's tools
    for about three TTLs. A call is still gated on the server: by the
    pod's copy of the store's features, then by Django's own gates.

  How a Django failure maps to a code is each server's own `upstreamErr`.

## Prices

A tool answer on /mcp or the chat that carries a product's price carries
Django's price per unit beside it, in one `pricePerUnit` string
(`pricePerUnitOf`: "8.67 EUR per litre", the one at `priorPrice` after it):
Directive 98/6/EC. Its description ends with `sayPerUnit`
(`TestToolsWithAPriceTellTheAppToSayThePricePerUnit`), and the chat's prompt
says the same. The gateway works none out. Django sends none on a checkout
quote's lines (UCP, ACP) or on the staff product reads (/mcp/admin), so
those answers have none.

## How a tool fails

- Business failures in MCP tools surface as `CallToolResult{IsError:
  true}` with actionable text. A Django failure goes through
  `upstreamErr`, which renders an `mcptool.ToolError` as JSON text:
  Django's `code` and its `detail` (or its validation `fields`), optional
  `problems` (`[]mcptool.Problem{Page, Path, Code, Message, Detail}` for
  `invalid` and `invalid_document`: `Message` is the gateway's own wording,
  `Detail` a reason written elsewhere, the store's or a schema validator's
  that quotes the refused value, marked `mcptool.Untrusted`),
  `retryAfterSeconds` for a throttle, and a `hint`.
  A 403 is reported as `not_found` on /mcp and the chat, and on /mcp/admin
  as `agent_cannot_publish` when Django returns that code, else `not_allowed`
  (the person needs to know it is their role, `.claude/rules/adminmcp.md`);
  a store action's refusals keep Django's code (`scope_not_granted`,
  `permission_denied`, `unknown_action`, a 400's own with its `fields` as
  `problems`, a 409's), `adminmcp.actionErr`, a proposed change that did
  not happen is `awaiting_approval`, `proposal_declined` or
  `proposal_expired` (`.claude/rules/adminmcp.md`), and a write run whose
  answer was lost is `outcome_unknown` (`mcptool.CodeOutcomeUnknown`):
  check the store before calling again, never retry; a read action's lost
  answer is `unavailable` with `retryAfter`.
  On /mcp/admin, a 409 `revision_conflict` maps `*django.BuilderRevisionConflict`
  to code `revision_conflict` with the current revision and time in the
  hint (never the saver's name, which is store-written text: `get_page` answers
  it marked untrusted), and a 400 `invalid_document` maps `*django.BuilderDocumentInvalid`
  into `problems`. A 5xx or network failure is only
  `unavailable`: no upstream text beyond what Django wrote for a client.
  The other failures an agent acts on by their kind are `ToolError`s
  too: no linked account (`unauthorized`), a token without the tool's
  scope (`not_granted`, as on `/mcp/admin`), a refused coupon (its
  reason as the code), a cart tool called before the shopper has a cart
  (`no_cart`, `mcpsrv.noCart`, from `get_cart`, `update_cart_item`,
  `remove_cart_item`, `apply_coupon`, `remove_coupon` and
  `get_checkout_link`: the call named no cartId and no shopper is signed
  in, which the tool cannot tell from a caller that left out the id it
  holds, so its hint says to pass the id given, else what to do, and
  `apply_coupon`'s says to ask for the product first and never to add one
  only to try a code), the checkout store down
  (`errCheckoutUnavailable`, one value, `retryAfterSeconds` as an
  upstream outage), a new product a full cart has no room for
  (`cart_line_limit`, Django's `django.CartLineLimitError`, with the
  store's limit and what to do in the hint). The steps of the UCP checkout
  tools fail with one too, or with the lines the store refused
  (`django.CartLinesRefusedError`), but **UCP answers a refusal with a
  result, never with a tool error**: `refusalOf` turns either into the
  spec's messages, in one place for all five tools
  (`internal/mcpsrv/ucp_refusal.go`, `.claude/rules/ucp.md`, "A refusal is
  a result"). What stays a tool error there is `unavailable`,
  `throttled` and `unauthorized`, and what is refused before the platform is
  negotiated: arguments the input schema refuses, and a call without its
  profile or its idempotency key (`invalid`). A refusal a result carries is logged and counted by its
  code as a `ToolError`'s is (`mcptool.Refusal`). The codes, named as ACP's
  `Error` codes name the same state:
  - arguments the input schema cannot refuse: `invalid`
    (`invalidInput`);
  - a checkout no session is stored for: `not_found`
    (`errCheckoutGone`);
  - lines the store refused, each named with its reason:
    `out_of_stock`, `item_unavailable` (a product the store does not sell,
    or does not have), else Django's code (`quantity_too_large`); more
    different products than a cart may hold: `cart_line_limit`;
  - a checkout another request holds the lock of (`errCheckoutBusy`,
    send again shortly) and one whose completion may still be running
    (`errCompletionInFlight`, read it, never complete again):
    `conflict`;
  - a checkout canceled or with its order placed (`closedTo`), for
    good: `checkout_closed`, never retried. UCP defines no code for it
    (`error_code.json`), and ACP answers it with its 405;
  - not ready to complete, or no payment method: `missing`;
  - a payment method the delivery or this surface cannot take:
    `unsupported`;
  - not enough stock: `out_of_stock`;
  - a total that changed since the checkout showed it: `total_changed`,
    and a cart that changed since, at the same total or not:
    `cart_changed` (the refusal's checkout shows it now, see
    `.claude/rules/ucp.md`); legal texts changed since the checkout
    linked them: `legal_document_changed` (present the links of the
    refusal's checkout again), and a store with no text of one in the
    checkout's language: `legal_document_unavailable` (no retry corrects
    it);
  - an order placed whose checkout was not saved or not rendered:
    `order_placed`; an order the store has not confirmed:
    `order_outcome_unknown`, whose text says how long to wait and to
    send the same call again, its key included (`checkout.Flow.Resume`);
    an order whose payment link could not be made:
    `payment_link_failed`. Each hint says not to start another checkout.

  A cart tool's failure goes through `handlers.cartErr`, or
  `handlers.cartGoneErr` for a call on the cart itself (a line's or a
  product's 404 stays theirs). There a 404 with Django's code
  `cart_not_found` (`django.CodeCartNotFound`) or a 403 is the cart
  gone; a bare 404 is a feature gate's, answered `not_found` with
  `featureOff` on both surfaces. A cart the store no longer serves
  (`django.ErrCartUnreachable`, or the cart gone) is `not_found` on
  `/mcp`, whose agent owns its cart id and is told to create another
  with `create_cart` (`mcpCartGone`, for a call on the cart itself, and
  `add_to_cart`'s own wording). `update_cart_item` and
  `remove_cart_item` are `not_found` there too, but keep their own hint,
  "that cart line was not found; fetch the cart with get_cart"
  (`cartErr` with the line's not-found). In the chat it is the shopper's
  own browser cart, which a cart the model created would never replace
  and which the chat serves no `create_cart` for, so it is
  `cart_unreachable`: nothing changed, tell the shopper to reload the
  page and try again (`shopperCartUnreachable`, the same answer as a
  refused cart token). A checkout write that failed after another landed
  says so on top of its cause's hint (`withHint`). A list with nothing
  in it is `[]`, never `null`
  (`TestToolOutputsListNothingAsEmptyArrays`), and every output schema
  declares a list an `array`, not `["null","array"]`, on /mcp, the chat
  and /mcp/admin (`mcptool.OutputSchema`, which `mcptool.Add` gives a
  tool without a schema of its own): the SDK checks each result against
  it. No object in one is closed: a client checks results against the
  tool list it holds, which may be a release behind the pod that
  answers. `find_pickup_points` reads Django's 400 from BOX NOW's
  nearest lookup as no locker found: Django answers every BOX NOW
  refusal with it. Each point it finds carries its `destinationId`
  (`ucp.PickupLocation.DestinationID`), naming the point's own country
  (a BOX NOW locker BOX NOW gives none for is left out, as Django's
  locker sync leaves it out), which a UCP checkout's pickup method takes
  as `selected_destination_id`. Returning a plain Go error from a typed
  tool handler is fine — the SDK wraps it into exactly that; only a
  `*jsonrpc.Error` becomes a protocol error, so never return one for a
  business condition. The exceptions are the spec's own protocol errors:
  an idempotency key used for other arguments (`-32000`,
  `idempotency_conflict`, `errKeyReused`), and UCP discovery: a platform
  profile that cannot be fetched, validated or version-matched is the
  spec's transport error `-32001`, and a spent discovery budget (the
  shared one or the caller's share) is its retryable `-32000`, with
  `retry_after` the seconds until that budget has a token again
  (`ucp.DiscoveryRetryAfter`, `mcpsrv.negotiate`).

## How to add a tool

Each step names the guard that fails when it is skipped.

**A tool gated on a store feature** (`internal/mcpsrv/server.go`): a
`tool` in the toolset, wrapped in `onlyWith(<feature>On, …)`, with its
surface trait (`chatOnly`, `mcpOnly`, `account`) and an annotation from
`mcptool` (`ReadOnly`, `Adds`, `Replaces`, `Changes`); `mcptool.Add`
registers it, and its output lists nothing as `[]`. Guards:
`TestEveryToolIsAnnotatedAndTheListCacheable`,
`TestStoreIsServedOnlyTheToolsOfItsFeatures`,
`TestToolOutputsListNothingAsEmptyArrays`,
`TestARDCapabilitiesAreTheRegisteredTools` (discovery advertises it by
itself), `TestChatServerListsNoToolThatNeedsMeta`.
`.claude/rules/store-features.md`.

## Agent discovery

Agent discovery is the gateway's alone: `/.well-known/ard.json` and
`/.well-known/ai-catalog.json` are both cut from one entry
(`mcpsrv.storeEntry`), so they cannot drift from each other. The
Server Card is built apart (`ServerCardHandler`) and lists no tools;
the entry takes its name, title and description from the same identity
(`mcpsrv.IdentityFor`), and `TestARDEntryNamesWhatTheServerCardReports`
holds the two to it. `identifier` is `urn:air:<primary domain in
ASCII>:mcp:store`, and the entry and the Server Card's endpoint name
the primary domain too, because a client refuses to link an account on
a host other than the resource the OAuth metadata names; `capabilities` come from the same `toolset` that
`NewServer` registers for the store's features (`toolNamesFor`), so a
new tool is advertised automatically and a switched-off one is not;
`representativeQueries` sit beside the tool definitions. Both share
`/mcp`'s agent-commerce gate (a store without it gets the same 404),
and the Server Card's CORS, ETag and cache headers.
