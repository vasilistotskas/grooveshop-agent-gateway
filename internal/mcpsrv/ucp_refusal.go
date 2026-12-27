package mcpsrv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// UCP answers a refusal with a result. Its MCP binding (Checkout, "Error
// Handling") tells two kinds of failure apart. A business outcome, "errors
// like unavailable merchandise" included, MUST be a result with the UCP
// envelope and messages. A protocol error is what keeps a request from
// being processed: authentication, rate limiting, unavailability.
//
// So each step of the checkout tools fails with an error that says why,
// and what comes of it is decided here, once for all five (refusalOf):
//
//   - a refused update, complete or cancel is answered with the checkout as
//     it is stored, the refusal first among its messages (withRefusal),
//     also when another call is at work on it (handlers.busy);
//   - every other refusal, and one whose checkout cannot be rendered, is
//     the spec's error response (refusedResult);
//   - a protocol error stays the tool error it is, with its wait. So does
//     what is refused before the platform is negotiated, whose capabilities
//     an answer declares: a call without its profile or its key.
//
// A complete shows an open checkout only beside a refusal its key keeps
// (refusedToPlace). Showing one stores the total it shows
// (checkout.Session.Shown), which the next order is placed at: a platform
// that lost the answer and sent a call whose key was free again would order
// at a total nobody saw.

// checkoutOp is what the opening steps and the refusals of a checkout tool
// depend on.
type checkoutOp struct {
	// keyed is the operation its idempotency key is scoped to; empty for one
	// that takes no key.
	keyed string
	// creates: a call that is refused leaves no checkout.
	creates bool
	// places: the call places an order, at the total last shown.
	places bool
}

var (
	opCreate   = checkoutOp{creates: true}
	opGet      = checkoutOp{}
	opUpdate   = checkoutOp{}
	opComplete = checkoutOp{keyed: checkout.OperationComplete, places: true}
	opCancel   = checkoutOp{keyed: checkout.OperationCancel}
)

// The severities of a refusal's messages (message_error.json).
const (
	severityRecoverable   = "recoverable"
	severityUnrecoverable = "unrecoverable"
)

// codeItemUnavailable is UCP's standard error for an item that cannot be
// purchased.
const codeItemUnavailable = "item_unavailable"

// refusal is why a call was refused, as UCP says it.
type refusal struct {
	// code is the messages' own when they share one, else CodeInvalid.
	code     string
	messages []ucp.Message
	next     next
}

// next is what a refusal leaves the platform to do. One that asks for the
// same call again frees the call's idempotency key; the key keeps the
// others, which are final for the call (docs/idempotency.md).
type next int

const (
	// attemptAnew: a new call, once what it was refused for is settled.
	attemptAnew next = iota
	// sendAgain: the same call, its key included.
	sendAgain
	// doNotRepeat: no call of the operation can do better.
	doNotRepeat
)

// refusalOf reads a failed call's error as a refusal, and reports false
// for one that is none: a protocol error, or an error written for no
// agent. shown are the lines of the checkout the answer shows, if any,
// which a message about a line points into.
func refusalOf(
	err error, shown []ucp.LineItem, severity string,
) (refusal, bool) {
	if e, ok := errors.AsType[*django.CartLinesRefusedError](err); ok {
		r := refusal{code: lineCode(e.Lines[0].Code)}
		for _, l := range e.Lines {
			m := ucp.Message{Type: "error", Code: lineCode(l.Code),
				Severity: severity, Path: linePath(l, shown),
				Text: checkout.RefusedLineText(l)}
			if m.Code != r.code {
				r.code = mcptool.CodeInvalid
			}
			r.messages = append(r.messages, m)
		}
		return r, true
	}
	te, ok := errors.AsType[*mcptool.ToolError](err)
	if !ok {
		return refusal{}, false
	}
	switch te.Code {
	case mcptool.CodeUnavailable, mcptool.CodeThrottled,
		mcptool.CodeUnauthorized:
		return refusal{}, false
	}
	m := ucp.Message{Type: "error", Code: te.Code, Severity: severity,
		Text: refusalText(te)}
	switch te.Code {
	case django.CodeCartLineLimit:
		m.Path = ucp.PathLineItems
	case django.CodeLegalDocumentUnavailable, mcptool.CodeCheckoutClosed:
		// The store's to correct, or closed for good: nothing the platform
		// sends changes it. The text says what to do instead.
		m.Severity = severityUnrecoverable
	}
	return refusal{code: te.Code, messages: []ucp.Message{m},
		next: nextAfter(m, err)}, true
}

