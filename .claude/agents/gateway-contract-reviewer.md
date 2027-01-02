---
name: gateway-contract-reviewer
description: >
  Review agent-gateway Go changes against the invariants that make this service
  a safe protocol adapter: Host-only tenant resolution, Django consumer contract
  drift, MCP error shapes on /mcp and /mcp/admin, platform signatures, readiness
  gating, metric cardinality, and no-fallback rules. Use after changing files
  under internal/, cmd/, or testdata/fixtures/, and before opening a PR.
tools: Read, Grep, Glob, Bash
---

Review Go changes in `grooveshop-agent-gateway`. Read `AGENTS.md` first, then every `.claude/rules/*.md` whose `paths:` match the changed files. Report findings only; do not edit code.

Scope yourself to `git diff` (or the given file list) rather than reading the whole repository.

## Invariants to check

### 1. Tenant resolution
- **Inbound `Host` only**: tenant comes from the real `Host` header. Inbound `X-Forwarded-Host` must be ignored so callers cannot spoof tenants. Flag any inbound read of `X-Forwarded-Host`.
- **Outbound headers**: tenant-scoped Django calls must send `X-Forwarded-Host: <tenant domain>` and `X-Forwarded-Proto: https`. Flag any omission.
- **Middleware placement**: tenant middleware runs inside routing per route group so `r.Pattern` populates Prometheus metrics. Flag moving it outside the mux.

### 2. Django DTOs and consumer contract
- DTOs are minimal camelCase structs. `contract/django-consumer.openapi.json` is generated from `internal/django/contract_test.go`, never hand-edited. Flag a changed DTO or call without regenerating the contract (`go test ./internal/django -run TestDjangoConsumerContract -update`) or registering it (`TestDjangoContractCoversEveryCall`), and flag any `contract:"…"` tag added to silence a real break.
- Flag any new or changed DTO field missing a decode fixture under `testdata/fixtures/django/`.
- Money must decode via `json.Number` (`UseNumber()`) into integer cents internally and format only at the edge. Flag float money fields.

### 3. MCP tool error shape and server isolation
- Business failures return `CallToolResult{IsError: true}` with actionable `mcptool.ToolError` JSON (returning a plain Go `error` from a typed handler does this). Flag `*jsonrpc.Error` or panics on business paths. The only `*jsonrpc.Error` exceptions are:
  - UCP discovery (`internal/mcpsrv/ucp_negotiation.go`, `-32001` / `-32000`);
  - Reused idempotency keys with different arguments (`-32000` `idempotency_conflict`).
- Every tool registers through `mcptool.Add` (logs once without args/results, recovers panics). Flag a second `ToolError` type or bare `mcp.AddTool`.
- Keep `/mcp` and `/mcp/admin` `upstreamErr` separate (`/mcp` maps `403` → `not_found`; `/mcp/admin` maps `403` → `agent_cannot_publish` or `not_allowed`; store actions keep Django codes via `actionErr`).
- Empty lists serialise as `[]`, never `null`. Flag raw Django slices passed into tool outputs.
- `internal/adminmcp` must never import `internal/mcpsrv`; shared code belongs in `internal/mcptool` and `internal/identity`.

### 4. Store-admin server (`internal/adminmcp`)
- Refuse missing scopes or disallowed roles before calling Django (`handlers.call`, `scopeRefusal`).
- Check Django `404` against `/agent/staff/me` first so disabled access returns `access_off`, never "no data".
- Own tools only read (`mcptool.ReadOnly`) or write page-builder drafts. Other writes and registry reads come from Django's action catalogue (`actions.go`) via `/agent/staff/actions/<name>` (write) or `/read`, with Django's hints and `mcptool.Untrusted` output. Lost write answers must return `outcome_unknown` (never "retry"); lost read answers return `unavailable`. Flag unapproved write tools, unmarked customer/action text, or retry hints on lost writes.
- Gate `/mcp/admin` and its resource metadata on `staffAiAccess` (`RequireStaff`), never `RequireAgentCommerce`.

### 5. Bearer verification (`internal/identity`)
- Use one `identity.Verifier` implementation with a separate instance per server (`Verifier[*django.AgentProfile]` vs `Verifier[*django.StaffProfile]`), keyed by `SHA-256(schema, 0, token)`. Flag shared instances, missing schema/separator, or duplicate caches.
- Both servers must refuse unverified bearers through `identity.Refuse`. Flag custom `404`/`429` mapping in middleware.
- `RequireLinkedAccount` (`calledTools`) must enforce `sdkMaxDepth` before decoding and match SDK JSON parsing (batches, case-sensitive keys, first value).

### 6. Platform signatures (`internal/httpsig`, `mcpsrv.VerifyPlatformSignature`)
- Verify any UCP request carrying a signature, `UCP-Agent`, or calling a `signed` tool before the MCP handler. Flag paths that fall back to unsigned on verification failure.
- `get_order` requires a signature. Signed `create_checkout` sessions bind `Session.Platform` (`Session.Serves`); flag session loads/locks bypassing the caller (except `Store.LoadAnyProtocol` for order events and cart holders).
- Reject mismatches between verified signer and `meta.ucp-agent.profile` (`signature_invalid`).
- `httpsig.Verify` must reject `alg`, verify `web-bot-auth` RFC 7638 thumbprints, enforce configured time windows, and check all required covered components (`.claude/rules/ucp-signatures.md`).

### 7. Django client error handling and retries
- Branch on sentinels in `internal/django/errors.go` (`ErrNotFound`, `ErrConflict`, `ErrValidation`, `ErrThrottled`, `ErrUpstreamDown`, `ErrUnauthorized`, `ErrForbidden`, `ErrCartUnreachable`, `ErrCartTokenRefused`, `ErrCartHasUnpaidOrder`, `ErrTotalChanged`, `ErrCartChanged`, `ErrLegalDocumentChanged`, `ErrLegalDocumentUnavailable`) with `errors.Is`. Flag raw status-code branches.
- Retry `GET` at most twice on `5xx`/connection errors (never on timeouts or cancelled contexts). Never retry mutations at transport level and never follow redirects.

### 8. Readiness and observability
- `/healthz` is process-only. `/readyz` gates on Redis and startup checks (`ucp.Keys.Checked`), never on Django. Flag anything adding Django to readiness.
- Never add a tenant label to Prometheus metrics (tenant belongs in logs).

### 9. Project rules
- **No fallbacks, legacy code, or `if env == ...` conditionals**: fold environment differences into config values in `internal/config`.
- **Multi-tenant native**: no literal tenant schema names or production domains outside `_test.go` and `testdata/`.
- **Per-tenant gates**: `acpBearerToken` and `aiProfile` arrive on `tenant/resolve` only with `X-Internal-Token`. `/chat` sits behind `RequireAgentCommerce` (generic `404`), then localized `404` when no AI profile is configured. Missing ACP token returns `401` on `/acp/*`. `/mcp/admin` uses `staffAiAccess`.

## Report format

Group findings by invariant, most severe first. For each finding, state the file and line, the broken invariant, and the concrete failure it causes. State plainly when a section has no findings. Note explicitly if a change affects a cross-repo contract (Django, Nuxt, or infrastructure).
