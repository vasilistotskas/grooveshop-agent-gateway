# Operating the gateway: key moves, stuck checkouts, signing keys

What to do before a release that moves a key in Redis, when a checkout stays in progress, and when a store's signing
key must be created or replaced. For the person or agent that deploys or answers an alert.

The gateway's Redis is its own instance, `redis-gateway`, database **0**. Its container already has
`REDISCLI_AUTH` set.

## Deploying a release that moves the checkout session key

This is a release that changes `sessionKey` in `internal/checkout/store.go`:
`ag:{schema}:cs:<version>:{id}`. Its comment says what each version protects.

Pods of two versions never read each other's sessions. That is on purpose: an older pod would drop or overwrite
what it does not know. So for a while, a platform can ask a pod that cannot see its checkout.

**The pods being replaced must already answer a missing session truthfully:** "an order may exist, check before
starting another". Every release you may roll back to does (v1.44.0 and later).

### What platforms see

| The session | While both versions run | Afterwards |
|---|---|---|
| Open | Found on pods of its own version. Elsewhere the missing-session answer. A platform that follows it finds no order and starts again | An old one is gone |
| Being placed, or awaiting its payment | Found on pods of its own version. Elsewhere the missing-session answer, which says that an order may exist. **A platform that starts another checkout anyway orders twice** | An old one gives the missing-session answer. Its order webhooks still go out, because the order link does not move |
| Completed or canceled | The same. Only the read of the session is lost | The same |

- **A payment event** for a new pod's session can reach an old pod. It finds no session and answers 204, which is
  final for Django. The webhook still goes out. The next `get_checkout` on a new pod reads the order and corrects
  the status.
- **The record of a cart's checkout** (`ag:{schema}:checkoutcart:{cartId}`) has no version. A pod that cannot read
  the session it names keeps the cart held until the record ends: half an hour after an open checkout's last
  save, up to a day otherwise. A `create_checkout` on it is a `conflict`.
- **A release that also moves the chat's key** (`internal/chat/store.go`) makes open conversations start afresh.
  Their carts are not affected.
- **A release that also moves the idempotency keys** (`keyVersion` in `internal/checkout/idempotency.go`) does not
  read the answers kept before. A key sent again runs as a new request. A complete cannot order twice, because the
  old session is not found either: its platform gets the missing-session answer. A create makes a second session.

### Check before you deploy

Run the first check for every move of the session key, and the second as well when the release moves the
idempotency keys.

**1. The checkouts whose order exists or may.** Run this from your own machine. It runs in the container's shell, so
a failure ends the check and not your shell.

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
  [ -n "$value" ] || continue # it ended between the scan and the read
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

| Output | Do |
|---|---|
| "none being placed or awaiting payment" | Deploy. It is printed only when every read succeeded: `-e` makes `redis-cli` fail when Redis refuses a command |
| "sessions scanned: 0" while agent checkouts are in use | Stop. This is the wrong Redis or database |
| Sessions are listed | Wait until they leave the list, or deploy and accept that those platforms are told to check for an order |

**2. The kept answers that name an order.** A key keeps its answer for 24 hours, and a complete sent again with a new
key keeps the placed session's answer for another 24, longer than the session itself. So the first check can list
nothing while a promised replay is still there. This one prints the session of each (UCP's answers of a signed
platform have none) and how long it is kept, never the answer.

```bash
NS=grooveshop # grooveshop-staging for staging
kubectl --context grooveshop -n "$NS" exec -i redis-gateway-0 -c redis-gateway -- sh -s <<'ANSWERS'
R="redis-cli -e -n 0"
$R ping | grep -qx PONG || { echo "Redis did not answer PONG: nothing was checked"; exit 1; }
keys=$($R --scan --pattern 'ag:*:idem:*:complete:*') || { echo "the scan failed: nothing was checked"; exit 1; }
echo "kept completes scanned: $(printf '%s\n' "$keys" | grep -c .)"
found=0
while read -r key; do
  [ -n "$key" ] || continue
  value=$($R GET "$key") || { echo "GET $key failed: the list is incomplete, do not deploy on it"; exit 1; }
  case $value in
    *'"refusedAs":'* | *'"answer":{"status":4'*) continue ;; # a refusal: no order
    *'"answer":'*) ;;
    *) continue ;; # it ended since the scan, or the call still runs
  esac
  echo "order answered: $(printf '%s' "$key" | cut -d: -f2,5-7), kept $(($($R TTL "$key") / 60)) more minutes"
  found=1
done <<EOF
$keys
EOF
[ "$found" = 1 ] || echo "no kept answer names an order"
ANSWERS
```

