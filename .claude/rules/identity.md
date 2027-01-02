---
paths:
  - "internal/identity/**"
  - "internal/mcpsrv/account*.go"
  - "internal/mcpsrv/post.go"
  - "internal/adminmcp/identity.go"
---

# Bearer verification (`internal/identity`)

This rule applies when changing bearer verification on `/mcp` or `/mcp/admin`, or changing `/mcp`'s linked-account OAuth challenge.

## Shared verifier (`Verifier[P]`)

- Cache probe verdicts for `60s`, keyed by `SHA-256(schema, token)` so a verdict for one store never answers for another.
- Bound the cache at `4096` entries. When full, `evictLocked` drops expired entries first, then the least recently used entry — never flush the whole cache.
- Cache valid tokens and Django `401` (invalid) verdicts only. Return every other result uncached.
- Never share a `Verifier` instance between `/mcp` and `/mcp/admin`, because cache keys do not include the server name. Separate types enforce this: `Verifier[*django.AgentProfile]` for `/mcp` and `Verifier[*django.StaffProfile]` for `/mcp/admin`.
- Coalesce concurrent probes for an uncached token with singleflight. Do not start a probe for an already-cancelled context. Detach the probe from callers so it finishes and caches its verdict even if waiters leave; Django client retries bound it to `3 × UPSTREAM_TIMEOUT + 0.5s`.

## Refusal mapping (`Refuse`)

Both MCP servers map unverified bearers through `Refuse`:

| Probe outcome | HTTP response | Notes |
|---|---|---|
| Invalid token | `401` + RFC 9728 `WWW-Authenticate` (`WriteChallenge`) | Names the server's own protected-resource metadata |
| Django `404` | `404` | Store switched a feature off before this pod's tenant cache refreshed; on `/mcp` with `customerAccounts` turned off, bearer calls get `404` until cache refresh (up to ~2 `TENANT_CACHE_TTL`s), while guest calls still get `200` |
| Django `429` | `429` + `Retry-After` | Forwarded from Django |
| Caller hung up | `503` | No error log line |
| Any other error | `503` | Logged with `server` (`mcp` or `mcp_admin`) under the refused request's own `request_id` (`.claude/rules/httpmw-obs.md`) |

## `/mcp` optional auth and account challenge

- Verify a present `Authorization: Bearer` against Django `/agent/me` (`NewShopperVerifier`; a `403` there still means a valid token lacking the `profile` scope).
- When `customerAccounts` is off for a store, ignore the bearer (matching Django) and treat the request as a guest with no probe and no challenge. That store serves no account tools, so an anonymous call hits the SDK's unknown-tool error unchallenged, and `orderNotOpened` does not tell the caller to sign in.
- Let anonymous requests pass unless a JSON-RPC message calls an account tool. Then `mcpsrv.RequireLinkedAccount` answers `401` with a challenge naming the scopes of every account tool the store serves (`accountScopes`), because MCP clients only start OAuth on `401`.
- Parse request bodies in `calledTools` using the MCP SDK's exact rules: enforce `sdkMaxDepth` before decoding (passing deeper bodies undecoded for the SDK to reject), support batches, match keys case-sensitively, and read only the first JSON value. Challenge if any message in the batch calls an account tool.
- Account tools (`account` in `internal/mcpsrv/server.go`) are `/mcp`-only (never registered on the chat server) and forward the bearer to Django for scope enforcement.
