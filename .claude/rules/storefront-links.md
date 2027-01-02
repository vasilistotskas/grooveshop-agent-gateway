---
paths:
  - "internal/storefront/**"
  - "internal/mcpsrv/helpers.go"
  - "internal/feeds/**"
  - "internal/acp/render.go"
  - "internal/ucp/**"
---

# Storefront links (`internal/storefront`)

This rule applies whenever gateway code builds a URL pointing to the Nuxt storefront. The paths are a cross-repo contract with `grooveshop-storefront-ui-node-nuxt` (`app/pages` and `server/routes`).

- Build every storefront link through `internal/storefront` (product, cart claim, order success, legal pages, OAuth metadata). Never write `"https://" + domain + path` literals in renderers.
- Construct `storefront.Site` once from `STOREFRONT_DEFAULT_LOCALE` and call `Links(domain, lang)` per request. Links leave the build default unprefixed and prefix every other language with `/<code>` (`@nuxtjs/i18n` `prefix_except_default`).
- `CartClaim` targets a Nitro server route (`server/routes/cart/claim.get.ts`), not a page, so it never uses a path prefix. It passes `locale=<code>` as a query parameter only when `lang` differs from the build default, and the storefront redirects to the cart in that language.
- Choose the language by surface: MCP tools use the turn's language (`mcpsrv` `linksFor` / `django.Language`, so a chat turn on `/en` links `/en/...` and `/mcp` links the store's default). ACP, UCP order webhooks, the Server Card, and feeds always link the store's default language.
