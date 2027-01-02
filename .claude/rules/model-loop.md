---
paths:
  - "internal/modelloop/**"
  - "internal/ai/**"
  - "internal/chat/turn.go"
  - "internal/builderassistant/service.go"
---

# The shared AI model loop

Read this before you change how the gateway calls a store's AI model, or how its use is limited and counted. The
shopping chat and the page editor's assistant both run on `internal/modelloop` and `internal/ai`.

What each surface streams is in [chat-sse-contract.md](chat-sse-contract.md) and
[builder-assistant-sse.md](builder-assistant-sse.md).

## One turn (`modelloop.Run`)

- A turn makes at most a set number of model calls, within a deadline counted from its start.
- The deadline bounds the model calls and when a tool call may start. **It never cuts a tool call already running,**
  because a change the store accepted would go unrecorded. Only the person's hang-up or the shutdown does.
- The client is built once, without SDK retries.
- Text that follows an earlier call's words starts with a blank line (`modelloop.paragraphBreak`).
- Show tool progress around every call. One that the person's hang-up or the shutdown cuts still ends with
  `error`, before the turn's own end.

### The last call

- Offer no tools on the last call. Some providers ignore `tool_choice: none`. Tool calls that come back anyway
  are not run.
- After rounds of tools, tell the model in that call's **system prompt** to answer now
  (`modelloop.lastCallInstruction`). Without it Claude can end with no text. As a user message after the tool
  results, Mistral refuses it. It is never stored.

### Which responses count

- Only one that finished as `tool_calls` or `stop` (`modelloop.completeFinishes`). Gemini streams a tool call
  with `stop`.
- One cut by its token cap, a content filter or a stream without a finish fails the turn, on the last call
  too. None of its tool calls run, and its words are no answer.
- Gemini streams each call of a parallel batch without an `index`. `modelloop.toolCallIndexes` gives each its
  own by its id. Otherwise the calls merge into one unknown tool.
- Echo a tool call's `extra_content` on the assistant message. Gemini refuses the next request without it.

### A turn without an answer

When no words reached the person, say the localized "needed more steps" message and log a warning with how the
last call ended (`modelloop.Unanswered`): the number of model calls, `finish_reason`, `unrun_tool_calls` and
`unoffered_tool_calls`. The names are only those of tools the turn offered. Any other is only counted, because
a name the model made up can carry the person's words.

## When the provider fails

- A throttle, as a 429 or as an error inside the stream (`modelloop.Describe`), ends the turn after one call
  as `rate_limited`, with `retryAfter` when the provider named a wait.
- Log the provider's answer, the request's method, URL and headers with credentials redacted, and its shape
  (`upstream_request_shape`): roles, tool calls, parameters, tool names, and every other text by its length.
- **Never log the request's body.** It holds what a shopper wrote, or a page that is not published.

## Turn quotas and the monthly budget

| Limit | Counted in | Counts |
|---|---|---|
| `ai.Quota` | Redis, shared by every pod | Turns, per store per clock hour and per person per UTC day |
| `ai.Budget` | Django (`/api/v1/tenant/ai-usage`) is the only record. Redis (`ag:{schema}:ai:budget:v2`) caches `ok` or `exhausted` for `AI_BUDGET_CHECK_TTL` | The store's tokens in the month, for the chat and the assistant together |

- Both are checked before any model call. A turn the quota refuses spends from neither of its windows.
- Redis or Django failing either check, or a renewal date that does not parse, is 503. Never let the turn run.
- A cached `exhausted` carries Django's `resetsAt`. Version the key with that shape.

After every turn that reached the model, finished or failed, `modelloop.Reporter` adds the input and output
tokens to Django's record:

- It runs after the last event is written, on `context.WithoutCancel`, bounded by `UPSTREAM_TIMEOUT`. That fits
  the shutdown's final window.
- Django's answer then refreshes the cache. `exhausted` is written over anything. `ok` is written only where
  nothing is cached (`SET NX`), so that an older `ok` never reopens a store that Django refused. A raised
  budget therefore takes effect when the entry expires.
- A failed report is logged at error and counted in `gateway_ai_usage_report_failures_total`.
- A provider reports a call's tokens only in its stream's last chunk. A call cut before that counts nothing,
  though the provider bills its prompt. The turn quota bounds that spend.
