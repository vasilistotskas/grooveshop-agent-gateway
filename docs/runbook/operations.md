# Operational procedures: key moves, stuck checkouts, and signing keys

Day-2 operational procedures for `grooveshop-agent-gateway` in staging and production: deploying a release that bumps Redis key versions, handling a checkout stuck in `complete_in_progress`, and provisioning or rotating store webhook signing keys.

## Deploying a release that moves the checkout session key

Applies to any release that bumps `sessionKey` (`ag:{schema}:cs:<version>:{id}` in `internal/checkout/store.go`).

### Why keys move and what pods see

New pods intentionally do not read sessions stored under the previous key version (and vice versa), because an older pod would overwrite or drop fields it does not know about.

**Precondition:** the running pods being replaced must already answer missing sessions truthfully ("an order may exist, check before starting another").

| Session state | During rollout (mixed pods) | After rollout |
|---|---|---|
| Open (`incomplete`, `ready_for_complete`) | Found on pods of the same version; missing-session answer on the other version (platform checks, finds no order, starts again). | Old sessions gone; new sessions visible everywhere. |
| `complete_in_progress` or `requires_escalation` | Found on pods of the same version; missing-session answer on the other version warning an order may exist. | Old sessions return missing-session; order webhooks still work (order links do not move). |
| `completed`, `canceled` | Same as above; only session read is lost. | Same as above. |
| Payment event for a **new** pod's session hitting an **old** pod | Old pod finds the order link, misses the session, returns `204` (final for Django), and still sends the order webhook. Next `get_checkout` on a new pod reconciles status from Django. | Cannot happen. |

- **Cart holds across versions:** `ag:{schema}:checkoutcart:{cartId}` is unversioned. A pod that sees a cart record whose session it cannot read holds the cart (`conflict`: "held by a checkout whose records this server cannot read, so an order may exist") until the record expires (30 min open, up to 24 h otherwise).
- **Chat conversations and idempotency keys:** if the release also bumps the chat key (`ag:{schema}:chat:<version>:{id}` in `internal/chat/store.go`), open chats start fresh during rollout (carts are unaffected). If it bumps `keyVersion` (`internal/checkout/idempotency.go`), previously kept ACP answers are not read by new pods, so retries of old keys run as new calls (no second order can be placed because the old session is also unseen).

### Pre-deploy check (list live checkouts in Redis)

The gateway uses its own Redis (`redis-gateway`, database **0**, `REDISCLI_AUTH` already set in the container). Run this from your workstation before deploying or rolling back a key-moving release:

```bash
NS=grooveshop # grooveshop-staging for staging
kubectl --context grooveshop -n "$NS" exec -i redis-gateway-0 -c redis-gateway -- sh -s <<'CHECK'
R="redis-cli -e -n 0"
$R ping | grep -qx PONG || { echo "Redis did not answer PONG: nothing was checked"; exit 1; }
all=$($R --scan --pattern 'ag:*:cs:*') || { echo "the scan failed: nothing was checked"; exit 1; }
keys=$(printf '%s\n' "$all" | grep -Ev ':(lock|order)$')
echo "sessions scanned: $(printf '%s\n' "$keys" | grep -c .)"
found=0
while read -r key; do
  [ -n "$key" ] || continue
  value=$($R GET "$key") || { echo "GET $key failed: the list is incomplete, do not deploy on it"; exit 1; }
  [ -n "$value" ] || continue # ended between scan and read
  status=$(printf '%s' "$value" | grep -o '"status":"[a-z_]*"' | head -1 | cut -d'"' -f4)
  [ -n "$status" ] || { echo "$key holds no status: the list is incomplete, do not deploy on it"; exit 1; }
  case $status in
    complete_in_progress | requires_escalation) echo "$status $key"; found=1 ;;
  esac
done <<EOF
$keys
EOF
[ "$found" = 1 ] || echo "none being placed or awaiting payment"
CHECK
```

