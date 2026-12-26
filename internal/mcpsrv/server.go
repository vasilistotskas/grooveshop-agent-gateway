// Package mcpsrv exposes the commerce toolset over MCP (stateless
// streamable HTTP). A store's Server carries the tools its features
// serve and the identity it advertises at initialize, and is cached by
// schema, identity and features (serverCache); the tenant itself arrives
// per request via the tenant middleware's context value, which the SDK
// propagates into tool handlers.
package mcpsrv

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpsig"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// Deps are the shared dependencies for all tool handlers.
type Deps struct {
	Django           *django.Client
	Checkout         *checkout.Store
	Flow             *checkout.Flow
	UCP              *ucp.Builder
	MediaURLTemplate string
	AssetsHost       string
	// AllowLocalWebhooks relaxes webhook-endpoint validation for
	// development and the e2e suite, which register httptest servers on
	// 127.0.0.1. Production keeps the strict public-https rule.
	AllowLocalWebhooks bool
	// Profiles resolves the calling platform's UCP profile for
	// capability negotiation on every canonical tool, and for the keys
	// that verify its signed requests.
	Profiles *ucp.ProfileResolver
	// SignatureWindow bounds a request signature's created and expires
	// (VerifyPlatformSignature).
	SignatureWindow httpsig.Window
	// Site builds the links into each store's storefront pages.
	Site    storefront.Site
	Log     *slog.Logger
	Metrics *obs.Metrics
	// ListTTL is how long a client may keep tools/list.
	ListTTL time.Duration
	Version string
}

// NewServer builds the MCP server with the commerce toolset a store with
// features is served: a tool whose feature is off is neither listed nor
// callable. id is what it calls itself in `initialize` — per tenant, and
// identical to the tenant's Server Card (IdentityFor).
func NewServer(d Deps, id Identity, features django.StoreFeatures) *mcp.Server {
	return newServer(d, id, features, mcpSurface)
}

// NewChatServer builds the chat bridge's server: every tool the chat is
// served (servedOn), chat-only ones included, with the cart tools'
// cartId optional (cartToolOf). One in-process client shares it across
// stores, and the bridge offers each store only the tools it is served
// (Offered).
func NewChatServer(d Deps) *mcp.Server {
	return newServer(d, BridgeIdentity, EveryFeature, chatSurface)
}

func newServer(
	d Deps, id Identity, features django.StoreFeatures, s surface,
) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    id.Name,
		Title:   id.Title,
		Version: d.Version,
	}, &mcp.ServerOptions{
		// Tools only. The SDK default also advertises logging (deprecated
		// as of 2026-07-28) and tools.listChanged — a notification a
		// stateless server has no session to send.
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{},
		},
		// The list is the store's (its features and its identity), the
		// same for every caller. A client may list a switched feature's
		// tools for about three TTLs (.claude/rules/mcp-tools.md).
		SetCacheable: mcptool.Cacheable(d.ListTTL, mcptool.CachePublic),
	})
	rec := mcptool.Recorder{Server: s.label(), Log: d.Log,
		Metrics: d.Metrics}
	for _, t := range toolset(&handlers{deps: d, surface: s}) {
		if t.offeredTo(features) && t.servedOn(s) {
			t.register(srv, s, rec)
		}
	}
	return srv
}

// surface is who a server is built for: agents on /mcp, or the
// first-party chat. A tool is served on a set of them (tool.on).
type surface uint8

const (
	mcpSurface surface = 1 << iota
	chatSurface

	everySurface = mcpSurface | chatSurface
)

// label names the surface on each tool call's log line.
func (s surface) label() string {
	if s == chatSurface {
		return mcptool.ServerChat
	}
	return mcptool.ServerMCP
}

// EveryFeature is the feature set the chat server carries tools for.
var EveryFeature = django.StoreFeatures{
	CustomerAccounts: true,
	Catalogue:        true,
	Cart:             true,
	ProductReviews:   true,
	ProductAlerts:    true,
	Favourites:       true,
	Loyalty:          true,
	Promotions:       true,
	// No shopper tool reads it: the staff tools are /mcp/admin's alone.
	StaffAIAccess: true,
}

