---
paths:
  - "internal/acp/**"
  - "internal/server/**"
---

# ACP (`/acp/*`)

This rule applies when changing the ACP checkout handler (`internal/acp`) or the route error wrapper in `internal/server`.

## Spec-compliant error responses

Every error returned on `/acp/*` must validate against the vendored `Error` schema (`type`, `code`, `message`).

- **Pre-handler errors**: `server.surfaceErrors` mounts `acp.WriteRouteError` on `acp.PathPrefix` via `httpmw.WithErrorWriter`. Tenant middleware (`404`/`503`), checkout gate (`404`), rate limiter (`429` + `Retry-After`), `Recover` (`500`), and `server.unrouted` (`404`/`405` + `Allow`) write through it so `internal/tenant` and `internal/httpmw` never import `internal/acp`. Other paths keep `{"error": msg}`; `/mcp` mounts none.
- **Disabled checkout**: a store with checkout off answers `404` `not_found` (`"not found"`), matching an unknown `/acp/` path.
- **Version header**: missing or wrong `API-Version` (must match `acp.Version`) answers `400` `missing_api_version` or `unsupported_api_version` with `supported_versions`.
- **`Idempotency-Key` length**: keys over 255 characters return `400` `invalid` at `Idempotency-Key` (`errKeyForm`) before touching Redis. Any string within 255 characters is accepted as opaque.
- **Sentinel coverage**: `completeError` maps every `checkout` and `django` sentinel explicitly (`TestCompleteErrorMapsEverySentinel`). Refusals return `4xx`; an order that exists or may exist is never answered as a plain failure.

## Idempotency and retry semantics

ACP shares one idempotency store and record format with UCP (`checkout.Store.TakeKey`, `docs/idempotency.md`). Keys live under `ag:{schema}:idem:v4:acp:create:{hash}` and `ag:{schema}:idem:v4:acp:{update|complete|cancel}:{session}:{hash}` (`keyVersion`) for 24 hours (§6.6; buyer PII lives in those records for 24h while open sessions live 30m).

- **Claim before locking**: every `POST` calls `claimKey` before reading a session or taking its lock. A `complete` without a key is `400` `idempotency_key_required`, and a replay answers without locking.
- **Replay and conflict**: equivalent bodies (`checkout.Fingerprint`, §6.2: ignores member order and `1.0` vs `1`; distinguishes `null` vs absent, array order, and unknown members; absent cancel body has its own fingerprint) replay the buffered `heldResponse` status and body with `Idempotent-Replayed: true` after `settle` succeeds. A different body under the same key returns `422` `idempotency_conflict`.
- **What a key keeps (`keptAgainstKey`)**: keep every final answer, including `4xx` refusals (`400`, `404`, `405` + `Allow`), and append `checkout.RefusalKept` (`noteKept`) telling callers to use a new key. Free the key on retryable answers: `409` `idempotency_in_flight`, `429`, and `5xx` — with one intentional departure from §6.5: keep `500` `order_placed` when the order was created but the session save failed, so retries do not risk a duplicate order. Do not keep `502` `order_outcome_unknown`: retrying with the same key resumes completion.
- **Applied mark (`Session.AppliedBy`)**: `update` and `cancel` store `checkout.KeyedCall.Mark` (hashed endpoint, key, body) in the session on save. If a retry runs afresh after a render `5xx`, pod crash, or lost Redis reply (`finish`), `alreadyApplied` finds the mark and returns the session unchanged (preventing a repeat cancel from returning `405`). Only one slot is kept.
- **Create settlement**: render a `create` before saving. Failed (`5xx`) or refused (`4xx`) creates leave no session. If the key claim lapsed to another create, discard the session and return `409`. If `settle` fails with a non-`ErrClaimLapsed` error, return `503` without handing out or discarding the session so a retry can replay if recorded.

## Session lifecycle and concurrency

- **State guards (`refuseChange`)**: completed or canceled sessions refuse `update` and `cancel` with `405` + `Allow`. Canceled sessions refuse `complete` with `405`. Completing an already-completed session returns `200` with the session.
- **`409` `idempotency_in_flight` + `Retry-After`**: returned when the key or session lock is held, on concurrent session modification (`checkout.ErrSessionChanged`), or while an order is being placed before `Flow.CompletionDeadline`.
- **Past `CompletionDeadline` (or `Session.Unconfirmed`)**: `complete` resumes completion (`Flow.Resumable`, `Flow.Resume`) by re-sending the order with the session ID. `update`, `cancel`, and still-unanswered `complete` calls return `502` `order_outcome_unknown` + `Retry-After`. An in-progress session with a known order (`Flow.PlacedOrder`) returns `500` `order_placed` (`writePlacedUnsaved`) before the deadline and resumes on `complete` after it.
- **Expiration**: every session carries `expires_at` (`Session.ExpiresAt`). Never return status `expired`: an expired session is gone from Redis and answers `404` `msgSessionGone` warning that an order may exist.

## Create, update, and complete validation

- **Fail before cart writes**: validate non-numeric item IDs, invalid quantities, region, and pay way before any cart write (including cart creation). `checkout.MergeLines` combines duplicate products and refuses counts `< 1` or above UCP's max (`ErrInvalidQuantity` → `400` `invalid` at `$.line_items`). Sync lines in one call (`.claude/rules/checkout.md`).
- **Create vs update refusals (`internal/acp/refusal.go`)**:
  - On `create`, store refusals return an `Error` (`400` at `$.line_items` using the shared line code or `invalid`, `cart_line_limit` for a full cart, `not_found` for non-product IDs).
  - On `update`, store refusals return `200` with the stored session (`not_ready_for_payment`) and `recoverable` `MessageError` entries first (`refusedBy`, `renderRefused`), using closed codes (`out_of_stock`, `not_found`, `quantity_exceeded`, `invalid`, `maximum_exceeded`), kept on the key.
  - Outages and throttles return `Error` on both. Missing carts return `404` `not_found` (`msgCartGone`). Rejected discount codes (including overlong codes, stored truncated to one char past max length) never fail an update; list them under `discounts.rejected` (`checkout.ApplyDiscountCodes`).
- **Payments and fulfillment**: ACP completes only with a collect-later pay way (`checkout.OfflinePayWay`); `Flow.admit` refuses online pay ways (`payWaySelectionRequired` → `ErrPaymentMethodUnsupported`). Fulfillment options come from `Pricing.ShippingOptions` (home delivery fitting the cart; no pickup points). Refused delivery or pay ways return an `invalid` error at the member with `not_ready_for_payment`.
- **Address and region**: send `line_one` as `street` (Django splits street/number) and `line_two` as `addressLine2`. Street or region refusals (`DestinationRefusedError`) on `complete` return `400` `invalid` at `$.fulfillment_details.address.line_one` or `….state` with nothing placed, and mark `Session.DestinationRefused` until an update changes the address. Every update with an address or option selection re-runs `checkout.ResolveRegion` (`applyRegion`): unserved regions answer `missing` at `state` with choices; unserved countries answer `invalid` at `country`.
- **Drift and legal documents on `complete`**: `ErrTotalChanged` (`400` `total_changed`), `ErrCartChanged` (`400` `cart_changed`), and `ErrLegalDocumentChanged` (`400` `legal_document_changed`) place nothing and leave the session ready so the next read refreshes the stored total, cart, or legal links. Completing before that read returns `400` `missing` (`ErrTermsNotShown`). Missing legal texts (`ErrLegalDocumentUnavailable`) return `400` `legal_document_unavailable`.
