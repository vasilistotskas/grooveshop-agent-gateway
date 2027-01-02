---
paths:
  - "internal/mcpsrv/discovery*.go"
  - "internal/mcpsrv/servercard*.go"
  - "internal/mcpsrv/server.go"
  - "testdata/schemas/mcp/**"
---

# Agent discovery

Read this before you change the public documents that tell an agent what a store's `/mcp` offers.

| Document | Built by |
|---|---|
| `/.well-known/ard.json`, `/.well-known/ai-catalog.json` | One entry, `mcpsrv.storeEntry`, so they cannot differ |
| `/mcp/server-card` | `ServerCardHandler`. It lists no tools, which a client reads from `tools/list` |

- All take the name, title and description from `mcpsrv.IdentityFor`
  (`TestARDEntryNamesWhatTheServerCardReports`).
- The Server Card's name, title and version are those of `initialize`.
- The AI Catalog carries the full entry, name and description included, because Lighthouse checks it against the ARD
  schema.
- `identifier` is `urn:air:<primary domain in ASCII>:mcp:store`.
- Every endpoint names the store's **primary** domain. A client refuses to link an account on a host other than
  the resource that the OAuth metadata names.
- `capabilities` come from the same `toolset` that `NewServer` registers for the store's features
  (`toolNamesFor`). So a new tool is advertised by itself, and a switched-off one is not.
- `representativeQueries` stand beside the tools' definitions.
- The documents share the agent-commerce gate of `/mcp`. A store without it answers the same 404.
- They share CORS, the ETag and the cache headers.
