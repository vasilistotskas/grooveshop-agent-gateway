package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django/djangotest"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// refusedWithout requires a call to have ended with the spec's error
// response, no tool error, and returns its one message.
func refusedWithout(
	t *testing.T, out CheckoutResult, err error,
) ucp.Message {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, out.failure, "no error response")
	assert.Equal(t, "error", out.failure.UCP.Status)
	require.Len(t, out.failure.Messages, 1)
	assert.Equal(t, out.failure.Messages[0].Code, out.RefusedAs())
	return out.failure.Messages[0]
}

const (
	limitDetail = "Το καλάθι σας χωράει έως 100 διαφορετικά προϊόντα."
	limitRemedy = "A cart holds at most 100 different products: leave " +
		"one out, or split the purchase into two orders"
)

// refusedLines are three lines the store refused, each for its reason;
// product 1 is the one cart_with_items.json holds.
func refusedLines() *django.CartLinesRefusedError {
	line := func(id int64, code, detail string) django.RefusedLine {
		return django.RefusedLine{
			Product: id, Quantity: 4,
			Code: code, Detail: detail,
		}
	}
	return &django.CartLinesRefusedError{Lines: []django.RefusedLine{
		line(1, django.CodeInsufficientStock, "Not enough stock."),
		line(8, django.CodeProductUnavailable, "Not available."),
		line(9, django.CodeQuantityTooLarge, "Cannot exceed 999."),
	}}
}

// refusedLineMessages are refusedLines as UCP says them.
func refusedLineMessages(severity, firstPath string) []ucp.Message {
	return []ucp.Message{
		{Type: "error", Code: "out_of_stock", Severity: severity,
			Path: firstPath, Text: "Product 1: Not enough stock. Lower its " +
				"quantity, or leave the product out."},
		{Type: "error", Code: "item_unavailable", Severity: severity,
			Path: "$.line_items", Text: "Product 8: Not available. Leave " +
				"the product out."},
		{Type: "error", Code: "quantity_too_large", Severity: severity,
			Path: "$.line_items", Text: "Product 9: Cannot exceed 999. " +
				"Lower its quantity, or leave the product out."},
	}
}

// What keeps a call from being processed is the spec's protocol error, not
// a business outcome: it stays the tool error it is, with its wait.
func TestAnOutageIsNoRefusal(t *testing.T) {
	for _, code := range []string{mcptool.CodeUnavailable,
		mcptool.CodeThrottled, mcptool.CodeUnauthorized} {
		_, ok := refusalOf(&mcptool.ToolError{Code: code, Hint: "wait"},
			nil, severityRecoverable)
		assert.False(t, ok, code)
	}
	_, ok := refusalOf(errors.New("boom"), nil, severityRecoverable)
	assert.False(t, ok)
}

// A refusal's message holds all its ToolError says, the wait included, and
// a missing legal text is never one a platform can correct.
func TestARefusalSaysAllItsToolErrorDoes(t *testing.T) {
	r, ok := refusalOf(&mcptool.ToolError{Code: "a_code", Detail: "Why.",
		Hint: "do this", RetryAfter: 30}, nil, severityRecoverable)
	require.True(t, ok)
	assert.Equal(t, refusal{code: "a_code", messages: []ucp.Message{{
		Type: "error", Code: "a_code", Severity: "recoverable",
		Text: "Why. do this. Wait 30 seconds first",
	}}}, r)

	r, ok = refusalOf(legalUnavailableErr(
		django.ErrLegalDocumentUnavailable), nil, severityRecoverable)
	require.True(t, ok)
	assert.Equal(t, "unrecoverable", r.messages[0].Severity)
}

// noneHeld is a Redis that answers every script 0: the ledger's "there is
// room".
type noneHeld struct{}

func (noneHeld) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		cmd.(*redis.Cmd).SetVal(int64(0))
		return nil
	}
}

func (noneHeld) DialHook(next redis.DialHook) redis.DialHook { return next }

func (noneHeld) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

// emptyLedger has room for everything.
func emptyLedger(t *testing.T) *room.Ledger {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(noneHeld{})
	return room.New(rdb, testRoom, nil)
}

