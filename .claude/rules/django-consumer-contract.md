---
paths:
  - "internal/django/**"
  - "contract/**"
  - "testdata/fixtures/django/**"
---

# The Django consumer contract (`contract/`)

Read this before you change what the gateway reads from Django or sends to it. How the client behaves, and how to add
a call, is in [django-client.md](django-client.md).

`encoding/json` gives a field that Django stops sending its zero value. A removed field would then serve wrong
data, such as a price of 0 in a feed, without any error. So the gateway declares what it needs:
`contract/django-consumer.openapi.json` holds every endpoint it calls, the credential, query and body it sends,
and only the response properties that its DTOs decode.

The deploy gate in `grooveshop-infrastructure` compares that file with Django's `schema.yml`, for each pair of
releases. It refuses a Django release that drops, loosens or retypes one of those properties. The "API contract"
workflow runs the same check on a pull request.

## The file is generated

Never edit it. `internal/django/contract_test.go` builds it from its registry of calls and the DTOs.

```bash
go test ./internal/django -run TestDjangoConsumerContract -update
```

Without `-update`, a stale file fails that test.

## Every call is registered

`TestDjangoContractCoversEveryCall` reads the `Client` methods from the source. It fails when a `c.get` or
`c.send` is missing from the registry, or differs from it in path, method, query keys, credential or types.

- Write a path as a templated literal, `/product/{id}`, with the real one in `rawPath`.
- List a call that Django's OpenAPI document does not describe in `outsideOpenAPI`, with the reason: `Ping`, and
  `StaffIssuerScopes`, which reads from the root of the host (`request.atRoot`).
- Give a body that is a free-form object a named map type (`StaffActionArgs`). It needs no component name.

## The credential of a call (`auth`)

It names the security schemes of Django's document that the call may carry.

| The registry says | The check refuses a Django that |
|---|---|
| Nothing: the call is anonymous | Starts to ask for a sign-in there |
| A credential | Stops accepting it |

- List a credential sent to an endpoint that Django serves to anyone in `anonymousWithCredential`, with what it
  adds (`ResolveTenant`).
- The test compares only the headers that the source sets. Two things stay with you:
  - A shopper's bearer (`agentAuth`) and a staff member's (`staffAgentAuth`) are the same header. The contract
    check finds a mix-up, because Django accepts only one of them on a route.
  - The callers decide which kind of staff credential a method gets. Use `anyStaffToken` for the reads that the
    page editor's assistant shares with `/mcp/admin`, `staffTokenAuth` for `BuilderStaffSession`, and
    `staffAgentAuth` for the others. **An entry that names fewer kinds than the callers send loses its guard
    without any failure.**

## Required, nullable and tags

| Go field | In the contract |
|---|---|
| A value | Required, not null |
| A pointer | Optional, and nullable unless it has `omitempty` |
| `omitempty` | Optional |

Where Django's schema is looser than the Go type, and the readers already treat the zero value as "not set", a
tag says so:

| Tag | Meaning |
|---|---|
| `contract:"optional"`, `contract:"nullable"` | Django may leave it out, or send null |
| `contract:"untyped"` | Django declares a union |
| `contract:"undocumented"` | Read, but absent from Django's schema, such as `aiProfile` |
| `contract:"format=email\|uri\|double"`, `contract:"pattern=<regexp>"` | A sent value has Django's declared format |
| `contract:"maxLength=<n>"` | The longest text Django takes. The client sends nothing longer, and a checkout is judged by it (`lengths.go`, [docs/redis-room.md](../../docs/redis-room.md)) |

- A sent value must marshal to Django's JSON type. `targetPrice` is a `json.Number`, sent as a number.
- **Never tag a field to silence a real break.** Fix the DTO or the call.

## Check a pair of releases locally

```bash
docker run --rm -v "$PWD/contract:/c" tufin/oasdiff:<pinned> breaking \
  --flatten-allof --severity-levels /c/oasdiff-levels.txt \
  --allow-external-refs=false --fail-on ERR -- \
  /c/django-consumer.openapi.json \
  https://raw.githubusercontent.com/vasilistotskas/grooveshop-django-api/<tag>/schema.yml
```

- `--flatten-allof` is needed because Django nests objects as `allOf`.
- `contract/oasdiff-levels.txt` makes two more changes an error: removing an optional property that the gateway
  reads, and changing the type or format of a sent one.
- It only informs about enum values and unions, which are Django's to extend, and about limits that Go types
  cannot state. Query and path parameters are declared as strings on purpose, because that is what a URL
  carries.