"no kept answer names an order": deploy. Any other: wait until none is left, or tell the platform that a key sent again
after the deploy does not get its old answer.

When a listed session leaves the list:

| Session | Leaves |
|---|---|
| Awaiting its payment | When the payment lands, when its order is canceled and a read or an event says so, or 24 hours after the order |
| Its order call unanswered | 24 hours after that was stored |
| Only marked in progress | 30 minutes after the mark |

### Rolling back

**Never roll back further than v1.44.0.** An earlier release does not read the sealed signing keys. It finds none,
and mints a new one for every store, which every platform sees as a changed key.

A rollback across a key move is the same split the other way round, so run the check above first.

- Sessions of the newer release are invisible to the old pods, and give the missing-session answer. They stay in
  Redis until they end, and are found again if that release is deployed again before then.
- A session stored under the old key before the upgrade is visible again, if it has not ended.
- What the newer release protects is gone until it is deployed again. Read the comment at `sessionKey` for the
  versions you go back over: for example, pods before `v4` (v1.44.x) do not bind a checkout to the platform that signed
  it, so any caller of its surface reaches it.

## A checkout stuck in progress

A session stays `complete_in_progress` when a completion marked it before it asked Django for the order, and the
save afterwards never happened.

| What happened | Is there an order? | The session lasts |
|---|---|---|
| The mark was stored, and Redis failed both replies and the read that looks for it. No order was sent | No | 30 minutes after the mark |
| Django refused the order, and Redis failed the save that says so, twice | No | 30 minutes after the mark |
| The order was placed, and Redis failed the save that records it, twice | Yes. `…:order` beside the session names it, unless that write failed too, which the log says. The next order event records it on the session | 30 minutes after the mark, or 24 hours after the order once an event came |
| The order call went unanswered (`"unconfirmed":true`) | Unknown | 24 hours |
| The pod died between the mark and Django's answer | Unknown | 30 minutes after the mark |