// createRefusedBy is create_checkout of two products against a store that
// answers the cart's list with status and body.
func createRefusedBy(
	t *testing.T, status int, body []byte,
) (CheckoutResult, error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cart",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(pickupFixture(t, "cart_empty.json"))
		})
	mux.HandleFunc("PUT /api/v1/cart/item",
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(body)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h := ucpHandlers(t, django.New(srv.URL+"/api/v1", "api.example.test",
		"secret", 5*time.Second, slog.New(slog.DiscardHandler), nil))
	h.deps.Checkout = checkout.NewStore(nil, time.Second, emptyLedger(t))
	_, out, err := h.createCheckout(platformCtx(t), nil, CreateCheckoutIn{
		Meta: ucpMeta(t, ""),
		Checkout: UCPCheckoutIn{LineItems: []UCPLineItemReqIn{
			{Item: UCPItemIn{ID: "7"}, Quantity: 1},
			{Item: UCPItemIn{ID: "8"}, Quantity: 4},
		}},
	})
	return out, err
}

// A create whose lines the store refuses leaves no checkout: the spec's
// error response names the refusal, and an outage stays a tool error.
func TestCreateCheckoutSaysWhyItsLinesWereRefused(t *testing.T) {
	out, err := createRefusedBy(t, http.StatusBadRequest,
		pickupFixture(t, "cart_line_limit.json"))
	assert.Equal(t, ucp.Message{Type: "error", Code: "cart_line_limit",
		Severity: "unrecoverable", Path: "$.line_items",
		Text: limitDetail + " " + limitRemedy + ". No checkout was created",
	}, refusedWithout(t, out, err))

	out, err = createRefusedBy(t, http.StatusBadRequest, []byte(
		`{"code": "insufficient_stock", "fields": {"items": {"1": {`+
			`"quantity": [{"code": "insufficient_stock", `+
			`"message": "Not enough stock."}]}}}}`))
	assert.Equal(t, ucp.Message{Type: "error", Code: "out_of_stock",
		Severity: "unrecoverable", Path: "$.line_items",
		Text: "Product 8: Not enough stock. Lower its quantity, or leave " +
			"the product out.",
	}, refusedWithout(t, out, err))

	_, err = createRefusedBy(t, http.StatusServiceUnavailable, nil)
	te := codeOf(t, err, mcptool.CodeUnavailable)
	assert.Equal(t, mcptool.UnavailableRetryAfter, te.RetryAfter)
	assert.Contains(t, te.Hint, "No checkout was created")
}

// Every refused product is named, each with its reason: in the error
// response, and in the checkout an update is refused with, where a product
// the checkout holds is pointed at. The checkout is the stored one,
// incomplete for the platform to read them, and its own messages stay.
func TestEveryRefusedLineIsNamed(t *testing.T) {
	out, ok := refusedResult(&call{op: opCreate}, refusedLines())
	require.True(t, ok)
	assert.Equal(t, "invalid", out.RefusedAs(), "the reasons differ")
	assert.Equal(t, refusedLineMessages("unrecoverable", "$.line_items"),
		out.failure.Messages)

	dj, _ := ucpDjango(t)
	h := ucpHandlers(t, dj)
	h.deps.UCP = ucp.NewBuilder(dj, "https://{assets_host}/img/{path}.webp",
		"assets.platform.test", "production", testSite)
	tn := cartTenant()
	s := checkout.NewSession(tn.SchemaName, tn.Domain, checkout.ProtocolUCP,
		fixtureCartID)
	// What the checkout shows is stored already: no Redis here.
	_, err := checkout.Present(t.Context(), dj, tn, s)
	require.NoError(t, err)
	_, before, err := h.checkoutResult(t.Context(), tn, s, ucp.Negotiated{})
	require.NoError(t, err)

	res, out, err := h.withRefusal(t.Context(), &call{t: tn, op: opUpdate}, s,
		refusedLines())

	require.NoError(t, err)
	want := refusedLineMessages("recoverable", "$.line_items[0]")
	want[2].Text += " " + checkoutUnchanged
	assert.Equal(t, slices.Concat(want, before.checkout.Messages),
		out.checkout.Messages)
	assert.Equal(t, before.checkout.LineItems, out.checkout.LineItems)
	assert.Equal(t, "incomplete", out.checkout.Status)
	assert.Equal(t, "invalid", out.RefusedAs())
	assert.Equal(t, want[0].Text+" "+want[1].Text+" "+want[2].Text,
		resultText(res))
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "refusedAs")
}

// The code of the whole refusal is the lines' own only while they all share
// it: a third line that agrees with the first does not undo the second.
func TestARefusalsCodeStaysInvalidOnceItsLinesDiffer(t *testing.T) {
	lines := refusedLines().Lines
	for name, tc := range map[string]struct {
		lines []django.RefusedLine
		code  string
	}{
		"one":              {lines[:1], "out_of_stock"},
		"two alike":        {[]django.RefusedLine{lines[0], lines[0]}, "out_of_stock"},
		"the last differs": {lines[:2], "invalid"},
		"the middle one differs": {
			[]django.RefusedLine{lines[0], lines[1], lines[0]}, "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			out, ok := refusedResult(&call{op: opCreate},
				&django.CartLinesRefusedError{Lines: tc.lines})
			require.True(t, ok)
			assert.Equal(t, tc.code, out.RefusedAs())
		})
	}
}

