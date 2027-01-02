# One checkout holds a cart

Which checkout may use a cart, and when a cart may be written. Read it before you change `create_checkout`
with a `cart_id`, the cart's record in Redis, or any call that writes a checkout's cart.

Two checkouts on one cart could each place an order, because Django keeps the cart of an order that awaits
its online payment. So the store lets one live checkout hold a cart.

| File | Holds |
|---|---|
| `internal/checkout/store.go` | The cart's record, `HolderOf`, `Create`, `Discard` |
| `internal/checkout/cartlines.go` | `SyncCartLines`, `MergeLines` |
| `internal/mcpsrv/ucp_checkout.go` | `createFromCart`, `takeCart`, `supersede`, `cartHolder` |

## The cart's record

`ag:{schema}:checkoutcart:{cartId}` names the session that holds the cart.

- `Store.Create` stores the session and takes the cart in one script. It takes the cart when no session
  holds it, or when the record still names the holder that the caller read (`Store.HolderOf`) and that
  holder is free.
- A holder is free (`CartHolder.Free`) when there is no record, or its session is canceled or completed.
- Any other holder is `ErrCartHeld`, and nothing is written.
- The record lives as long as its session. Every save sets its expiry to the session's, and writes the record
  again where Redis holds none.
- The save that ends a session, and `Store.Discard`, delete the record, each only while it names that
  session.

### A record whose session cannot be read holds the cart

A session and its record end together. So a record without a readable session means "unknown", not "gone"
(`CartHolder.Unread`). The session may be stored under another key version while a release rolls out, or
Redis lost it. Either may still place an order, or have placed one.

- UCP answers the create `conflict` (`errCartUnread`): an order may exist, check before starting another
  checkout. The cart is released when the record ends.
- `HolderOf` reads the record again after a session it does not find. A record that is gone by then frees the
  cart. One that names another session is `ErrSessionChanged`, and the create decides again.
- An operator who deletes a session deletes its record with it
  ([runbook/operations.md](runbook/operations.md)).

## `create_checkout` with a `cart_id`

**The newest create holds the cart.** An open UCP checkout on it is canceled, and its id reads `canceled`
from then on.

1. Put the id in Django's spelling (`CanonicalCartID`). Django reads every spelling of a UUID as one cart, so
   the record must have one name. An id that is not a UUID is refused.
2. Read the holder before any lookup or cart write (`cartHolder`). One that keeps the cart refuses the
   create.
3. Settle the region, the payment and the room. So a create that the store refuses cancels nothing.
4. Lock the old checkout and cancel it, with the same save as `cancel_checkout` (`supersede`).
5. Lock the new checkout, then store it, which takes the cart (`takeCart`).
6. Write its discount codes, still under the new checkout's lock. So the next create waits for that write.
7. Render it.

- A failure after step 5 discards the new checkout and leaves the old one canceled. The cart then has no
  checkout (`handlers.discard`).
- A create that cannot render is discarded in the same way, one from `line_items` too. No create leaves a
  checkout that nobody was given.
- When another request changed the holder, or is at work on it, the create decides again, at most
  `cartCreateRounds` times. Then it answers `conflict` (`errCartBusy`).

| The holder | The create |
|---|---|
| None, canceled or completed | Takes the cart |
| An open UCP checkout the caller may reach | Cancels it and takes the cart |
| Its order is being placed or unconfirmed | `conflict`, `errCartOrderPending` |
| Its order awaits the payment | `conflict`, `errCartOrderUnpaid` |
| Its order awaited the payment and Django canceled it | Cancels it, whatever its protocol or platform, and takes the cart |
| An open checkout of another protocol, or one that another platform signed the creation of | `conflict`, `errCartElsewhere` |
| A record without a readable session | `conflict`, `errCartUnread` |

- The pending and unpaid answers say that an order exists or may. They tell the caller not to start another
  checkout, and where to look with an id it already holds.
- **Never give another checkout in an answer, and never name one or its order.** A checkout created unsigned
  is bound to no platform. So the UCP cart capability's "return the existing checkout" is not offered.