// nextAfter is what a refusal of one message leaves to do. The same call is
// sent again when another call was in its way, or when its order is placed,
// or may be, and there is more to say of it: its outcome, its payment link,
// the checkout. The exception is the order whose checkout was never saved
// (errOrderUnsettled). A checkout that is not held is no reason to keep a
// record either: the answer cannot change, and any caller can name an id.
func nextAfter(m ucp.Message, err error) next {
	switch {
	case errors.Is(err, errOrderUnsettled):
		return doNotRepeat
	case errors.Is(err, errCheckoutGone),
		// Another call was in the way. A bare conflict is the store's own
		// refusal of what was asked (upstreamErr).
		errors.Is(err, errCheckoutBusy),
		errors.Is(err, errCheckoutChanged),
		errors.Is(err, errCompletionInFlight):
		return sendAgain
	case m.Severity == severityUnrecoverable:
		return doNotRepeat
	}
	switch m.Code {
	case mcptool.CodeOrderPlaced, mcptool.CodeOrderOutcomeUnknown,
		mcptool.CodePaymentLinkFailed:
		return sendAgain
	}
	return attemptAnew
}

// say adds a sentence to the refusal's last message.
func (r refusal) say(sentence string) {
	last := &r.messages[len(r.messages)-1]
	last.Text = text.Sentence(last.Text) + " " + sentence
}

// noteKept says of a refusal the call's key keeps that a new attempt takes a
// new key.
func (r refusal) noteKept(c *call) {
	if c.op.keyed != "" && r.next == attemptAnew {
		r.say(strings.TrimSpace(checkout.RefusalKept))
	}
}

// lineCode is UCP's code for a line the store refused: its standard error
// where it has one, which platforms answer with an experience of its own,
// else the store's code.
func lineCode(code string) string {
	switch code {
	case django.CodeInsufficientStock:
		return mcptool.CodeOutOfStock
	case django.CodeProductUnavailable, django.CodeProductDoesNotExist:
		return codeItemUnavailable
	}
	return code
}

// linePath points at the refused product's line in the checkout shown, or
// at the list when the checkout does not hold the product: a path is into
// the response, never into the request.
func linePath(l django.RefusedLine, shown []ucp.LineItem) string {
	id := strconv.FormatInt(l.Product, 10)
	at := slices.IndexFunc(shown, func(item ucp.LineItem) bool {
		return item.Item.ID == id
	})
	if at < 0 {
		return ucp.PathLineItems
	}
	return fmt.Sprintf("%s[%d]", ucp.PathLineItems, at)
}

// refusalText is a ToolError as one text: the store's explanation, what to
// do, and how long to wait first.
func refusalText(te *mcptool.ToolError) string {
	said := te.Hint
	if te.Detail != "" {
		said = text.Sentence(te.Detail) + " " + said
	}
	if te.RetryAfter > 0 {
		said = fmt.Sprintf("%s Wait %d seconds first", text.Sentence(said),
			te.RetryAfter)
	}
	return said
}

// refusedResult answers a refusal that shows no checkout: the spec's error
// response. Its messages are recoverable while a checkout is stored that
// the platform can go on with, and unrecoverable when there is none to act
// on ("retry with new resource or inputs") or it is closed (refusalOf).
func refusedResult(c *call, err error) (CheckoutResult, bool) {
	severity := severityRecoverable
	if c.op.creates || errors.Is(err, errCheckoutGone) ||
		errors.Is(err, errCheckoutCartGone) || errors.Is(err, errIDRequired) {
		severity = severityUnrecoverable
	}
	r, ok := refusalOf(err, nil, severity)
	if !ok {
		return CheckoutResult{}, false
	}
	if c.op.places && r.next == attemptAnew {
		r.say("Read the checkout with get_checkout first.")
	}
	r.noteKept(c)
	return CheckoutResult{refusedAs: r.code, again: r.next == sendAgain,
		failure: ucp.Refused(
			c.neg.Declaration(ucp.CapabilityCheckout), r.messages)}, true
}

