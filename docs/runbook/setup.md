# Runbook setup: staging and local

This page explains how to load the shell helpers (`scripts/agent-lib.sh`), create a throwaway UCP signing key for staging, and run the gateway locally in Docker. Set up your shell here before running probes in [shopper-probes.md](shopper-probes.md).

## Client helpers

Every probe uses `scripts/agent-lib.sh`, sourced from the repository root. Request bodies pass over stdin so non-ASCII text (such as Greek product queries and addresses) is not mangled on Windows.

## Staging

Use the demo store (`demo-staging.grooveshop.space`). Its accounts are designated for testing, it is the only staging store whose OAuth paths skip basic auth, and it has cash on delivery, BOX NOW pay on the go, and Viva enabled.

### Unsigned platform setup

```bash
. scripts/agent-lib.sh
export GW=https://demo-staging.grooveshop.space STORE=demo-staging.grooveshop.space
export UCP_PROFILE=https://raw.githubusercontent.com/vasilistotskas/grooveshop-agent-gateway/main/testdata/fixtures/ucp/runbook_platform_profile.json
```

The gateway fetches platform profiles only over public HTTPS, so staging uses the fixture in the public repository. That profile defines no webhook URL (so staging delivers nothing) and publishes no signing key (so calls are unsigned and `get_order` refuses them).

### Signed platform setup (required for U1 `get_order` and U5)

Generate a throwaway key and a profile that publishes it, then host the profile at a public HTTPS URL (such as an unlisted gist):

```bash
KEY="$(mktemp -d)/platform.key"
go run ./cmd/ucp-sign keygen -key "$KEY" < testdata/fixtures/ucp/runbook_platform_profile.json > signed-profile.json
gh gist create --filename profile.json signed-profile.json   # prints the gist's URL
export UCP_SIGNING_KEY="$KEY"
export UCP_PROFILE="<the gist's raw URL of profile.json, from its Raw button>"
```

With `UCP_SIGNING_KEY` set, `scripts/agent-lib.sh` signs every `/mcp` call via `go run ./cmd/ucp-sign post`, so source it from the repository root. Delete the gist, `signed-profile.json`, and `$KEY` when done.

## Local (Docker)

Neither `kubectl port-forward` nor a plain `go run` works for `/mcp`, because the MCP SDK returns 403 for a tenant `Host` header arriving on a loopback address. Run the gateway in Docker so requests arrive on a non-loopback address.

1. Add `AGENT_GATEWAY_INTERNAL_SECRET`, `AGENT_GATEWAY_INTERNAL_URL=http://agent-gateway-local:8080`, and (if testing `openid`) `IDP_OIDC_PRIVATE_KEY` to Django's environment, then restart Django.
2. Start a private Redis and the gateway on Django's Docker network:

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

3. Point `scripts/agent-lib.sh` at the local container. `ENV=development` allows plain HTTP platform profiles served from any container on the same network. To sign calls, serve the profile from `cmd/ucp-sign keygen` and set `UCP_SIGNING_KEY` as in staging:

```bash
. scripts/agent-lib.sh
export GW=http://127.0.0.1:18080 STORE=demo.localhost
export UCP_PROFILE="http://<your-container>:8090/profile.json"
```

### Local gotchas

- **Use `127.0.0.1`, not `localhost`.** `*.localhost` resolves to `::1` in Node, while Docker publishes on `127.0.0.1`.
- **Celery may be stopped.** Run outbox delivery directly in `manage.py shell` inside `schema_context("demo")` with `agent.outbox.deliver_due()`.
- **Local store data differs.** `demo.localhost` has only flat-rate delivery and no Viva; `fyteia.localhost` has its features enabled.