// tool is one entry of the toolset: its definition, and the typed
// handler bound to it (which a plain slice of *mcp.Tool cannot carry,
// as every handler has its own argument and result types).
type tool struct {
	def *mcp.Tool
	// register adds the tool to a server for a surface, logging and
	// counting each call (mcptool.Add).
	register func(*mcp.Server, surface, mcptool.Recorder)
	// offered, when set, is the store feature the tool serves: a store
	// with it off is not served the tool.
	offered func(django.StoreFeatures) bool
	// on is the surfaces that serve the tool. Discovery advertises what
	// /mcp serves.
	on surface
	// scope, set on an account tool, is the OAuth scope a linked
	// account needs for it (accountScopes).
	scope string
	// changesCart: the tool changes the shopper's cart, and its result
	// names the cart, which the chat widget adopts (ChangesCart).
	changesCart bool
	// signedOnly: the tool serves a platform only by its verified RFC
	// 9421 signature (VerifyPlatformSignature), and refuses an unsigned
	// call.
	signedOnly bool
}

// signed makes t a tool that serves only a verified platform. Its input
// carries meta, which a model cannot supply, so it is /mcp's alone.
func signed(t tool) tool {
	t.signedOnly = true
	return mcpOnly(t)
}

// chatOnly serves t to the chat alone.
func chatOnly(t tool) tool {
	t.on = chatSurface
	return t
}

// mcpOnly serves t on /mcp alone: the chat never registers it.
func mcpOnly(t tool) tool {
	t.on = mcpSurface
	return t
}

// account makes t an account tool needing scope. It is served on /mcp
// alone: its bearer is a linked account's, which a chat shopper, signed
// in through the storefront, does not carry. A store without customer
// accounts serves none, whatever feature t also needs.
func account(scope string, t tool) tool {
	t.scope = scope
	feature := t.offered
	t.offered = func(f django.StoreFeatures) bool {
		return f.CustomerAccounts && (feature == nil || feature(f))
	}
	return mcpOnly(t)
}

// changesCart marks t as a tool that changes the shopper's cart.
func changesCart(t tool) tool {
	t.changesCart = true
	return t
}

func (t tool) servedOn(s surface) bool {
	return t.on&s != 0
}

// onlyWith offers t only to a store with the feature on.
func onlyWith(on func(django.StoreFeatures) bool, t tool) tool {
	t.offered = on
	return t
}

func (t tool) offeredTo(f django.StoreFeatures) bool {
	return t.offered == nil || t.offered(f)
}

// The store features a tool can serve, for onlyWith. Django's `cart`
// already needs its catalogue; the product features read the catalogue
// too, since their products are served only while it is.
func catalogueOn(f django.StoreFeatures) bool { return f.Catalogue }
func cartOn(f django.StoreFeatures) bool      { return f.Cart }
func reviewsOn(f django.StoreFeatures) bool {
	return f.Catalogue && f.ProductReviews
}
func productAlertsOn(f django.StoreFeatures) bool {
	return f.Catalogue && f.ProductAlerts
}
func favouritesOn(f django.StoreFeatures) bool {
	return f.Catalogue && f.Favourites
}
func loyaltyOn(f django.StoreFeatures) bool    { return f.Loyalty }
func promotionsOn(f django.StoreFeatures) bool { return f.Cart && f.Promotions }

// toolOf is a tool served on every surface.
func toolOf[In, Out any](def *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) tool {
	return tool{def: def, on: everySurface, register: func(
		srv *mcp.Server, _ surface, rec mcptool.Recorder,
	) {
		mcptool.Add(srv, rec, def, h)
	}}
}

