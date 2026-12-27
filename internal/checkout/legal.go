package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// ErrTermsNotShown marks a complete call on a session whose stored
// render linked no version of the store's terms of use and privacy
// policy it can send: none was read with it, or Django refused the
// versions it linked (django.ErrLegalDocumentChanged). It is ErrNotReady
// too; reading the checkout presents the texts in force and stores them.
var ErrTermsNotShown = fmt.Errorf(
	"%w: it has not shown the store's terms in force", ErrNotReady)

// ShownText is the version of a checkout legal text (one of
// django.CheckoutConsentSlugs) whose link a render of the checkout gave:
// the page's contentHashes entry for the checkout's language, as Django
// served it. ContentHash is empty when the store serves no text of the
// page in that language, so no order can accept it
// (django.ErrLegalDocumentUnavailable).
type ShownText struct {
	Slug        string `json:"slug"`
	ContentHash string `json:"contentHash,omitempty"`
}

// UnavailableLegal lists the linked pages without a version in the
// checkout's language. Present fills Legal in consent order only for
// open sessions without an order.
func (p *Pricing) UnavailableLegal() []string {
	var slugs []string
	for _, text := range p.Legal {
		if text.ContentHash == "" {
			slugs = append(slugs, text.Slug)
		}
	}
	return slugs
}

// UnavailableLegalContent tells the agent why to keep the checkout open.
func UnavailableLegalContent(slug string) string {
	name := slug
	switch slug {
	case django.ContentPageTerms:
		name = "terms of use"
	case django.ContentPagePrivacy:
		name = "privacy policy"
	}
	return "The store has not published its " + name + " in this " +
		"checkout's language, so no order can be placed until it does. " +
		"Do not complete or start another checkout: tell the buyer to contact the store."
}

// Present renders what a checkout shows: its Pricing, and while it is
// open the version of each legal text its terms and privacy links lead
// to. It records what the render publishes (Session.Show), which the
// caller stores: the order is placed with those versions (Flow.place).
//
// The versions are those the checkout linked first. A render of a
// session that holds none an order can accept (Shown.accepted) reads
// them from Django, never from a cache; a later render keeps them. No
// read moves what the order accepts, so one the buyer may never have
// been shown (an agent's background read) cannot make the order accept
// a text edited since the buyer was: Django refuses the versions linked
// first as changed, Flow.place drops them, and the next render reads,
// and the agent presents, the texts in force.
func Present(
	ctx context.Context, dj *django.Client, t *tenant.Tenant, s *Session,
) (*Pricing, error) {
	p, err := ComputePricing(ctx, dj, t, s)
	if err != nil {
		return nil, err
	}
	if s.Open() && p.Order == nil {
		if s.Shown.accepted() == nil {
			p.Legal = s.Shown.Legal
		} else if p.Legal, err = readLegal(ctx, dj, t); err != nil {
			return nil, err
		}
	}
	s.Show(p)
	return p, nil
}

// readLegal reads the version of each checkout legal text in force in the
// checkout's language, the pages at once (django.Client.ContentPages):
// the store's default, which every UCP and ACP checkout links its pages
// in and places its order in (Flow.place sends t.DefaultLocale). A page
// the store publishes no text of there, or does not publish at all, has
// no version; a page that is not read, or that Django does not serve as
// a checkout legal text (no contentHashes), is an error: the checkout
// cannot say what it links.
func readLegal(
	ctx context.Context, dj *django.Client, t *tenant.Tenant,
) ([]ShownText, error) {
	reads := dj.ContentPages(ctx, t.Domain, t.DefaultLocale,
		django.CheckoutConsentSlugs)
	texts := make([]ShownText, 0, len(django.CheckoutConsentSlugs))
	for i, slug := range django.CheckoutConsentSlugs {
		page, err := reads[i].Page, reads[i].Err
		switch {
		case errors.Is(err, django.ErrNotFound):
			texts = append(texts, ShownText{Slug: slug})
			continue
		case errors.Is(err, django.ErrForbidden),
			errors.Is(err, django.ErrUnauthorized):
			// The page is public, so this is the store's fault and not the
			// caller's: its kind goes no further, or a surface would answer
			// it as something the caller may not see.
			return nil, fmt.Errorf("checkout: legal page %s is refused: %s",
				slug, err.Error())
		case err != nil:
			return nil, fmt.Errorf("checkout: legal page %s: %w", slug, err)
		case page.ContentHashes == nil:
			return nil, fmt.Errorf(
				"checkout: legal page %s is served without its versions",
				slug)
		}
		texts = append(texts, ShownText{
			Slug: slug, ContentHash: page.ContentHashes[t.DefaultLocale]})
	}
	return texts, nil
}

// accepted reports whether an order can accept the legal texts s showed:
// the version of each checkout legal text, once, in Django's order. A
// session that showed none, or not exactly those texts, is
// ErrTermsNotShown; a text the store serves none of in the checkout's
// language is django.ErrLegalDocumentUnavailable, which no retry corrects.
func (sh *Shown) accepted() error {
	if sh == nil || !slices.EqualFunc(sh.Legal, django.CheckoutConsentSlugs,
		func(text ShownText, slug string) bool { return text.Slug == slug }) {
		return ErrTermsNotShown
	}
	for _, text := range sh.Legal {
		if text.ContentHash == "" {
			return fmt.Errorf(
				"%w: the store serves no text of %s in this checkout's "+
					"language", django.ErrLegalDocumentUnavailable, text.Slug)
		}
	}
	return nil
}

// documents is what the order sends of the legal texts s showed (accepted
// says whether Django can take them): a list, never null.
func (sh *Shown) documents() []django.LegalDocument {
	documents := []django.LegalDocument{}
	if sh == nil {
		return documents
	}
	for _, text := range sh.Legal {
		documents = append(documents, django.LegalDocument{
			Slug: text.Slug, ContentHash: text.ContentHash})
	}
	return documents
}
