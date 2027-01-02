---
paths:
  - "internal/httpsig/**"
  - "internal/mcpsrv/signature.go"
  - "internal/ucp/keys.go"
  - "internal/ucp/profiles.go"
  - "internal/ucp/webhooks.go"
  - "internal/ucp/signer.go"
  - "internal/server/internalapi.go"
  - "cmd/ucp-sign/**"
---

# UCP signatures, signing keys, and order webhooks

This rule applies when changing RFC 9421 signing/verification, `/mcp` platform signature enforcement, sealed tenant signing keys, or order webhook delivery. For the full outbox status table and `get_order` rules, see [docs/ucp-checkout-and-webhooks.md](../../docs/ucp-checkout-and-webhooks.md).

## RFC 9421 verification (`internal/httpsig`)

`internal/httpsig` implements RFC 9421 HTTP message signatures with RFC 9530 `Content-Digest` (`Sign` for order webhooks, `Verify` for inbound platform requests) using `github.com/dunglas/httpsfv`.

- **Identity Resolution Algorithm**: verify each signature independently (at most `httpsig.maxSignatures`); one valid signature suffices. Skip tags other than `web-bot-auth`.
- **Algorithms and keys**: reject any `alg` parameter — derive the algorithm from the JWK (`ES256`, `ES384`, `Ed25519`; ECDSA as fixed-width `r||s`). Require `keyid` on `web-bot-auth` signatures to equal the key's RFC 7638 thumbprint. Skip keys marked `use: enc` or missing `verify` in `key_ops`, and skip undecodable keys without failing the whole profile.
- **Required covered components**: `@method`, `@authority` (`Host` with default port stripped, since TLS ends at Traefik), `@path`, `@query` (when present), `content-digest`, `content-type`, each present `ucp-agent` and `idempotency-key`, and `signature-agent` (whole or keyed by signature label). Allow only the `key` parameter on covered fields (RFC 9421 §2.1.2).
- **Refusal codes**: `signature_invalid`, `key_not_found`, `digest_mismatch`, `algorithm_unsupported`.

## Platform signature policy on `/mcp` (`mcpsrv.VerifyPlatformSignature`)

Runs after identity middleware (reading the POST body once via `readPost` for both signature check and account challenge):

- **When verified**: verify any UCP request carrying `Signature-Input`/`Signature` (one with `UCP-Agent` or calling a `signed` tool) against `keys[]` in the `UCP-Agent` profile (`ucp.ProfileResolver.VerifyRequest`). Refresh the profile at most once per origin TTL floor on unknown `keyid`. Serve non-UCP signed requests as unsigned.
- **Identity binding**: normalize the signer URL (`NormalizeProfileURL`: lowercase scheme/host, IDNA A-label, drop default port, empty path → `/`, no fragment) and store in request context. If `meta.ucp-agent.profile` disagrees with the verified signer, reject with `signature_invalid` (`checkSigner`).
- **Fixed policy (no toggle)**:
  - `get_order` (`signed`) requires a valid signature; unsigned calls return `401` `signature_missing` with no `WWW-Authenticate`.
  - Signed `create_checkout` binds `Session.Platform` to that signer; unsigned creates remain open to any caller on `/mcp`.
  - Enforce `UCP_SIGNATURE_MAX_AGE` and `UCP_SIGNATURE_CLOCK_SKEW` only when `created`/`expires` are present.
- **Pre-handler errors**: `401` / `-32000` (`signature_invalid`, `key_not_found`), `400` / `-32600` (`digest_mismatch`, `algorithm_unsupported`), discovery failure (`-32001` with `400`/`424`/`422`, or `503` when budget exhausted), caller disconnect (`503`, no log line).
- `cmd/ucp-sign` signs requests as a platform (`ucp.SignRequest`) for staging checks and runbooks.

## Sealed tenant signing keys (`internal/ucp/keys.go`)

- Store each tenant's ES256 private scalar sealed at rest in Redis under `ag:{schema}:ucp:signing_key:es256:aes256gcm` (no TTL; `redis-gateway` runs `noeviction`) using AES-256-GCM (`cipher.NewGCMWithRandomNonce`) under `SIGNING_KEY_ENCRYPTION_KEY`, with purpose and schema as associated data (`sealContext`) so keys cannot be transplanted across stores.
- Never mint a replacement key over an unopenable record (that would break platform verification); return an error instead.
- At boot, `AwaitKEK` scans existing sealed keys (preserving SCAN cursor across Redis retries), gates `/readyz` (`Checked`) and webhook signing (`ucp.Webhooks.Send`), and exits the process if Redis holds keys and the KEK opens none.

## Order webhooks (`internal/ucp/webhooks.go`, `internal/server/internalapi.go`)

- Route webhooks via the 1-year order link (`ag:{schema}:orderlink:{uuid}`), never the checkout session.
- Sign with the tenant's ES256 key covering `webhook-id`, `webhook-timestamp`, and UCP REST components (`signedComponents`), plus `UCP-Agent` naming the tenant profile. Dial only public addresses, never follow redirects, and never log webhook URLs (log host only, since URLs may hold query tokens).
- Django's outbox owns retries and ordering, passing stable `eventId` (`Webhook-Id`) and `occurredAt` (`Webhook-Timestamp`) to `POST /internal/events/order-status` (processed within `orderEventBudget`, `25s`). See [docs/ucp-checkout-and-webhooks.md](../../docs/ucp-checkout-and-webhooks.md) for status codes (`204`/`503`/`422`/`400`) and missing-link retry window.
