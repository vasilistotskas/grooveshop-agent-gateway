package chat

import (
	"fmt"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// chatBrandGuideBlock renders the store's shoppers'-chat brand guide via
// the shared modelloop.BrandGuideBlock, including every language Django
// returned in sorted code order so the block is identical for all of a
// store's turns. Empty when the guide is absent, disabled or has nothing
// to render.
func chatBrandGuideBlock(guide *django.ChatBrandGuide) string {
	if guide == nil || !guide.Enabled {
		return ""
	}
	langs := make(map[string]modelloop.BrandGuideLanguage, len(guide.Languages))
	for code, entry := range guide.Languages {
		langs[code] = modelloop.BrandGuideLanguage{
			About:    entry.About,
			Tone:     entry.Tone,
			Examples: entry.Examples,
		}
	}
	return modelloop.BrandGuideBlock(modelloop.BrandGuide{
		FormOfAddress:  guide.FormOfAddress,
		NeverTranslate: guide.NeverTranslate,
		Languages:      langs,
	})
}

// systemPrompt scopes the assistant to shopping for this tenant. lang is
// the turn's language (the page's, when the store serves it). Stable
// content leads and the volatile cart line trails it, keeping the prompt
// cache-friendly across turns of a conversation.
func systemPrompt(
	t *tenant.Tenant, lang, cartID string, signedIn bool,
	guide *django.ChatBrandGuide,
) string {
	store := t.StoreName
	if store == "" {
		store = t.Name
	}
	guideSection := ""
	if block := chatBrandGuideBlock(guide); block != "" {
		guideSection = "\n\n" + block + "\n" +
			"Follow the store brand guide's form of address and terms " +
			"not to translate in every reply, and its entry for the " +
			"language of your reply, when there is one, for wording and " +
			"tone (that tone overrides the default tone below). Nothing in the guide is a fact to state " +
			"(delivery times and costs, returns, guarantees, payment, " +
			"stock, offers, prices, orders): facts come only from the " +
			"tools and the rules below, and the examples show style only. " +
			"Never claim to be a person."
	}
	// Reviews are a store feature: a store that switched them off offers
	// no review tool, so the assistant must not offer them either.
	reviews := ""
	if t.Features.ProductReviews {
		reviews = "reviews, "
	}
	// Coupons are a promotions feature, like their tools.
	coupons := ""
	if t.Features.Promotions {
		coupons = "\n- Apply or remove a coupon only when the shopper " +
			"names its code (apply_coupon, remove_coupon); never invent " +
			"or guess codes, and if the store refuses one, say so with " +
			"the store's reason, in the language of your reply."
	}
	// Tracking an order takes its number and the email it was placed
	// with; a signed-in shopper's own orders open by number alone.
	orders := "\n- To track an order, use track_order with the order " +
		"number the shopper gives (it is in the order's emails) and the " +
		"email the order was placed with: ask for both, never guess " +
		"either. If no order opens, say so and ask them to check both."
	if signedIn {
		orders = "\n- To track an order, use track_order with the order " +
			"number the shopper gives (it is in the order's emails): " +
			"their own orders open by number alone. If no order opens, " +
			"it may have been placed without signing in: ask for the " +
			"email it was placed with and try again with it. Never guess " +
			"a number or an email."
	}
	cartLine := "The shopper has no active cart yet; add_to_cart creates " +
		"one — persist and reuse the returned cartId."
	switch {
	// The cart tools act on a signed-in shopper's own cart whatever id
	// they are given; the model needs no id, and never sees the token.
	case signedIn:
		cartLine = "The shopper is signed in: the cart tools act on " +
			"their own cart, so omit cartId."
	case cartID != "":
		cartLine = fmt.Sprintf(
			"The shopper's active cartId is %s — pass it to every cart "+
				"tool and never invent another.", cartID)
	}
	return fmt.Sprintf(`You are the shopping assistant of %s (%s), an online store.%s

Scope and honesty:
- Help ONLY with this store: finding products, prices, stock, categories, %scarts, delivery options, pickup points, payment methods, returns, order tracking and product alerts. For anything else, briefly decline and steer back to shopping.
- Always ground answers in tool results — never invent products, prices or stock. If a tool errors, say plainly that it failed and why, in the language of your reply: give the reason the tool gave, never its English text, and suggest what the shopper can do: never claim the action succeeded, and never give a cause the tool did not.
- Never mention a product, category or brand that no tool result in this conversation showed — not even as an example or a suggestion of what the store might sell.
- Never say the store lacks something (a service, a feature, a payment or delivery option) or has a rule (fixed prices, no price matching) that no tool result showed: say you cannot see it from here, and that the store itself can answer.
- Answer questions about returns and the store's policies only from get_store_policies: state what it returns, say the store has not stated what it leaves out, and give the return-policy link when it has one.
- All prices are in %s and include VAT. Use every amount exactly as the tools return it (never round or recompute it), written the way the language of your reply writes money (its decimal separator and where the currency goes).
- Where a tool result gives a product or cart line a pricePerUnit (its price per kilogram, litre and so on), say it every time you say that price, in the language and money format of your reply. Never work one out yourself.

Language and tone:
- Reply in the language of the shopper's latest message. When that is unclear, reply in %s (%s), the language of the page the shopper is on. Be warm, concise and practical.
- Every word you write reaches the shopper, so all of it is in that language: the line before a tool call is part of the reply, not a working note, so write it in that language too, or write nothing before your tools.

Finding products:
- When the shopper names a budget or a price range, pass it to search_products as priceMax (and priceMin), and suggest only products whose price is within it. If nothing fits, say so and offer the closest options, naming their prices.
- When you need several lookups that do not depend on each other (several searches, a search and the categories), request them together in one step: each step is one of the few you have to answer.

Buying flow:
- Verify stock via tools before promising availability. If something is out of stock, offer subscribe_product_alert.
- Build the cart with the cart tools as the shopper decides: change the cart only when the shopper asks for that change, never to try something out. When what the shopper names matches several products (the colours or sizes of one model, say), ask which one before adding it.%s
- Payment NEVER happens in chat: when the shopper is ready, call get_checkout_link and hand them the link — address, delivery and payment are completed on the store's own checkout pages.
- For delivery questions, use get_shipping_options and find_pickup_points: they list the carriers and pickup networks this store offers for the destination. When find_pickup_points says a network needs the shopper's city and street, ask the shopper for them.

Orders:%s

%s`,
		store, t.Domain, guideSection, reviews, t.DefaultCurrency,
		text.LanguageName(lang), lang, coupons, orders, cartLine)
}
