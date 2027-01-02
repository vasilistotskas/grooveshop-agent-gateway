---
paths:
  - "internal/identity/**"
  - "internal/mcpsrv/account*.go"
  - "internal/mcpsrv/post.go"
  - "internal/adminmcp/identity.go"
---

# Bearer verification (`internal/identity`)

Read this before you change how `/mcp` and `/mcp/admin` verify a bearer token, or when `/mcp` asks a client to link an
account. The code wins over this page.

## The verifier (`Verifier[P]`)

- It caches a verdict for 60 seconds, under SHA-256 of the store's schema and the token. So a verdict for one
  store never answers for another.
- It caches a valid token, and Django's 401. Any other result is returned and not cached.
- It holds at most 4096 entries. A full one drops the expired entries, else the least recently used
  (`evictLocked`). Never empty the whole cache.
- **Use one instance for each server, never a shared one.** The key names no server, so a shopper's verdict
  could stand for a staff one. The types keep them apart: `Verifier[*django.AgentProfile]` for `/mcp`,
  `Verifier[*django.StaffProfile]` for `/mcp/admin`.
- Concurrent calls with one uncached token share one probe. A caller whose context has ended starts none.
- The probe is detached from its callers. It ends within three `UPSTREAM_TIMEOUT`s and half a second, and its
  verdict is cached even after the last caller left.

## How a bearer is refused (`Refuse`)

Both servers answer through `Refuse`:

| The probe found | Answer |
|---|---|
| An invalid token | 401 with the RFC 9728 `WWW-Authenticate` challenge, which names the server's own metadata (`WriteChallenge`) |
| Django's 404: the store switched something off | 404 |
| Django's 429 | 429 with its `Retry-After` |
| The caller hung up | 503, and no error line |
| Anything else | 503, logged with `server` under the refused request's own id, even when another request started the probe |

For a surface that was switched off, that 404 is what the gateway's own gate answers once its copy of the store
is fresh. For customer accounts it is not. Until this pod's copy says that accounts are off, at most about two
`TENANT_CACHE_TTL`s, a call on `/mcp` with a bearer is a 404 and a guest's is a 200.

## `/mcp`: signing in is optional

- Verify a bearer that is present against Django's `/agent/me` (`NewShopperVerifier`). A 403 there is a valid
  token without the `profile` scope.
- On a store with `customerAccounts` off, ignore the bearer, as Django does: the call is a guest's, with no probe
  and no challenge. Such a store serves no account tool, so a call to one is the SDK's unknown tool. And an
  order that cannot be opened is not answered "sign in" (`orderNotOpened`).
- Let anonymous requests pass, except one that calls an account tool. It gets the 401 challenge with the scopes
  of every account tool the store serves (`mcpsrv.RequireLinkedAccount`), because a client starts OAuth on a 401
  and on nothing else.

The middleware must read a body exactly as the MCP SDK does (`calledTools`), or it would judge another call than
the one that runs:

- Apply the SDK's nesting bound (`sdkMaxDepth`) before decoding. Pass a deeper body on, and the SDK refuses it.
- Read batches, match keys by case, and take only the first JSON value.
- Challenge when any message of a batch calls an account tool.

## Account tools

- They forward the bearer, and Django enforces the scopes.
- Each carries its scope on its definition (`account` in `internal/mcpsrv/server.go`). The challenge reads the
  scopes from there (`accountScopes`).
- They are on `/mcp` only. The chat's server does not register them.
