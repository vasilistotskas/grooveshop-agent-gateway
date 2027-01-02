---
paths:
  - "internal/mcptool/**"
  - "internal/mcpsrv/**"
  - "internal/adminmcp/**"
  - "internal/chat/bridge.go"
  - "internal/modelloop/bridge.go"
---

# MCP tools (`internal/mcptool`, `/mcp`, chat, `/mcp/admin`)

This rule applies when changing MCP tool registration, tool error formatting, output schemas, unit pricing, or agent discovery across all three MCP servers.

## Registration, logging, and safety (`internal/mcptool`)

Register every tool on `/mcp`, chat, and `/mcp/admin` through `mcptool.Add`.

- **Annotations and titles**: give every tool an annotation (`mcptool.ReadOnly`, `Adds`, `Replaces`, or `Changes`; none open-world) with its title. `Add` sets both `annotations.title` and `Tool.Title` because older `2025-03-26` clients read only `annotations.title`.
- **Output schemas**: represent empty lists as `[]`, never `null` (`TestToolOutputsListNothingAsEmptyArrays`). `mcptool.OutputSchema` declares lists as `array` (never `["null","array"]`) and leaves objects open so clients a release behind still validate responses.
- **Untrusted text**: wrap customer- or store-authored text with `MarkUntrusted`, and append `UntrustedNote` to the tool description (`get_brand_guide` uses `adminmcp.brandGuideUntrustedNote`). On `/mcp` and chat, `get_product_reviews` marks reviewer names and comments.
- **Call logging and metrics**: `Add` logs one info line (`"tool call"`) with `server` (`ServerMCP`, `ServerChat`, `ServerAdmin`, `ServerBuilderAssistant`), tool name, outcome (`ok`, error code, `error`, or `panic`), duration, and up to `maxLoggedProblems` problem entries (`code`, `page`, sanitised `path` replacing non-identifier segments with `"…"`). Never log arguments, results, or problem messages/details. Count calls on `gateway_tool_calls_total{server,tool,outcome}`, folding store/coupon codes to `mcptool.OutcomeRefused`.
- **SDK validation refusals**: unknown tools and schema-invalid arguments on `/mcp` and `/mcp/admin` are rejected by the SDK without logging or counting (prevents log floods). In-process AI bridges (`modelloop.Bridge.Call`) log model argument mistakes once at warn via `Recorder.Refused` (matching the SDK's `validating "arguments": ` prefix) with schema keyword and sanitised path, counting them as `invalid`.
- **Request framing**: `mcptool.ReadBody` reads POST bodies once under SDK size bounds. Reject JSON-RPC batches with `400` when `Mcp-Protocol-Version` is `2025-06-18` or later (removed batching), or when earlier versions (including no header, treated as `2025-03-26`) exceed `MaxBatchMessages` (`8`).
- **Panics and shutdown**: `Add` recovers handler panics (`.claude/rules/httpmw-obs.md`) and cancels handler contexts at shutdown via `httpmw.ErrShuttingDown` (`.claude/rules/shutdown.md`).
- **List caching**: `mcptool.Cacheable` sets `TENANT_CACHE_TTL` caching on `tools/list` (`public` on `/mcp`, `private` on `/mcp/admin`). Clients can see a toggled feature's tools for up to ~3 TTLs, but server execution still enforces the pod's feature set and Django's gates.

## Unit pricing

Every `/mcp` or chat tool returning a product price must include Django's `pricePerUnit` (`pricePerUnitOf`, with `priorPrice` unit price after it) for Directive 98/6/EC, and end its description with `sayPerUnit` (`TestToolsWithAPriceTellTheAppToSayThePricePerUnit`). Never compute unit prices in the gateway. Checkout quote lines (UCP/ACP) and staff reads (`/mcp/admin`) omit it because Django sends none there.

## Tool failures and error codes

Business failures return `CallToolResult{IsError: true}` containing a JSON `mcptool.ToolError` (returning a plain Go error from a typed handler produces this). Never return a `*jsonrpc.Error` for a business condition, except the two protocol errors below.

- **Django failures (`upstreamErr`)**: render `code`, `detail` (or validation `fields`), optional `problems` (`{Page, Path, Code, Message, Detail}` where `Detail` is marked `Untrusted`), `retryAfterSeconds` on throttles, and a `hint`. Return `unavailable` on `5xx` or network errors with no raw upstream text.
- **403 mapping**: map to `not_found` on `/mcp` and chat; on `/mcp/admin`, map to `agent_cannot_publish` when Django returns that code, else `not_allowed` (`.claude/rules/adminmcp.md`).
- **Staff actions and builder errors (`/mcp/admin`)**: `adminmcp.actionErr` preserves Django's action codes (`scope_not_granted`, `permission_denied`, `unknown_action`, `400` fields as `problems`, `409`). Proposal states use `awaiting_approval`, `proposal_declined`, `proposal_expired`. A lost write-action answer is `outcome_unknown` (never retry blindly); a lost read-action answer is `unavailable` with `retryAfter`. Builder `409` maps `*django.BuilderRevisionConflict` to `revision_conflict` with revision/time in the hint (never the saver's name, which `get_page` marks untrusted); `400` maps `*django.BuilderDocumentInvalid` into `problems`.
- **Gateway-minted codes**: `unauthorized` (no linked account), `not_granted` (missing token scope), coupon refusal reason codes, `no_cart` (`mcpsrv.noCart` on cart tools without `cartId` or signed-in shopper; `apply_coupon` tells the model to ask for a product first, never add one just to test a code), `errCheckoutUnavailable` (with `retryAfterSeconds`), and `cart_line_limit` (`django.CartLineLimitError`).
- **Cart tool errors (`handlers.cartErr` / `handlers.cartGoneErr`)**: a `404` with `django.CodeCartNotFound` or a `403` means the cart is gone; a bare `404` is a feature gate (`not_found` + `featureOff`). On `/mcp`, an unreachable or gone cart is `not_found` telling the agent to call `create_cart` (`update_cart_item` and `remove_cart_item` keep the line-not-found hint). In chat, it is `cart_unreachable` telling the shopper to reload the page (never create a new cart). A checkout write that failed after another landed prepends that fact via `withHint`.
- **Pickup points**: `find_pickup_points` treats Django's `400` from BOX NOW's nearest lookup as no locker found. Each returned point carries `destinationId` (`ucp.PickupLocation.DestinationID`) with its country; lockers without a country are omitted.
- **UCP checkout refusals**: the five canonical UCP tools answer business refusals as structured results via `refusalOf` (`internal/mcpsrv/ucp_refusal.go`, `.claude/rules/ucp.md`), logged and counted via `mcptool.Refusal`. Only `unavailable`, `throttled`, `unauthorized`, and pre-negotiation input errors (`invalid`) remain tool errors.

