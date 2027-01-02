---
paths:
  - "internal/httpsig/**"
  - "internal/mcpsrv/signature.go"
  - "internal/mcpsrv/order.go"
  - "internal/ucp/keys.go"
  - "internal/ucp/keys_upkeep.go"
  - "internal/ucp/platform_url.go"
  - "internal/ucp/profiles.go"
  - "internal/ucp/signer.go"
  - "internal/ucp/webhook.go"
  - "internal/server/internalapi.go"
  - "cmd/ucp-sign/**"
---

# UCP signatures and signing keys

Read this before you change how a platform's signature on `/mcp` is verified, how an order webhook is signed, or how a
store's signing key is kept. What the webhooks carry and when they are retried is in
[docs/ucp-orders.md](../../docs/ucp-orders.md).

| File | Holds |
|---|---|
| `internal/httpsig` | RFC 9421 signatures with RFC 9530 `Content-Digest`: `Sign` and `Verify` |
| `internal/mcpsrv/signature.go` | Which requests to `/mcp` are verified, and how a refusal is answered |
| `internal/ucp/signer.go`, `profiles.go` | The platform's keys, from its profile |
| `internal/ucp/keys.go`, `keys_upkeep.go` | The stores' own signing keys, and the check of their encryption key at start |
| `internal/ucp/webhook.go` | Signing and sending one order webhook |
| `cmd/ucp-sign` | Signs requests to a running gateway as a platform, for the runbook and the staging check |

## Who must sign

The policy is fixed. There is no setting for it.

| Request | Rule |
|---|---|
| `get_order` | Must be signed. Unsigned it is 401 `signature_missing`, without `WWW-Authenticate`, because no OAuth sign-in answers it |
| A signed `create_checkout` | The checkout belongs to the signer (`Session.Platform`). Every later call on it, and a create that would take its cart, must come from the same signer. Others get the missing-session answer |
| An unsigned `create_checkout` | Allowed, because the spec makes signing a SHOULD there. Any caller reaches the checkout |
| The other checkout tools | Signed or not. Requiring it is a release of its own, never a setting |

## Which signatures are verified

`VerifyPlatformSignature` runs after the identity middleware and before the MCP handler.

- It verifies a request that carries `Signature-Input` or `Signature`, when it also names its platform in
  `UCP-Agent` or calls a tool marked `signed`.
- A signature on any other request is not UCP's to judge. An agent that signs all its traffic sends one. That
  request is served as unsigned.
- The keys are the top-level `keys[]` of the profile that `UCP-Agent` names.
- A `keyid` that the cached profile does not publish makes the gateway fetch the profile again, at most once
  a minute for each origin (`Refresh`). Only a profile that was fetched replaces the cached one.
- The signer is the profile's URL, normalized (`NormalizeProfileURL`): scheme and host in lower case, the
  host as an IDNA A-label, no default port, `/` for an empty path, no fragment.
- **Identity binding.** A tool call that names another platform in `meta.ucp-agent.profile` is
  `signature_invalid`. It is checked before the handler and again in `negotiate`.
- The body is read once, for this check and for the account challenge (`readPost`).

## Rules of `httpsig.Verify`

- Try each signature on its own. One that verifies is enough. At most `httpsig.maxSignatures` are tried.
- Skip a signature with a tag other than `web-bot-auth`.
- Refuse an `alg` parameter. The algorithm is the key's: ES256, ES384 or Ed25519, with ECDSA as fixed-width
  `r||s`.
- The `keyid` of a `web-bot-auth` signature must be its key's RFC 7638 thumbprint.
- Skip a key marked `use: enc`, or one whose `key_ops` leave out `verify`. A key that cannot be decoded is
  skipped too, and never fails the profile.
- Check `created` and `expires` against `UCP_SIGNATURE_MAX_AGE` and `UCP_SIGNATURE_CLOCK_SKEW` only when the
  signature carries them. UCP's protection against replay is the idempotency key.
- `@authority` is the request's `Host`, with the default port of either scheme dropped, because TLS ends at
  Traefik.

A signature must cover each of these whole, without a parameter:

| Component | When |
|---|---|
| `@method`, `@authority`, `@path` | Always |
| `@query` | The URL has one |
| `content-digest`, `content-type` | There is a body |
| `ucp-agent`, `idempotency-key` | The request carries them |
| `signature-agent` | The request carries it. It may also be covered by the member keyed by the signature's label |

A covered field takes no parameter but `key` (RFC 9421 §2.1.2).

## How a failed check is answered

The answer comes before the MCP handler, with UCP's HTTP status and a JSON-RPC error.

| Cause | HTTP | JSON-RPC |
|---|---|---|
| `signature_invalid`, `key_not_found`, `signature_missing` | 401 | -32000 |
| `digest_mismatch`, `algorithm_unsupported` | 400 | -32600 |
| The platform's profile cannot be used | 400, 424 or 422 | -32001 |
| The discovery budget is spent | 503 with `Retry-After` | -32000 |
| The caller left during the check | 503, and no log line | -32000 |

## A store's signing key is sealed at rest

Each store has one ES256 key. It signs the store's order webhooks, and its public half is in the store's
profile. Redis, its AOF files and their backups sit outside the process, so the key is stored encrypted.

- `ag:{schema}:ucp:signing_key:es256:aes256gcm` holds the private scalar, sealed with AES-256-GCM under
  `SIGNING_KEY_ENCRYPTION_KEY`.
- The purpose and the store's schema are its associated data (`sealContext`). So a record copied to another
  store does not open.
- **Never mint a key over a record that does not open.** Return an error. A new key would rotate the store's
  published key under the platforms that verify against it.
- The records have no TTL, and `redis-gateway` runs `noeviction`, so nothing evicts them.
- A pod holds a key in memory from its first use.

At start, `AwaitKEK` tries the encryption key on the sealed records in Redis:

1. It retries until Redis answers. An attempt that ran out of time keeps its SCAN cursor, so a scan longer
   than one attempt still ends.
2. Until the check has passed (`Checked`), the pod is not ready and signs no webhook.
3. The process exits only when Redis holds sealed keys and the encryption key opens none of them.

Creating or rotating a key is in [docs/runbook/operations.md](../../docs/runbook/operations.md), "The stores'
signing keys".