// refusedToPlace answers a complete that placed no order, for its checkout
// now, which is open: with the checkout, or the error response when that cannot
// be rendered. The key keeps the answer first, and only then does the checkout
// store the total it shows, which the next order is placed at: whatever fails
// before, a call that runs, the same or a new one, is judged at the total last
// shown. An answer the key does not keep is not given, and shows nothing.
func (h *handlers) refusedToPlace(
	ctx context.Context, c *call, now *checkout.Session, err error,
) (*mcp.CallToolResult, CheckoutResult, error) {
	plain, ok := refusedResult(c, err)
	if !ok || plain.again {
		return nil, CheckoutResult{}, err
	}
	res, out := (*mcp.CallToolResult)(nil), plain
	stored := now.Shown
	payload, renderErr := h.deps.UCP.BuildCheckout(ctx, c.t, now,
		c.neg.Declaration(ucp.CapabilityCheckout))
	if renderErr == nil {
		res, out = refusalIn(c, now, payload, err)
	}
	kept := h.keep(ctx, c, res, out)
	if errors.Is(kept, checkout.ErrNotKept) {
		return nil, CheckoutResult{}, errNotKept
	}
	c.settled = true
	if kept != nil {
		return nil, CheckoutResult{}, errRefusalUnsettled
	}
	if renderErr == nil && now.Shown != stored {
		if err := h.deps.Checkout.StoreShown(
			ctx, ucpCaller(ctx), now); err != nil {
			h.deps.Log.WarnContext(ctx, "checkout: shown total not stored",
				slog.String("session", now.ID),
				slog.String("error", err.Error()))
		}
	}
	return res, out, nil
}

// errRefusalUnsettled answers a complete that placed no order and does not know
// what its key keeps: the write's reply was lost, or the call outlived its claim
// and the same call, sent again, has the key.
var errRefusalUnsettled = &mcptool.ToolError{Code: mcptool.CodeUnavailable,
	RetryAfter: mcptool.UnavailableRetryAfter,
	Hint: "this call placed no order, and the store's checkout records did " +
		"not confirm why. Send the same complete_checkout call again " +
		"shortly, with the same meta.idempotency-key: its answer is the " +
		"one that counts"}

// errNotKept answers a complete that placed no order and whose refusal there is
// no room to keep (checkout.ErrNotKept). It names no wait: only another refusal
// would need the room, and the checkout ends long before that is back.
var errNotKept = &mcptool.ToolError{Code: mcptool.CodeThrottled,
	Hint: "no order was placed, and too many completes were refused to show " +
		"the checkout beside this answer. There is no need to wait: read it " +
		"with get_checkout, settle what it says, then send the complete again"}

// withRefusal answers a refused update, complete or cancel with the checkout
// as it is stored: the refusal first among its messages, and an open one
// incomplete, which has a platform read them. A checkout that cannot be
// rendered gives err back, for refusedResult.
func (h *handlers) withRefusal(
	ctx context.Context, c *call, s *checkout.Session, err error,
) (*mcp.CallToolResult, CheckoutResult, error) {
	var zero CheckoutResult
	if _, ok := refusalOf(err, nil, severityRecoverable); !ok {
		return nil, zero, err
	}
	_, out, renderErr := h.checkoutResult(ctx, c.t, s, c.neg)
	if renderErr != nil {
		return nil, zero, err
	}
	res, out := refusalIn(c, s, out.checkout, err)
	return res, out, nil
}

// refusalIn is err, a refusal, as the checkout rendered for it says it.
func refusalIn(
	c *call, s *checkout.Session, payload *ucp.Checkout, err error,
) (*mcp.CallToolResult, CheckoutResult) {
	out := CheckoutResult{checkout: payload}
	r, _ := refusalOf(err, payload.LineItems, severityRecoverable)
	if errors.As(err, new(*django.CartLinesRefusedError)) {
		// Where a ToolError's hint says it (linesNotSet): at the end.
		r.messages[len(r.messages)-1].Text += " " + checkoutUnchanged
	}
	r.noteKept(c)
	out.refusedAs, out.again = r.code, r.next == sendAgain
	out.checkout.Messages = append(
		slices.Clone(r.messages), out.checkout.Messages...)
	if s.Open() {
		out.checkout.Status = string(checkout.StatusIncomplete)
	}
	texts := make([]string, 0, len(r.messages))
	for _, m := range r.messages {
		texts = append(texts, m.Text)
	}
	return textResult("%s", strings.Join(texts, " ")), out
}