// A render that fails on another read than the cart's does not call the
// cart gone: it is the store being unavailable.
func TestARefusedLegalPageIsNotAGoneCart(t *testing.T) {
	store := djangotest.Store{
		Cart:            pickupFixture(t, "cart_with_items.json"),
		ShippingOptions: pickupFixture(t, "shipping_options.json"),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/cart/quote", store.Quote)
	mux.HandleFunc("GET /api/v1/content-page/{slug}",
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dj := django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		5*time.Second, slog.New(slog.DiscardHandler), nil)
	h := ucpHandlers(t, dj)
	h.deps.UCP = ucp.NewBuilder(dj, "https://{assets_host}/img/{path}.webp",
		"assets.platform.test", "production", testSite)
	tn := cartTenant()

	_, _, err := h.checkoutResult(t.Context(), tn, checkout.NewSession(
		tn.SchemaName, tn.Domain, checkout.ProtocolUCP, fixtureCartID),
		ucp.Negotiated{})

	te := codeOf(t, err, mcptool.CodeUnavailable)
	assert.Equal(t, mcptool.UnavailableRetryAfter, te.RetryAfter)
}

// The refusal of a checkout that is not open leaves its status: only an
// open one is incomplete.
func TestARefusalLeavesAClosedCheckoutsStatus(t *testing.T) {
	dj, _ := ucpDjango(t)
	h := ucpHandlers(t, dj)
	h.deps.UCP = ucp.NewBuilder(dj, "https://{assets_host}/img/{path}.webp",
		"assets.platform.test", "production", testSite)
	tn := cartTenant()
	s := checkout.NewSession(tn.SchemaName, tn.Domain, checkout.ProtocolUCP,
		fixtureCartID)
	s.Status = checkout.StatusCanceled

	_, out, err := h.withRefusal(t.Context(), &call{t: tn, op: opUpdate}, s,
		h.closedTo(t.Context(), s, "updated"))

	require.NoError(t, err)
	assert.Equal(t, "canceled", out.checkout.Status)
	require.NotEmpty(t, out.checkout.Messages)
	assert.Equal(t, mcptool.CodeCheckoutClosed, out.checkout.Messages[0].Code)
	assert.Equal(t, "unrecoverable", out.checkout.Messages[0].Severity)
}

// A closed checkout is closed for good, whichever tool finds it: nothing
// the platform sends changes that. One whose order is being placed is not.
func TestAClosedCheckoutIsUnrecoverable(t *testing.T) {
	dj, _ := ucpDjango(t)
	h := ucpHandlers(t, dj)
	h.deps.Flow = checkout.NewFlow(dj, h.deps.Checkout, testSite,
		testOrderRetry, slog.New(slog.DiscardHandler))
	for status, severity := range map[checkout.Status]string{
		checkout.StatusCanceled:           "unrecoverable",
		checkout.StatusCompleted:          "unrecoverable",
		checkout.StatusCompleteInProgress: "recoverable",
	} {
		s := checkout.NewSession("demostore", "shop.test",
			checkout.ProtocolUCP, fixtureCartID)
		s.Status, s.UpdatedAt = status, time.Now()

		out, ok := refusedResult(&call{op: opComplete},
			h.closedTo(t.Context(), s, "completed"))

		require.True(t, ok, status)
		assert.Equal(t, severity, out.failure.Messages[0].Severity, status)
	}
}

// What a failed line write left behind: a refusal nothing, and an answer
// that was lost, or is a not-found that does not say when, possibly the
// whole list.
func TestLinesNotSetSaysWhatIsLeft(t *testing.T) {
	assert.Same(t, errCheckoutCartGone,
		linesNotSet(django.ErrCartUnreachable))
	for left, errs := range map[string][]error{
		checkoutUnchanged: {
			&django.CartLineLimitError{Limit: 100, Detail: limitDetail},
			&django.APIError{Status: http.StatusTooManyRequests},
		},
		checkoutNotUpdated: {
			django.ErrUpstreamDown, errors.New("decode"),
			&django.APIError{Status: http.StatusNotFound},
		},
	} {
		for _, err := range errs {
			var te *mcptool.ToolError
			require.ErrorAs(t, linesNotSet(err), &te, "%v", err)
			assert.Contains(t, te.Hint, left, "%v", err)
		}
	}
}

// A full cart refuses a new product by what it is, with the store's limit
// and what to do, on /mcp and in the chat.
func TestAddToCartSaysACartIsFull(t *testing.T) {
	for _, s := range []surface{mcpSurface, chatSurface} {
		h := refusingDjango(t, s, http.StatusBadRequest,
			string(pickupFixture(t, "cart_line_limit.json")))
		_, _, err := h.addToCart(
			tenant.NewContext(t.Context(), cartTenant()), nil,
			AddToCartIn{CartID: fixtureCartID, ProductID: 7})
		assert.Equal(t, &mcptool.ToolError{Code: "cart_line_limit",
			Detail: limitDetail, Hint: limitRemedy}, err, s.label())
	}
}

// A result is spelled as its texts are, so a key keeps no more than was said.
func TestACheckoutResultIsNotEscapedForAPage(t *testing.T) {
	said := []ucp.Message{{Type: "error", Text: "<a&b>"}}
	for name, out := range map[string]CheckoutResult{
		"a checkout":        {checkout: &ucp.Checkout{Messages: said}},
		"an error response": {failure: &ucp.ErrorResponse{Messages: said}},
	} {
		raw, err := out.MarshalJSON()
		require.NoError(t, err)
		assert.Contains(t, string(raw), "<a&b>", name)
	}
}

// A keyed call's key keeps every refusal that is final for it, and is freed
// by one that asks for the same call again (docs/idempotency.md). A kept one
// tells the platform to send a new attempt with a new key, unless none can
// do better.
func TestWhichRefusalsAKeyKeeps(t *testing.T) {
	s := checkout.NewSession("demostore", "shop.test", checkout.ProtocolUCP,
		fixtureCartID)
	s.OrderUUID = "o"
	refusedChange := &django.APIError{Status: http.StatusConflict}
	for name, tc := range map[string]struct {
		err  error
		want next
	}{
		"the total changed":   {completeErr(s, django.ErrTotalChanged), attemptAnew},
		"not ready":           {completeErr(s, checkout.ErrNotReady), attemptAnew},
		"another method":      {errPaymentChanged, attemptAnew},
		"no method":           {errNoPaymentMethod, attemptAnew},
		"the store's own 409": {completeErr(s, refusedChange), attemptAnew},
		"no legal text": {completeErr(s,
			django.ErrLegalDocumentUnavailable), doNotRepeat},
		"a gone cart": {completeErr(s, checkout.ErrCartGone), doNotRepeat},
		"an order that can no longer be paid": {completeErr(s,
			checkout.ErrPaymentWindowClosed), doNotRepeat},
		"an order whose checkout was not saved": {completeErr(s,
			checkout.ErrSessionNotSaved), doNotRepeat},
		"an order whose checkout was not rendered": {unrenderedErr(s), sendAgain},
		"an order found beside a checkout":         {placedUnsavedErr("o"), sendAgain},
		"an unknown outcome": {completeErr(s,
			checkout.ErrOrderOutcomeUnknown), sendAgain},
		"no payment link": {completeErr(s,
			checkout.ErrPaymentSessionFailed), sendAgain},
		"a busy checkout": {errCheckoutBusy, sendAgain},
		"a changed one": {completeErr(s, checkout.ErrSessionChanged),
			sendAgain},
		"a running completion": {completeErr(s,
			checkout.ErrCompletionInProgress), sendAgain},
		"no checkout": {errCheckoutGone, sendAgain},
	} {
		t.Run(name, func(t *testing.T) {
			c := &call{op: opComplete}

			out, ok := refusedResult(c, tc.err)

			require.True(t, ok)
			assert.Equal(t, tc.want == sendAgain, out.again)
			said := out.failure.Messages[0].Text
			kept := strings.TrimSpace(checkout.RefusalKept)
			assert.Equal(t, tc.want == attemptAnew,
				strings.HasSuffix(said, "Read the checkout with "+
					"get_checkout first. "+kept), said)
			assert.Equal(t, tc.want == attemptAnew,
				strings.Contains(said, kept), said)
		})
	}
	for _, err := range []error{errCheckoutUnavailable,
		completeErr(s, &django.APIError{Status: http.StatusTooManyRequests}),
	} {
		_, ok := refusedResult(&call{op: opComplete}, err)
		assert.False(t, ok, "a protocol error frees the key: %v", err)
	}
}
