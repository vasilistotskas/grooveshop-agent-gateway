package checkout

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// DiscountRejection is one discount code the store refused, in the ACP
// discount-extension vocabulary (Reason is always a spec enum value).
type DiscountRejection struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// Spec vocabulary for rejected discount codes (ACP discount extension,
// schema.discount.json 2026-01-27).
const (
	DiscountCodeInvalid               = django.ReasonCouponInvalid
	DiscountCodeCombinationDisallowed = "discount_code_combination_disallowed"
)

// specDiscountReasons is the discount_error_codes enum. Reasons outside it
// (Django also emits discount_code_not_started) must be mapped before they
// reach a response, or schema validation on the platform side breaks.
var specDiscountReasons = map[string]bool{
	"discount_code_expired":                true,
	"discount_code_invalid":                true,
	"discount_code_already_applied":        true,
	"discount_code_combination_disallowed": true,
	"discount_code_minimum_not_met":        true,
	"discount_code_user_not_logged_in":     true,
	"discount_code_user_ineligible":        true,
	"discount_code_usage_limit_reached":    true,
}

// mapDiscountReason folds Django rejection reasons onto the spec enum.
// discount_code_not_started has no spec equivalent — a not-yet-active code
// is unusable today, so it reports as invalid while the human-readable
// message keeps the precise explanation.
func mapDiscountReason(reason string) string {
	if specDiscountReasons[reason] {
		return reason
	}
	return DiscountCodeInvalid
}

// Rejections are the discount codes a checkout reports refused: those of
// the last submission, then the codes attached to the cart that Django
// refuses now (Pricing.RefusedCoupons) and the submission did not name.
func Rejections(s *Session, p *Pricing) []DiscountRejection {
	out := slices.Clone(s.RejectedDiscounts)
	for _, refused := range p.RefusedCoupons {
		if !slices.ContainsFunc(out, func(r DiscountRejection) bool {
			return r.Code == refused.Code
		}) {
			out = append(out, refused)
		}
	}
	return out
}

// maxDiscountCodes is how many codes a submission may list. The store applies
// one, and every other is listed as refused in each answer.
const maxDiscountCodes = 10

// CheckDiscountCodes refuses a list with more codes than a submission may
// hold (a *django.OverlongError), before anything is written for it.
func CheckDiscountCodes(codes []string) error {
	if len(codes) <= maxDiscountCodes {
		return nil
	}
	return &django.OverlongError{Parts: []django.Overlong{{
		Field: "codes", Max: maxDiscountCodes, Entries: true,
	}}}
}

// heldCodes are the codes as the session keeps and echoes them: without the
// white space around them, and one longer than any coupon's one character
// past that length, so it is still a code no coupon has.
func heldCodes(codes []string) []string {
	held := make([]string, 0, len(codes))
	for _, code := range codes {
		held = append(held, text.Runes(
			strings.TrimSpace(code), django.MaxCouponLength()+1))
	}
	return held
}

// WithDiscountCodes is s as a submitted code list leaves it, as far as the
// gateway decides (submitDiscounts): what the store says of the first code is
// not in it. s is not changed.
func WithDiscountCodes(
	s *Session, t *tenant.Tenant, codes []string,
) *Session {
	next := *s
	next.submitDiscounts(codes, t.Features.Promotions)
	return &next
}

// submitDiscounts replaces the codes and the rejections the session holds by
// those of a submission: every code of a store with promotions off, else every
// one after the first.
func (s *Session) submitDiscounts(codes []string, promotions bool) {
	s.DiscountCodes = heldCodes(codes)
	s.RejectedDiscounts = nil
	for i, code := range s.DiscountCodes {
		switch {
		case !promotions:
			s.RejectedDiscounts = append(s.RejectedDiscounts, DiscountRejection{
				Code:    code,
				Reason:  DiscountCodeInvalid,
				Message: "This store is not accepting discount codes.",
			})
		case i > 0:
			s.RejectedDiscounts = append(s.RejectedDiscounts, DiscountRejection{
				Code:   code,
				Reason: DiscountCodeCombinationDisallowed,
				Message: "Only one discount code can be applied per order; " +
					"the first code was used.",
			})
		}
	}
}

// ApplyDiscountCodes reconciles the cart's coupon with a submitted code
// list (replace semantics: the submission supersedes whatever was applied
// before; an empty list clears). The store applies ONE coupon per cart, so
// the first code is applied and every extra code is rejected as
// discount_code_combination_disallowed without touching the cart.
//
// A refused code is recorded on the session — it is not a request failure;
// the renderers surface it in discounts.rejected. Only upstream/transport
// failures return an error.
//
// Gift cards are deliberately out of scope here: they are a payment
// instrument, not a discount (the ACP discount extension does not model
// them), and stay off the gateway's agentic surfaces.
func ApplyDiscountCodes(
	ctx context.Context, dj *django.Client, t *tenant.Tenant,
	s *Session, codes []string,
) error {
	s.submitDiscounts(codes, t.Features.Promotions)
	codes = s.DiscountCodes

	// A store with promotions off takes no code. Django refuses one too,
	// but with the plan flag off its coupon routes answer 404, which
	// would fail the whole request: refuse every code here instead, as
	// invalid. Replace semantics still hold, so clear whatever coupon the
	// cart kept from before, best effort as on a refusal below: it gives
	// no discount while promotions are off, but would come back with
	// them.
	if !t.Features.Promotions {
		_, _ = dj.RemoveCoupon(ctx, t.Domain, t.DefaultLocale, s.CartID)
		return nil
	}

	if len(codes) == 0 {
		_, err := dj.RemoveCoupon(ctx, t.Domain, t.DefaultLocale, s.CartID)
		return err
	}

	first := codes[0]
	_, err := dj.ApplyCoupon(ctx, t.Domain, t.DefaultLocale, s.CartID, first)
	if rejected, ok := errors.AsType[*django.CouponRejectedError](err); ok {
		s.RejectedDiscounts = append([]DiscountRejection{{
			Code:    first,
			Reason:  mapDiscountReason(rejected.Reason),
			Message: rejected.Detail,
		}}, s.RejectedDiscounts...)
		// Enforce replace semantics even on refusal: an unknown code is
		// rejected before Django detaches the previous coupon, so clear
		// it explicitly (best effort — the next render reflects reality).
		_, _ = dj.RemoveCoupon(ctx, t.Domain, t.DefaultLocale, s.CartID)
		return nil
	}
	return err
}