// cartToolOf is toolOf for a tool that names its cart by cartId. /mcp
// agents always must, so the schema requires it there. In the chat a
// signed-in shopper's turn reaches the cart through their cart token
// instead, so the chat's schema leaves it optional and the handler
// requires it of a guest.
func cartToolOf[In, Out any](
	def *mcp.Tool, h mcp.ToolHandlerFor[In, Out],
) tool {
	return tool{def: def, on: everySurface, register: func(
		srv *mcp.Server, s surface, rec mcptool.Recorder,
	) {
		if s != chatSurface {
			mcptool.Add(srv, rec, def, h)
			return
		}
		schema, err := jsonschema.For[In](&jsonschema.ForOptions{})
		if err != nil {
			panic(fmt.Sprintf("tool %q: input schema: %v", def.Name, err))
		}
		schema.Required = slices.DeleteFunc(schema.Required,
			func(p string) bool { return p == "cartId" })
		chat := *def
		chat.InputSchema = schema
		mcptool.Add(srv, rec, &chat, h)
	}}
}

// definitions is the toolset without handlers, read once: each tool's
// definition and traits.
var definitions = sync.OnceValue(func() []tool { return toolset(&handlers{}) })

// byName is definitions by tool name.
var byName = sync.OnceValue(func() map[string]tool {
	tools := map[string]tool{}
	for _, t := range definitions() {
		tools[t.def.Name] = t
	}
	return tools
})

// toolNamesFor lists the tools NewServer registers for a store with
// features, in order — the `capabilities` of its discovery entry. Read off
// the same toolset, so a new tool is advertised the moment it is served.
func toolNamesFor(features django.StoreFeatures) []string {
	var names []string
	for _, t := range definitions() {
		if t.offeredTo(features) && t.servedOn(mcpSurface) {
			names = append(names, t.def.Name)
		}
	}
	return names
}

// Offered reports whether a store with features is served the named tool.
// The chat bridge asks it, because it shares one server across stores.
func Offered(name string, features django.StoreFeatures) bool {
	t, ok := byName()[name]
	return ok && t.offeredTo(features)
}

// ChangesCart reports whether the named tool changes the shopper's cart:
// the chat widget adopts the cart its result names.
func ChangesCart(name string) bool {
	return byName()[name].changesCart
}

// representativeQueries are requests a shopper's agent makes that this
// toolset serves: catalog search, delivery and pickup options, cart and
// checkout, order tracking. ARD registries build their semantic index
// from them (ARD v0.91 §4.2 wants 2–5); store is the merchant's title.
func representativeQueries(store string) []string {
	return []string{
		"What does " + store + " sell, and how much does it cost?",
		"Which delivery and parcel-locker pickup options does " + store +
			" offer near my postal code?",
		"Add this product to my " + store + " cart and give me the " +
			"checkout link",
		"Where is my " + store + " order, and what is its tracking link?",
	}
}

// sayPerUnit ends the description of every tool that answers with a
// product's price: the law has the price per unit stand beside it.
const sayPerUnit = " Where a product has a pricePerUnit (its price per " +
	"kilogram, litre and so on), say it every time you say its price."