| UCP refusal code | Meaning |
|---|---|
| `invalid` | Input error past the schema (`invalidInput`) |
| `not_found` | Checkout session not stored (`errCheckoutGone`) |
| `out_of_stock`, `item_unavailable`, `quantity_too_large`, `cart_line_limit` | Store line refusals or full cart |
| `conflict` | Session lock held (`errCheckoutBusy`, retry shortly) or completion in flight (`errCompletionInFlight`, read instead of completing again) |
| `checkout_closed` | Canceled or completed checkout (`closedTo`, never retry) |
| `missing` | Not ready to complete or missing payment method |
| `unsupported` | Payment method unsupported for delivery or surface |
| `total_changed`, `cart_changed`, `legal_document_changed` | Drift since last shown; refusal carries refreshed checkout |
| `legal_document_unavailable` | No legal text in checkout language (not retryable) |
| `order_placed`, `order_outcome_unknown`, `payment_link_failed` | Order placed/unconfirmed/link failed; never start a new checkout (`order_outcome_unknown` says to retry the same call with the same key) |

- **JSON-RPC protocol errors (the only two exceptions)**:
  - `-32000` (`idempotency_conflict`, `errKeyReused`): idempotency key reused with different arguments.
  - `-32001` / `-32000` (UCP discovery, `mcpsrv.negotiate`): `-32001` when a platform profile cannot be fetched, validated, or version-matched; `-32000` with `retry_after` (`ucp.DiscoveryRetryAfter`) when the discovery budget is exhausted.

## How to add a feature-gated tool

1. Add the `tool` in `internal/mcpsrv/server.go`, wrapped in `onlyWith(<feature>On, ...)` (`.claude/rules/store-features.md`) and its surface trait (`chatOnly`, `mcpOnly`, or `account`).
2. Add a `mcptool` annotation (`ReadOnly`, `Adds`, `Replaces`, or `Changes`) and register via `mcptool.Add`.
3. Ensure empty slices serialise as `[]`.

Guards: `TestEveryToolIsAnnotatedAndTheListCacheable`, `TestStoreIsServedOnlyTheToolsOfItsFeatures`, `TestToolOutputsListNothingAsEmptyArrays`, `TestARDCapabilitiesAreTheRegisteredTools`, `TestChatServerListsNoToolThatNeedsMeta`.

## Agent discovery

- `/.well-known/ard.json` and `/.well-known/ai-catalog.json` share one entry (`mcpsrv.storeEntry`), keeping them identical.
- `ServerCardHandler` builds `/mcp/server-card` without tools, using the same `mcpsrv.IdentityFor` (`TestARDEntryNamesWhatTheServerCardReports`).
- `identifier` is `urn:air:<primary domain in ASCII>:mcp:store`, and endpoints use the primary domain so OAuth account linking matches the resource metadata.
- `capabilities` come from `toolNamesFor` on the store's feature-filtered `toolset`; `representativeQueries` live beside the tool definitions.
- Discovery endpoints share `/mcp`'s agent-commerce gate (`404` when off) and the Server Card's CORS, `ETag`, and cache headers.
