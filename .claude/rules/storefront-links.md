---
paths:
  - "internal/storefront/**"
  - "internal/mcpsrv/helpers.go"
  - "internal/feeds/**"
  - "internal/acp/render.go"
  - "internal/ucp/**"
---

# Links into the storefront (`internal/storefront`)

Read this before you build a URL to a page of a store. The paths are a contract with the storefront's `app/pages` and
`server/routes`.

- Build every such link here: products, the cart claim, a placed order, the legal pages, the OAuth metadata.
  Never write `"https://" + domain + path` anywhere else.
- Build one `storefront.Site` from `STOREFRONT_DEFAULT_LOCALE`, and take `Links(domain, lang)` from it.
- A page in the build's default language has no prefix. Any other language has `/<code>` in front. That is what
  the storefront's `prefix_except_default` serves.
- The cart claim is a server route, not a page, so it takes no prefix. It carries `locale=<code>` as a query, only
  for a language other than the build's default. The storefront then redirects to the cart in that language.

| Who builds the link | Language |
|---|---|
| A tool (`linksFor`) | The turn's: a chat on `/en` links `/en/…`, and `/mcp` links the store's default |
| ACP, UCP order webhooks, the Server Card, the feeds | The store's default |
