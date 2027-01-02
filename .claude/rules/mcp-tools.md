---
paths:
  - "internal/mcptool/**"
  - "internal/mcpsrv/**"
  - "internal/adminmcp/**"
  - "internal/chat/bridge.go"
  - "internal/modelloop/bridge.go"
---

# MCP tools

Read this before you add or change a tool on any of the three MCP servers: `/mcp` for shoppers' agents, the chat's own
server, and `/mcp/admin` for a store's team. The code wins over this page.

| Before you change | Read |
|---|---|
| What a tool answers when it fails | [mcp-tool-errors.md](mcp-tool-errors.md) |
| The discovery documents | [mcp-discovery.md](mcp-discovery.md) |
| Which store gets which tool | [store-features.md](store-features.md) |
| A UCP checkout tool | [ucp.md](ucp.md) |
| A staff tool | [adminmcp.md](adminmcp.md) |

## Register every tool through `mcptool.Add`

`Add` gives a tool these, so never register one with the SDK directly:

- **One log line for each call** that reaches the handler ("tool call"): the server (`ServerMCP`, `ServerChat`,
  `ServerAdmin`, `ServerBuilderAssistant`), the tool, the outcome and the duration.
- **One count** on `gateway_tool_calls_total{server,tool,outcome}`. A code that Django or a coupon gave is
  counted as `refused` (`mcptool.OutcomeRefused`), because its values are not the gateway's. The log line keeps
  the code.
- **Recovery of a panic** ([httpmw-obs.md](httpmw-obs.md)): the caller gets `unavailable`.
- **The shutdown cut** on the handler's context, on any protocol ([shutdown.md](shutdown.md)).
- **An output schema** in which every list is an `array` (`mcptool.OutputSchema`).

### Annotations and title

- Give each tool one annotation: `mcptool.ReadOnly`, `Adds`, `Replaces` or `Changes`. None of them is open-world.
- The annotation takes the title. `Add` sets it as `Tool.Title` too, because a client on protocol 2025-03-26
  reads only `annotations.title`. The transport assumes that protocol for a request that names none.

### Answers

- Answer an empty list as `[]`, never `null` (`TestToolOutputsListNothingAsEmptyArrays`). The SDK checks each
  result against the schema.
- Leave objects in an output schema open. A client checks results against the tool list it holds, which can be
  a release older than the pod that answers.

### Text that someone else wrote

- Mark it with `mcptool.MarkUntrusted`, and add `UntrustedNote` to the tool's description. Otherwise a
  customer's words could instruct the model.
- `get_product_reviews` marks the reviewer's name and comment, because the chat reads them into a model that
  holds cart tools.
- `get_brand_guide` has a note of its own (`brandGuideUntrustedNote`), because the model should follow that text
  for wording and style.

## What the log may hold

- Never log arguments, results, or the message or detail of a problem. They can carry what a person wrote.
- A refusal with problems logs each as its code, page and path, at most `maxLoggedProblems`, then a count. A
  path segment that is not an identifier becomes "…", because a path can hold a key the model made up.

Some calls never reach a handler. The SDK refuses an unknown tool, and arguments that fail the schema.

| Server | Such a call |
|---|---|
| `/mcp`, `/mcp/admin` | Neither logged nor counted, because an outside agent could flood the log |
| The chat and the editor's assistant, through `modelloop.Bridge.Call` | Logged once at warn and counted as `invalid` (`Recorder.Refused`), with the schema keyword and path and never the values. It recognises the SDK's text `validating "arguments": ` |

## Request bodies

`mcptool.ReadBody` reads each POST to `/mcp` and `/mcp/admin` once, within the SDK's own bound, before anything
decodes it. It refuses a JSON-RPC batch with 400:

- on protocol 2025-06-18 or later, which removed batches;
- on an earlier protocol, or without a version header, when it holds more than `MaxBatchMessages`.

## How long a client may keep the list

`mcptool.Cacheable` lets a client keep `tools/list` for `TENANT_CACHE_TTL`: public on `/mcp`, private on
`/mcp/admin`.

A pod can serve a store's features up to about two TTLs old. So a client can list the tools of a switched
feature for about three. A call is still checked, first by the pod's copy of the features and then by Django.

## Prices carry the price per unit

Directive 98/6/EC requires it beside a product's price.

- A tool on `/mcp` or the chat that answers a product's price answers Django's price per unit too, in one
  `pricePerUnit` string (`pricePerUnitOf`): "8.67 EUR per litre", followed by the one at `priorPrice`.
- End the tool's description with `sayPerUnit` (`TestToolsWithAPriceTellTheAppToSayThePricePerUnit`). The chat's
  prompt says the same.
- Never work one out in the gateway. Django sends none for the lines of a checkout quote or for the staff
  product reads, so those answers have none.

## How to add a tool that depends on a store feature

1. Add a `tool` to the toolset in `internal/mcpsrv/server.go`, wrapped in `onlyWith(<feature>On, …)`.
2. Give it its surface trait when it is not for both: `chatOnly`, `mcpOnly` or `account`.
3. Give it an annotation from `mcptool`.
4. Make its output list nothing as `[]`.

Discovery advertises it by itself. These tests fail when a step is skipped:

- `TestEveryToolIsAnnotatedAndTheListCacheable`
- `TestStoreIsServedOnlyTheToolsOfItsFeatures`
- `TestToolOutputsListNothingAsEmptyArrays`
- `TestARDCapabilitiesAreTheRegisteredTools`
- `TestChatServerListsNoToolThatNeedsMeta`