- A cart made for its own session (`line_items`, ACP) is taken in the same way. If it is held, that is a
  fault: it is logged, answered unavailable, and no session is handed out.

### An unpaid order is asked of Django, not of the session

Django cancels an unpaid online order when its payment window ends, and keeps the cart. The session still
reads "awaiting payment", unless a read or an event moves it. So the create asks Django for the order
(`orderCanceled`), and a shopper who left the payment page can check out again.

- An order that Django no longer has keeps the cart.
- An order that cannot be read answers `unavailable`.
- The check reads the order only for "canceled", and stores nothing.
- Two states fail closed. A checkout still in progress that names a canceled order holds the cart for the
  session's day. A paid order whose event never arrived holds it until a read or an event completes the
  checkout.

## Write a cart only as its holder, in its turn

Django's cart is outside the session's compare-and-set. Only the lock keeps one checkout's cart writes out
of the next checkout's cart.

- Cancel a holder only under its own lock. An update that writes the cart, or a completion, holds that lock,
  and the create does not cancel under it.
- An update reads the stored session once more before its first cart write (`Store.Current`), and writes
  nothing for a session stored since. That is a check, not a fence: a completion can start while the cart
  writes are under way.
- The fence is Django's. The completion sends the cart digest that its checkout last showed, and those writes
  change it. Django refuses the order as `cart_changed`
  ([checkout-pricing.md](checkout-pricing.md#the-order-is-placed-only-at-what-was-shown)).

### The lines are set whole or not at all

`SyncCartLines` sends the whole list in one call (`PUT /cart/item`).

- A list that replaces a full cart's never needs room for both. A refusal changes nothing and names every
  refused line. It counts once against the store's write limit for a cart.
- Write the discount codes after the lines.
- What can still leave a cart that the session does not know is a lost answer, a not-found (Django also gives
  one for a list it has written), or a failure after the lines.
- The list replaces the cart as it is now. UCP asks for "a full replacement". ACP does not say, and is read
  the same way. So a product that someone else added since the platform read the checkout goes too, and the
  answer shows the lines that are left.
- The list carries the surface as `attribution`. Django records it only for a cart that held no lines, so a
  cart begun elsewhere keeps its source.
- A create first makes its cart (`GetCart` with no id), and then names it. Django throttles a write that
  names no cart by its address, which every buyer of a platform shares.

## When Redis loses the record

- Every load of a session touches its cart's record, and the session's next save writes a lost one again.
- A session that nobody reads or saves, such as one awaiting its payment, can still lose it. The cart can
  then get a second checkout, and the gateway cannot close that alone.
- Django closes it. It refuses an agent's order from a cart whose earlier order still awaits its online
  payment: `django.CodeCartHasUnpaidOrder`, reported as `django.ErrCartHasUnpaidOrder`. Branch on that
  sentinel.
- Nothing was placed. The session stays `ready_for_complete`, and the key keeps the refusal.
- UCP answers Django's code and sentence with its own hint (`cartOrderUnpaidErr`). ACP answers 400
  `cart_has_unpaid_order` with the gateway's own text. Neither names an order, because Django names none.
- Both say to start no other checkout. Once the store cancels that order unpaid, this checkout can be
  completed. Once the buyer pays it, Django empties the cart and the next complete is refused as
  `cart_empty`.

## A cart that Django no longer serves

Django removes a guest cart that an order emptied or a sign-in merged. So the shopper may have checked it
out on the store's own site. It is neither "retry" nor "nothing happened".

- `checkout.ErrCartGone` comes only from a call on the cart, decided by `django.CartGone`: another cart
  served, `cart_not_found`, or a 403. A legal page that is refused fails the render as unavailable instead.
- An order call gives it only by the code `cart_not_found`, which a resume can meet.
- Every answer says that an order may exist, and to check with the shopper first. Never say only "start a
  new one".

| Where | Answer |
|---|---|
| UCP: a render, an update's cart writes, a complete | `not_found` (`errCheckoutCartGone`) |
| UCP: a create with that `cart_id` | `not_found` with `cartIDGone` and "No checkout was created". Nothing stays stored |
| ACP: the same calls | 404 `not_found` with `msgCartGone` (`writeCartGone`) |
