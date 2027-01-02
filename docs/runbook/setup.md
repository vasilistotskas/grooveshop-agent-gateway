# Setup for the probes: staging and local

How to get a shell in which the probes of this runbook run: the helpers, a platform that signs its calls, and the
gateway in local Docker. Do this before [shopper-probes.md](shopper-probes.md).

## The helpers

Every probe uses `scripts/agent-lib.sh`. Source it from the repository's root. It sends bodies over stdin, because
Windows turns Greek letters in an argument into question marks.

## Staging

Use the demo store. Its accounts are the ones testers may use. It is the only staging store where a client can read
the sign-in metadata, register and redeem a code without basic auth. The page where a person signs in still asks for
it. The store has cash on delivery, BOX NOW pay on the go and Viva.

### Without a signature

```bash
. scripts/agent-lib.sh
export GW=https://demo-staging.grooveshop.space STORE=demo-staging.grooveshop.space
export UCP_PROFILE=https://raw.githubusercontent.com/vasilistotskas/grooveshop-agent-gateway/main/testdata/fixtures/ucp/runbook_platform_profile.json
```

The gateway fetches a platform's profile only over public https, so staging uses the one in this public
repository. That profile names no webhook, so staging delivers nothing. It publishes no key either, so its calls
are unsigned and `get_order` refuses them.

### With a signature

U1 and U5 need it. Make a throwaway key and a profile that publishes it, and put the profile at a public https
address. An unlisted gist works, because its raw URL is public:

```bash
KEY="$(mktemp -d)/platform.key"
go run ./cmd/ucp-sign keygen -key "$KEY" < testdata/fixtures/ucp/runbook_platform_profile.json > signed-profile.json
gh gist create --filename profile.json signed-profile.json   # prints the gist's URL
export UCP_SIGNING_KEY="$KEY"
export UCP_PROFILE="<the gist's raw URL of profile.json, from its Raw button>"
```

With `UCP_SIGNING_KEY` set, the helpers sign every `/mcp` call. Signing runs the Go tool, so stay in the
repository's root. Delete the gist, `signed-profile.json` and the key when you are done.

## Local (Docker)

Run the gateway in a container. `kubectl port-forward` and a plain `go run` both fail on `/mcp`: the MCP SDK
answers 403 to a store's `Host` on a loopback connection.

1. Add these to Django's environment, then restart it: `AGENT_GATEWAY_INTERNAL_SECRET`,
   `AGENT_GATEWAY_INTERNAL_URL=http://agent-gateway-local:8080`, and `IDP_OIDC_PRIVATE_KEY` if you want
   `openid`.
2. Start a Redis and the gateway on Django's network:

```bash
NET=grooveshop-django-api_grooveshop-backbone
SECRET="<the AGENT_GATEWAY_INTERNAL_SECRET from step 1>"
KEK="$(openssl rand -base64 32)" # seals the stores' signing keys in this Redis
docker run -d --name agent-redis-local --network $NET redis:8-alpine
docker run -d --name agent-gateway-local --network $NET -p 127.0.0.1:18080:8080 \
  -e ENV=development -e DJANGO_BASE_URL=http://backend:8000/api/v1 -e DJANGO_PUBLIC_HOST=localhost \
  -e REDIS_URL=redis://agent-redis-local:6379/0 -e INTERNAL_EVENTS_SECRET="$SECRET" \
  -e SIGNING_KEY_ENCRYPTION_KEY="$KEK" \
  -e ASSETS_HOST=assets.localhost -e STAFF_CONNECT_HOST=connect.localhost \
  -e STOREFRONT_DEFAULT_LOCALE=el \
  "gro0ve/grooveshop-agent-gateway:$(git describe --tags --abbrev=0)"
```

3. Point the helpers at it:

```bash
. scripts/agent-lib.sh
export GW=http://127.0.0.1:18080 STORE=demo.localhost
export UCP_PROFILE="http://<your-container>:8090/profile.json"
```

`ENV=development` lets the gateway fetch a profile over plain http, so serve one from any container on that
network. To sign, serve the profile that `go run ./cmd/ucp-sign keygen` printed, and set `UCP_SIGNING_KEY` as for
staging.

When you are done: `docker rm -f agent-gateway-local agent-redis-local`.

### What surprises people locally

- Use `127.0.0.1`, not `localhost`. Node resolves `*.localhost` to `::1`, and Docker publishes on `127.0.0.1`.
- `celery_worker` may not be running. Run a task yourself in `manage.py shell`, inside `schema_context("demo")`.
  The order events that wait in Django's outbox go out with `agent.outbox.deliver_due()`.
- The local stores differ. `demo.localhost` has only flat-rate delivery and no Viva. `fyteia.localhost` has its
  features on.