**Usually nothing needs doing.** Callers are told "in progress" for three times `UPSTREAM_TIMEOUT` after the mark.
After that, or at once for an unconfirmed session, the platform's next complete sends the order again with the
checkout's id. Django keeps one order for each checkout, so it answers that order, places it, or refuses it
([checkout-completion.md](../checkout-completion.md#resume-a-completion-that-never-ended)).

Look only when a buyer or a platform waits on a checkout whose completes keep failing, because Django is down or
throttles the cart's order creations. The log of each complete says so.

### 1. Find the session

In the output of [the check above](#check-before-you-deploy), the lines that start with `complete_in_progress` are
these sessions. Open a shell in the container:

```bash
NS=grooveshop # grooveshop-staging for staging
kubectl --context grooveshop -n "$NS" exec -it redis-gateway-0 -c redis-gateway -- sh
```

There, read the session:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
$R GET "$key"            # status, updatedAt, cartId, buyer, unconfirmed, orderUuid
$R EXISTS "$key:order"   # 1: the order was placed, and GET "$key:order" names it
$R PTTL "$key"           # how long the session still lives, in ms
```

The gateway's completion has ended once `updatedAt` is older than three times `UPSTREAM_TIMEOUT`. **Django's own
request can still be running:** the gateway's timeout ends its wait, not Django's work.

### 2. Decide whether an order exists

Only the checkout's id proves that an order is this checkout's. One found by the buyer's email, the products or
the total may be another order of the same buyer.

- `$key:order` exists, or the session has an `orderUuid`: **an order exists.** Leave the session, and give the
  order to the platform or the buyer.
- Otherwise ask Django, from a `grooveshop-infrastructure` checkout. The command runs in a pod of its own
  (`docs/deploying.md` there). `<schema>` and `<session id>` are the
  second and the last part of the key:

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

- An order it prints is this checkout's, even a deleted one. `none` proves that there is no order only once
  Django's request has ended.
- Search the gateway's logs for the session id too. "checkout: session save failed" and "checkout: order index
  write failed" name the order when one exists. "checkout: the store did not tie the order to its checkout" names
  an order that Django took without the checkout's id, which the lookup above cannot find.
- Anything else leaves it unknown. **Then keep the session, and start no new checkout.**

### 3. Delete the session only when no order exists

Never delete a session to "unblock" a platform while an order exists: a new checkout for that cart would be a
second order.

A complete can resume the session at any moment. So hold the session's lock first, confirm again under it, and
then delete.

1. Hold the lock for 15 minutes:

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="inflight:operator-$(date +%s)"
echo "$hold"                                # note it for the steps below
$R SET "$key:lock" "$hold" NX PX 900000     # OK: held. (nil): a request holds it, try again shortly
```

If it never answers `OK`, keep the session.

2. Read the session again. It must still be `complete_in_progress` without an `orderUuid`, `$key:order` must not
   exist, and `updatedAt` must be older than three times `UPSTREAM_TIMEOUT`. Note its `revision`, `id` and
   `cartId`.
3. Ask Django again, **now**. An answer from before the hold does not count.
4. Delete the session with its cart's record. The script does so only while the hold is yours and the session is
   the one you read. A record left behind would keep the cart from every new checkout.

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="<the hold of step 1>"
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

| Output | Meaning |
|---|---|
| `deleted` | The next call gets the missing-session answer, and the platform can start a new checkout |
| `hold lost`, `session changed` | Nothing was deleted. Start again at step 1 |

5. If you stop before step 4, release the hold while it is yours. Left alone, it ends after its 15 minutes.

```bash
R="redis-cli -e -n 0"
key="<ag:schema:cs:v10:session-id>"
hold="<the hold of step 1>"
$R EVAL "if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0" 1 "$key:lock" "$hold"
```

## The stores' signing keys

Each store has one key that signs its order webhooks. Platforms verify them with its public half, in the store's
`/.well-known/ucp`. Redis holds the private key, sealed under `SIGNING_KEY_ENCRYPTION_KEY`. The first pod that
needs a store's key makes it. How it is sealed is in `.claude/rules/ucp-signatures.md`.

Nothing evicts the keys: they have no expiry, and `redis-gateway` refuses writes when it is full instead of
dropping records.

### A new environment

Do this before its first pod starts.

1. Make the encryption key with `openssl rand -base64 32`, and save it in Bitwarden (personal vault, GrooveShop)
   before anything else.
2. In `grooveshop-infrastructure`, add it as `SIGNING_KEY_ENCRYPTION_KEY` to the environment's plaintext
   `agent-gateway-secrets.yaml` under `untracked/secrets/unsealed/`, which is never committed.
3. Run `untracked/secrets/seal.sh <environment>`. It writes
   `overlays/<environment>/sealed-agent-gateway-secrets.yaml`. The Deployment takes that secret whole, so nothing
   else changes.
4. Keep the key in the plaintext file. The script seals the whole secret from there, and drops a key that is
   missing.

| At the start of a pod | It |
|---|---|
| `SIGNING_KEY_ENCRYPTION_KEY` is missing | Refuses to start |
| Redis does not answer | Waits, not ready, and logs `signing keys not checked yet; retrying` |
| Redis holds sealed keys, and this key opens none of them | Exits: `SIGNING_KEY_ENCRYPTION_KEY opens none of the stored signing keys`. It is another environment's key, or a changed one |

### Never change the encryption key in place

Keys sealed under another one do not open. So every pod would exit, and the gateway would serve nothing. Django's
outbox keeps the order events meanwhile, until the key is right or their attempts run out. A change needs every
record sealed again, and no command does that.

### Give a store a new key, after a leak

Delete the store's record, then restart the pods. Each pod holds the key it read in memory until it restarts.

```bash
NS=grooveshop # grooveshop-staging for staging
SCHEMA='<schema>'
kubectl --context grooveshop -n "$NS" exec redis-gateway-0 -c redis-gateway -- \
  redis-cli -e -n 0 DEL "ag:$SCHEMA:ucp:signing_key:es256:aes256gcm"
kubectl --context grooveshop -n "$NS" rollout restart deploy/agent-gateway
```

Platforms see a changed key. The profile publishes only the new one, so a webhook signed before the restart no
longer verifies.