// toolset is every tool the server carries, with its handler on h.
func toolset(h *handlers) []tool {
	return []tool{
		onlyWith(catalogueOn, toolOf(&mcp.Tool{
			Name:        "search_products",
			Annotations: mcptool.ReadOnly("Search products"),
			Description: "Search the store's product catalog by free text " +
				"with optional category and price filters. Greek and English " +
				"queries both work (Greeklish is expanded server-side). " +
				"Returns product ids usable with get_product; prices are " +
				"VAT-inclusive." + sayPerUnit,
		}, h.searchProducts)),

		onlyWith(catalogueOn, toolOf(&mcp.Tool{
			Name:        "get_product",
			Annotations: mcptool.ReadOnly("Get a product"),
			Description: "Fetch one product by id: localized name and " +
				"description, VAT-inclusive price, live stock, rating " +
				"(1–10, when the store has reviews), page URL, image and " +
				"purchasable variants." + sayPerUnit,
		}, h.getProduct)),

		onlyWith(catalogueOn, toolOf(&mcp.Tool{
			Name:        "list_categories",
			Annotations: mcptool.ReadOnly("Product categories"),
			Description: "List the store's product category tree (ids and " +
				"localized names). Category ids can be passed to " +
				"search_products to narrow a search.",
		}, h.listCategories)),

		onlyWith(catalogueOn, toolOf(&mcp.Tool{
			Name:        "get_trending_searches",
			Annotations: mcptool.ReadOnly("Trending searches"),
			Description: "Popular search queries in this store over the last " +
				"24 hours — useful to discover what shoppers are looking at. " +
				"Feed a query into search_products to see the products.",
		}, h.getTrendingSearches)),

		onlyWith(reviewsOn, toolOf(&mcp.Tool{
			Name:        "get_product_reviews",
			Annotations: mcptool.ReadOnly("Product reviews"),
			Description: "The store's approved reviews of a product: overall " +
				"rating, and recent reviews with their rating (both 1–10), " +
				"comment and verifiedPurchase. Call a review a verified " +
				"purchase only when its verifiedPurchase is true; nothing " +
				"says the others come from buyers." + mcptool.UntrustedNote(
				"Text a customer typed (the reviewer's name, the comment)"),
		}, h.getProductReviews)),

		onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:        "get_shipping_options",
			Annotations: mcptool.ReadOnly("Delivery options"),
			Description: "Available delivery methods for a destination " +
				"country with prices and free-shipping thresholds. Kinds: " +
				"home_delivery and pickup_point (lockers/shops). When " +
				"checking out a cart, pass its cartId: the options are " +
				"priced as its order would be, and methods it is too large " +
				"or too heavy for are left out.",
		}, h.getShippingOptions)),

		onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:        "find_pickup_points",
			Annotations: mcptool.ReadOnly("Find pickup points"),
			Description: "Find parcel pickup points near a postal code, " +
				"searching only the pickup carriers this store delivers " +
				"with to that country (ACS Smartpoint lockers/shops, BOX " +
				"NOW lockers); says so when it has none. BOX NOW lockers " +
				"are searched only with the shopper's city and street: " +
				"ask the shopper for them. Each point's destinationId " +
				"selects it in a UCP checkout's pickup method.",
		}, h.findPickupPoints)),

		onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:        "get_payment_methods",
			Annotations: mcptool.ReadOnly("Payment methods"),
			Description: "Payment methods this store accepts (e.g. card via " +
				"Viva/Stripe, cash on delivery), with any extra cost and " +
				"free thresholds. Optionally filter by the shipping " +
				"provider/kind you plan to use.",
		}, h.getPaymentMethods)),

		// Open on every store, as track_order is: return terms bind
		// orders already placed.
		toolOf(&mcp.Tool{
			Name:        "get_store_policies",
			Annotations: mcptool.ReadOnly("Return policy"),
			Description: "The store's return terms as it states them: " +
				"the return window in days after delivery, who pays " +
				"return shipping, and the link to its return-policy " +
				"page. A term it has not stated is absent; never fill " +
				"one in.",
		}, h.getStorePolicies),

		// Not in the chat: add_to_cart without a cart creates one, which
		// the widget adopts, and a cart the model created while the
		// widget sent one would never reach the shopper.
		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:        "create_cart",
			Annotations: mcptool.Adds("Create a cart"),
			Description: "Create an empty shopping cart. Persist the returned " +
				"cartId — every cart and checkout tool needs it. add_to_cart " +
				"also creates a cart implicitly when called without one.",
		}, h.createCart))),

		onlyWith(cartOn, cartToolOf(&mcp.Tool{
			Name:        "get_cart",
			Annotations: mcptool.ReadOnly("Get the cart"),
			Description: "Fetch a cart's current lines and totals by cartId, " +
				"including any applied coupon, promotion discount and " +
				"promotional free shipping." + sayPerUnit,
		}, h.getCart)),

		changesCart(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:        "add_to_cart",
			Annotations: mcptool.Adds("Add to cart"),
			Description: "Add a product to the cart (increments the line if " +
				"already present). Omit cartId on the first call to create " +
				"the cart implicitly; persist the returned cartId." +
				sayPerUnit,
		}, h.addToCart))),

		changesCart(onlyWith(cartOn, cartToolOf(&mcp.Tool{
			Name:        "update_cart_item",
			Annotations: mcptool.Changes("Change a quantity"),
			Description: "Change a cart line's quantity." + sayPerUnit,
		}, h.updateCartItem))),

		changesCart(onlyWith(cartOn, cartToolOf(&mcp.Tool{
			Name:        "remove_cart_item",
			Annotations: mcptool.Changes("Remove from the cart"),
			Description: "Remove a line from the cart." + sayPerUnit,
		}, h.removeCartItem))),

		onlyWith(cartOn, cartToolOf(&mcp.Tool{
			Name:        "get_checkout_link",
			Annotations: mcptool.ReadOnly("Checkout link"),
			Description: "Get the URL where the shopper completes checkout in " +
				"their browser — reviewing the cart, choosing delivery and " +
				"paying (card via the store's payment provider, or cash on " +
				"delivery). Payment always happens on the store's own pages, " +
				"never in chat.",
		}, h.getCheckoutLink)),

		// Chat-only: the owner allowed the assistant coupons on the
		// shopper's cart; /mcp agents apply codes through checkout.
		changesCart(chatOnly(onlyWith(promotionsOn, toolOf(&mcp.Tool{
			Name:        "apply_coupon",
			Annotations: mcptool.Changes("Apply a coupon"),
			Description: "Apply a coupon code the shopper gave you to their " +
				"cart (one coupon per cart: a new code replaces the " +
				"previous one). Returns the cart with its new totals; a " +
				"code the store refuses comes back with its reason." + sayPerUnit,
		}, h.applyCoupon)))),

		changesCart(chatOnly(onlyWith(promotionsOn, toolOf(&mcp.Tool{
			Name:        "remove_coupon",
			Annotations: mcptool.Changes("Remove the coupon"),
			Description: "Remove the coupon applied to the shopper's cart. " +
				"Returns the cart with its new totals." + sayPerUnit,
		}, h.removeCoupon)))),

		toolOf(&mcp.Tool{
			Name:        "track_order",
			Annotations: mcptool.ReadOnly("Track an order"),
			Description: "Track an existing order by its number (in the " +
				"order's emails) with the email it was placed with, or by " +
				"its uuid: fulfilment status, payment status, totals and " +
				"the carrier tracking link once shipped.",
		}, h.trackOrder),

		onlyWith(productAlertsOn, toolOf(&mcp.Tool{
			Name:        "subscribe_product_alert",
			Annotations: mcptool.Adds("Product alert"),
			Description: "Subscribe an email address to a product alert: " +
				"restock (back in stock) or price_drop (price falls to a " +
				"target). Useful when a product is out of stock or too " +
				"expensive right now.",
		}, h.subscribeProductAlert)),

		// Account-scoped tools: need a linked shopper account (OAuth
		// authorization-code + PKCE against the store's identity provider;
		// discovery via /.well-known/oauth-protected-resource/mcp). The
		// bearer token travels on the MCP HTTP request's Authorization
		// header and is forwarded to Django, which enforces scopes. An
		// anonymous call is challenged for the scopes (RequireLinkedAccount).
		account("orders:read", toolOf(&mcp.Tool{
			Name:        "my_orders",
			Annotations: mcptool.ReadOnly("My orders"),
			Description: "The linked shopper's recent orders (requires a " +
				"connected account with the orders:read scope). Returns " +
				"status, payment state and totals; use track_order with an " +
				"orderUuid for carrier tracking.",
		}, h.myOrders)),

		account("loyalty:read", onlyWith(loyaltyOn, toolOf(&mcp.Tool{
			Name:        "my_loyalty_points",
			Annotations: mcptool.ReadOnly("My loyalty points"),
			Description: "The linked shopper's loyalty summary — spendable " +
				"points, level and tier (requires a connected account with " +
				"the loyalty:read scope).",
		}, h.myLoyaltyPoints))),

		account("favourites:read", onlyWith(favouritesOn, toolOf(&mcp.Tool{
			Name:        "my_favourites",
			Annotations: mcptool.ReadOnly("My favourites"),
			Description: "The linked shopper's favourite products — the " +
				"basis for personalised recommendations (requires a " +
				"connected account with the favourites:read scope)." + sayPerUnit,
		}, h.myFavourites))),

		// UCP checkout capability (dev.ucp.shopping.checkout), MCP transport
		// binding. Tool names, argument names and argument shapes come from
		// the OpenRPC document the profile advertises, so a platform that
		// generates calls from it reaches these unmodified: `meta` carries
		// protocol metadata, `id` names the target session, and `checkout`
		// carries the domain object. Structured output is the UCP checkout
		// session.
		//
		// The six UCP tools (these five and get_order) are never in the
		// chat: a model cannot supply `meta.ucp-agent.profile`, and the
		// assistant hands the shopper a checkout link instead.
		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:         "create_checkout",
			InputSchema:  createCheckoutInput,
			Annotations:  mcptool.Replaces("Start a checkout"),
			OutputSchema: checkoutResultSchema,
			Description: "UCP: start a checkout session. Send " +
				"checkout.line_items (or cart_id for a cart built with the " +
				"cart tools). A cart has one checkout at a time: cart_id " +
				"for a cart in an open checkout cancels that checkout " +
				"and starts this one. Then send update_checkout with the " +
				"whole checkout until status is ready_for_complete. " +
				"If a message has code " + django.CodeLegalDocumentUnavailable +
				", stop: the store cannot take orders until it publishes " +
				"that text; do not start another checkout. " +
				"Requires meta.ucp-agent.profile.",
		}, h.createCheckout))),

		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:         "get_checkout",
			InputSchema:  getCheckoutInput,
			Annotations:  mcptool.ReadOnly("Get a checkout"),
			OutputSchema: checkoutResultSchema,
			Description: "UCP: read the current state of a checkout " +
				"session, including its totals, messages and the payment " +
				"instruments available for it. Requires " +
				"meta.ucp-agent.profile.",
		}, h.getCheckout))),

		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:         "update_checkout",
			InputSchema:  updateCheckoutInput,
			Annotations:  mcptool.Changes("Update a checkout"),
			OutputSchema: checkoutResultSchema,
			Description: "UCP: replace a checkout session with the " +
				"checkout sent, so send all of it each time: " +
				"line_items and buyer as they should now be (an omitted " +
				"buyer is cleared), and discounts.codes to keep its " +
				"codes (omitted, they are cleared once the discount " +
				"extension is negotiated), and fulfillment, cleared when " +
				"omitted once the fulfillment extension is negotiated: " +
				"the method chosen holds the line_item_ids, either the " +
				"shipping method with its destination (the address, " +
				"street_address with its house number) and its group's " +
				"selected_option_id (the carrier), or the pickup method " +
				"with its selected_destination_id (a point it lists, or a " +
				"destinationId from find_pickup_points). The payment " +
				"selection is kept when omitted. Requires " +
				"meta.ucp-agent.profile.",
		}, h.updateCheckout))),

		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:         "complete_checkout",
			InputSchema:  completeCheckoutInput,
			Annotations:  mcptool.Changes("Place the order"),
			OutputSchema: checkoutResultSchema,
			Description: "UCP: place the order as the checkout " +
				"stands. Send checkout.payment {} to keep the payment " +
				"method the checkout holds; a checkout that holds none " +
				"may name one instrument it advertised in " +
				"checkout.payment.instruments, taken when it adds no " +
				"fee. Offline methods (cash on delivery) " +
				"complete immediately; card payment via Viva returns " +
				"continue_url where the buyer authorizes on the store's " +
				"hosted page. Requires meta.ucp-agent.profile and " +
				"meta.idempotency-key.",
		}, h.completeCheckout))),

		// UCP order capability (dev.ucp.shopping.order), MCP transport
		// binding. Its conformance section requires exactly this tool.
		signed(toolOf(&mcp.Tool{
			Name:         "get_order",
			InputSchema:  getOrderInput,
			Annotations:  mcptool.ReadOnly("Get an order"),
			OutputSchema: orderResultSchema,
			Description: "UCP: the current state of an order your platform " +
				"placed through this surface — line items with per-line " +
				"fulfilment status, totals and the permalink. Requires " +
				"meta.ucp-agent.profile and a request signed per RFC 9421 " +
				"with a key your UCP profile publishes, the platform that " +
				"signed the order's create_checkout. Use track_order for " +
				"shipment tracking or for orders placed on the web.",
		}, h.getOrder)),

		mcpOnly(onlyWith(cartOn, toolOf(&mcp.Tool{
			Name:         "cancel_checkout",
			InputSchema:  cancelCheckoutInput,
			Annotations:  mcptool.Changes("Cancel a checkout"),
			OutputSchema: checkoutResultSchema,
			Description: "UCP: abandon a checkout session the buyer is no " +
				"longer pursuing. Already-canceled sessions succeed " +
				"unchanged. Requires meta.ucp-agent.profile and " +
				"meta.idempotency-key.",
		}, h.cancelCheckout))),
	}
}