- **Right answer:** `none being placed or awaiting payment` — safe to deploy. (`-e` ensures any Redis error exits non-zero rather than printing a false clean result.)
- **Wrong answer / sessions listed:**
  - `sessions scanned: 0` while checkouts are active means you hit the wrong Redis or database.
  - Listed `complete_in_progress` or `requires_escalation` sessions: wait for them to settle (payment lands, order cancels, or TTL expires: 24 h for awaiting payment / unconfirmed, 30 min for plain in-progress), or deploy and accept that those platforms receive the missing-session guidance.

### Rollback rules

Rolling back across a key move causes the same split in reverse: sessions written by the newer release become invisible to older pods (they stay in Redis until expiry and become visible again if re-deployed). Run the pre-deploy check above before rolling back too.

**Never roll back to a release that does not read sealed signing keys** (`ag:{schema}:ucp:signing_key:es256:aes256gcm`): older pods will not find any store's key and will mint new keys for every store, causing an unintended platform-visible key rotation.

## A checkout stuck in progress

A session stays in `complete_in_progress` when the completion marked the session before calling Django, and the post-call save did not land.

| Cause | Order exists? | Session TTL |
|---|---|---|
| Mark written, Redis failed reply + retry + check before budget ended (no order sent) | No | 30 min after mark |
| Django refused order, Redis failed the save back to `ready_for_complete` twice | No | 30 min after mark |
| Order placed, Redis failed session save twice | Yes (recorded in `…:order` unless that also failed; reconciled by next order event, then kept 24 h) | 30 min unless event arrives first |
| Order call went unanswered and `"unconfirmed":true` was stored | Unknown | 24 h |
| Pod died between mark and Django's answer | Unknown | 30 min after mark |

### Normal recovery (no operator action needed)

Callers see "in progress" for 3 × `UPSTREAM_TIMEOUT` after the mark. After that—or immediately when `"unconfirmed":true` is stored—the platform's next `complete` automatically resumes the session by resending the order with the checkout ID. Django keeps at most one order per agent checkout and returns the existing order, places it, or refuses it.

Intervene only when a buyer or platform is blocked by repeated failures (e.g. Django outage or throttling).

### Manual inspection and clearing

#### 1. Inspect the session in Redis

Find `complete_in_progress` keys using the scan above, then open a shell in `redis-gateway-0` (`kubectl --context grooveshop -n <namespace> exec -it redis-gateway-0 -c redis-gateway -- sh`) with `R="redis-cli -e -n 0"`:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
$R GET "$key"            # status, updatedAt, cartId, buyer email, unconfirmed, orderUuid
$R EXISTS "$key:order"   # 1 means order was placed; GET "$key:order" names it
$R PTTL "$key"           # remaining lifetime in ms
```

The gateway's completion has ended once `updatedAt` is older than 3 × `UPSTREAM_TIMEOUT` (Django's own request may still be running).

#### 2. Confirm whether an order exists

Only the checkout ID proves an order belongs to this checkout; matching by email, items, or total is never sufficient.

- If `$key:order` exists or the session has `orderUuid`: an order exists. Leave the session alone and give the order ID to the platform/buyer.
- Otherwise, query Django from a `grooveshop-infrastructure` checkout (`<schema>` and `<session id>` are the second and last segments of `$key`):

```bash
uv run -q scripts/manage-pod.py <staging|production> shell -c "
from uuid import UUID
from django_tenants.utils import schema_context
from order.checkout.service import CheckoutService
with schema_context('<schema>'):
    o = CheckoutService.order_for_agent_checkout(UUID('<session id>'))
    print(o.uuid if o else 'none')
"
```

- Also search gateway logs for the `session` ID: `"checkout: session save failed"`, `"checkout: order index write failed"`, and `"checkout: the store did not tie the order to its checkout"` all name the `order` when one exists.
- `none` proves no order only after Django's request has finished. If the outcome remains unknown, **keep the session** and do not start a new checkout.

#### 3. Clear only under the session lock

Never delete a session when an order exists (doing so would allow a second order for the same cart). Because a concurrent `complete` can resume the session at any moment, acquire the session lock first, re-verify under the lock, and delete atomically:

1. Acquire a 15-minute hold on `$key:lock`:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="inflight:operator-$(date +%s)"
$R SET "$key:lock" "$hold" NX PX 900000   # OK: held; (nil): request in flight, retry shortly
```

