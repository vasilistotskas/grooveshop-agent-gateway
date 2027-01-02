---
paths:
  - "internal/checkout/**"
  - "internal/room/**"
  - "internal/acp/**"
  - "internal/mcpsrv/ucp_*.go"
  - "internal/mcpsrv/order.go"
  - "internal/server/internalapi.go"
  - "cmd/gateway/**"
---

# Checkout sessions (UCP and ACP)

This rule applies when changing checkout sessions, completion, order events, pricing quotes, or cart ownership on UCP or ACP. Detailed pricing, legal-consent, cart-ownership, and order-event rules live in [docs/checkout-pricing-and-cart.md](../../docs/checkout-pricing-and-cart.md).

## Core session invariants

- **A missing session is never "nothing happened"**: an absent ID may mean an order was placed and the session expired or was lost. Always answer `mcpsrv.errCheckoutGone` (UCP `not_found`, `unrecoverable`, no `id`) or `acp.msgSessionGone` (ACP `404`), telling the caller to check for an order before starting another checkout.
- **Surface and signer isolation**: `Session.Serves(checkout.Caller)` enforces `Protocol` and `Platform` (the verified UCP signer of `create_checkout`; unsigned creates are open to any caller on that surface). Read through `Store.Load` and lock through `Store.LockSession` (reads before locking so unauthorized callers take no lock); unauthorized callers get `ErrNotFound`. Only gateway-owned records (`Flow.ApplyOrderEvent`, `Store.HolderOf`) use `Store.LoadAnyProtocol`.
- **State predicates**: decide on `Session.Open`, canceled, or `Session.MayHaveOrder` (in-progress, awaiting payment, completed) — never on `OrderUUID` or a single status. Sessions that may have an order refuse update and cancel (`acp.refuseChange`, `mcpsrv.closedTo`), and complete on non-open sessions is handled before `Flow.Complete` (`completeClosed`).
- **Compare-and-set fence (`checkout.Store`, `saveScript`)**: every save assigns a random `Session.Revision` and writes only over the loaded revision (`ErrSessionChanged` on mismatch; `Store.Create` writes only where absent; `Store.Discard` deletes only an unpublished create). `Flow.Complete` sends `POST /order` **only** after saving `complete_in_progress`, so at most one completion reaches Django regardless of expired locks or keys.
- **Locks and claims (`checkout.Claim`)**: `Store.Lock` (`lockSteps` upstream timeouts) only orders concurrent requests. Both locks and idempotency keys store `inflight:<token>`; `Settle` and `Release` act only on their own token, and claims last one timeout longer than locks. Every Lua script is idempotent on go-redis retries (recognises its own token, revision, or settled value).
- **Redis save retries**: the in-progress save and post-order save retry once with the same revision. If both attempts of the in-progress save fail, `Store.wasStored` checks whether the save landed before deciding whether to place the order. A post-order save failure returns `ErrSessionNotSaved` (key spent). Lost saves answer busy/conflict (`ACP 409`, `UCP errCheckoutChanged`, order-event `503`); Redis errors answer `ErrUnavailable`.

## Completion, detach, and resume

- **Detach after in-progress save**: `Flow.Complete` runs on the caller's context until the in-progress save, then detaches (`context.WithoutCancel`) under a `completionSteps` (3× `UPSTREAM_TIMEOUT`) budget. If the caller disconnects or shutdown cuts before detach, no order is placed. Shutdown's final window covers `checkout.CompletionTail` (`.claude/rules/shutdown.md`). `Flow.Complete` returns `checkout.Placement` (`OrderMayExist` or `NothingPlaced`).
- **Pre-flow saves**: handlers save caller-submitted choices (ACP buyer; UCP first payment method with no fee) only for open sessions before calling `Flow.Complete`. After `Flow.Complete`, handlers only map errors and settle their idempotency key on a non-cancellable context — never save the session again.
- **Order retry within completion (`Flow.createOrder`)**: sends `POST /order` with `AgentCheckout` up to `ORDER_CREATE_ATTEMPTS` (max `5`) separated by `ORDER_CREATE_RETRY_DELAY` inside one `UPSTREAM_TIMEOUT`. Django refusals are never retried; `429`/`401`/`403` (`beforeTheView`) refuses a first send but returns `ErrOrderOutcomeUnknown` on any repeat. Log an error if Django's response omits `AgentCheckout`.
- **Resume past deadline (`Flow.Resumable`, `Flow.Resume`)**: both surfaces check `Flow.Resumable` before answering a non-open session. Past `Flow.CompletionDeadline` (or immediately for `Session.Unconfirmed`), `complete` resumes from the in-progress save without re-validating cart/pay-way; Django deduplicates by `AgentCheckout` and returns `201` with the existing order. Follow online orders as they stand (`Flow.follow`). Unknown outcomes free the idempotency key so the same key resumes. Update, cancel, and reads past the deadline answer `order_outcome_unknown` (ACP `502`, UCP `errOutcomeUnknown`).
- **Handler snapshot exits**: `update`, `complete`, and `cancel` never write HTTP/MCP responses directly after loading a session; they return `answer`/`sessionAnswer` (`fromSnapshot` vs `afterSave`) resolved by `finish`. `fromSnapshot` verifies the stored revision still matches before answering (answering with the current stored state on mismatch); `afterSave` is used only after an accepted save.
- **Retention (`terminalTTL`, `Session.ExpiresAt`)**: open and canceled sessions live `30m`; placed or `Unconfirmed` sessions live `24h` (or until `ExpiresAt` if later). `ExpiresAt` never moves earlier than published; awaiting-payment sessions use Django's `paymentDecidedBy`. Never mint a second payment link (`ResumePayment`).

## Idempotency, room, and pricing summary

- **Idempotency (`internal/checkout/idempotency.go`, `docs/idempotency.md`)**: one store and rule for UCP and ACP. Claim keys before reading or locking. Keep final answers (including refusals) and free retryable ones. Non-order kept answers count against `room.Answers` (`HeldKey.Keep`, `HeldKey.KeepUnchanged` cap `mostKept`); order answers take no room.
- **Never show an unrecorded refusal**: a refused UCP complete renders the checkout, settles the key first, and only then stores `Session.Shown` (`refusedToPlace`), returning `errRefusalUnsettled` if Redis does not confirm the key.
- **Lengths and Redis room (`docs/redis-room.md`)**: validate caller text via `Session.CheckLengths` against `django.OrderCreate` limits and reserve room (`Store.Reserve`, including discount codes) before any Django or session write.
- **Quote, legal consent, cart ownership, and order events**: every checkout total comes from `POST /cart/quote` (`ComputePricing`); orders send `expectedTotal`, `expectedCartDigest`, and `legalDocuments` (`Shown.Legal`, read once via `checkout.Present`); one live checkout holds each cart (`ag:{schema}:checkoutcart:{cartId}`); order events advance status via `Flow.ApplyOrderEvent`. See [docs/checkout-pricing-and-cart.md](../../docs/checkout-pricing-and-cart.md) for full details.

## Session key version

Sessions live under `ag:{schema}:cs:v10:{id}` (lock `:lock`, placed order `:order`). Bump the version whenever an older pod writing the key could drop or violate state a newer pod relies on; `TestSessionKeyIsVersioned` pins it. `ag:{schema}:checkoutcart:{cartId}` (`cartKey`) is a separate key family.