// maxRequestBodyBytes bounds a request: tool arguments are a few KB at most,
// and the SDK default of 4 MiB is a lot of buffering for an anonymous
// endpoint.
const maxRequestBodyBytes = 256 << 10

// Handler wraps the server in the stateless streamable HTTP transport.
func Handler(d Deps) http.Handler {
	cache := &serverCache{deps: d, servers: map[string]*mcp.Server{}}
	return mcp.NewStreamableHTTPHandler(
		cache.forRequest,
		&mcp.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			PropagateRequestCancellation: true,
			MaxRequestBodyBytes:          maxRequestBodyBytes,
			Logger:                       d.Log,
		},
	)
}

// serverCache hands out one MCP server per tenant identity.
//
// A store is served the tools of the features it has on, under its own
// identity, so building a server costs one pass over the toolset, done
// once per store and feature set rather than per request. The tenant
// middleware wraps this handler from outside, so the request context
// already carries the resolved tenant.
type serverCache struct {
	mu      sync.Mutex
	deps    Deps
	servers map[string]*mcp.Server
}

// maxCachedServers bounds the map the way the UCP key cache is bounded:
// schemas are operator-created and few, but nothing should grow without
// a ceiling. Past it the map is dropped and rebuilt on demand.
const maxCachedServers = 512

// forRequest returns nil — which the SDK answers with 400 — for a request
// without a tenant; the tenant middleware in front makes that unreachable.
func (c *serverCache) forRequest(r *http.Request) *mcp.Server {
	t, ok := tenant.FromContext(r.Context())
	if !ok {
		return nil
	}
	return c.get(t.SchemaName, IdentityFor(t), t.Features)
}

// get keys by schema, identity AND features, so a store rename reaches
// initialize, and a feature switched on or off reaches tools/list, without
// a restart; the superseded entry ages out with the map bound.
func (c *serverCache) get(
	schema string, id Identity, features django.StoreFeatures,
) *mcp.Server {
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%+v", schema, id.Name, id.Title, features)
	c.mu.Lock()
	defer c.mu.Unlock()
	if srv, hit := c.servers[key]; hit {
		return srv
	}
	if len(c.servers) >= maxCachedServers {
		c.servers = map[string]*mcp.Server{}
	}
	srv := NewServer(c.deps, id, features)
	c.servers[key] = srv
	return srv
}