If it does not return `OK`, stop and keep the session.

2. Under the hold, re-read `$R GET "$key"` and `$R EXISTS "$key:order"`. Confirm status is still `complete_in_progress`, `orderUuid` is empty, `$key:order` is `0`, and `updatedAt` is older than 3 × `UPSTREAM_TIMEOUT`. Note `revision`, `id`, and `cartId`.
3. Re-run step 2's Django check **now** under the hold and confirm `none`. A check taken before acquiring the hold does not count.
4. Atomically delete the session, its cart record (`ag:<schema>:checkoutcart:<cartId>`), and the lock only if the hold and revision still match:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="<the hold string from step 1>"
$R EVAL "
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 'hold lost' end
local s = redis.call('GET', KEYS[2])
if not s or cjson.decode(s).revision ~= ARGV[3] then return 'session changed' end
redis.call('DEL', KEYS[2])
if redis.call('GET', KEYS[3]) == ARGV[2] then redis.call('DEL', KEYS[3]) end
redis.call('DEL', KEYS[1])
return 'deleted'
" 3 "$key:lock" "$key" "ag:<schema>:checkoutcart:<cartId>" "$hold" "<id>" "<revision>"
```

- **Right answer:** `deleted`. The next call gets the missing-session answer and the platform can start a new checkout.
- **Wrong answer:** `hold lost` or `session changed` — nothing was deleted; restart from step 1.

5. If you abort before step 4, release the hold only while it is yours:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="<the hold string from step 1>"
$R EVAL "if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0" 1 "$key:lock" "$hold"
```

## The stores' signing keys

Each store's ES256 private key signs its UCP order webhooks, and its public half is published in `/.well-known/ucp`. Redis stores the private key at `ag:{schema}:ucp:signing_key:es256:aes256gcm`, sealed with AES-256-GCM under `SIGNING_KEY_ENCRYPTION_KEY` and bound to the store's schema. The first pod that needs a store's key mints it. Keys have no TTL and are never evicted (`redis-gateway` runs `noeviction` with AOF).

### Provisioning a new environment

1. Generate a 32-byte key with `openssl rand -base64 32` and store it in Bitwarden (personal vault, GrooveShop) first.
2. In `grooveshop-infrastructure`, add `SIGNING_KEY_ENCRYPTION_KEY` to `untracked/secrets/unsealed/agent-gateway-secrets.yaml` (never committed) and run `untracked/secrets/seal.sh <environment>` to write `overlays/<environment>/sealed-agent-gateway-secrets.yaml`. Keep the key in the plaintext file, because `seal.sh` re-seals the entire secret.
3. Pods refuse to start without it. At startup (`AwaitKEK`), pods verify they can open stored keys before becoming ready, retrying while Redis is unreachable (`signing keys not checked yet; retrying`) and exiting if stored keys exist and none opens (`SIGNING_KEY_ENCRYPTION_KEY opens none of the stored signing keys`).

**Never change `SIGNING_KEY_ENCRYPTION_KEY` in place.** Pods started with a different key exit on `AwaitKEK` and serve no traffic; rotating the KEK requires re-sealing every stored key, which has no tooling yet.

### Rotating one store's key (e.g. after a leak)

Delete the store's Redis record and restart the gateway Deployment so pods drop the cached in-memory key and mint a new one:

```bash
NS=grooveshop # grooveshop-staging for staging
SCHEMA='<schema>'
kubectl --context grooveshop -n "$NS" exec redis-gateway-0 -c redis-gateway -- \
  redis-cli -e -n 0 DEL "ag:$SCHEMA:ucp:signing_key:es256:aes256gcm"
kubectl --context grooveshop -n "$NS" rollout restart deploy/agent-gateway
```

Platforms see a key rotation: `/.well-known/ucp` publishes only the new key, so webhooks signed with the old key before the restart no longer verify.
