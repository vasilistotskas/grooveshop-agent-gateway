package checkout

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// The Greek versions the legal page fixtures serve.
const (
	termsHash   = "87acd6709ce3df406d9024d6af16535f142500de4637e2613bd37caabf270aaa"
	privacyHash = "a8f1507101ea66e4d259140002fbf026a0d989531c01a50ca36594a2680ca647"
)

// legalDjango is quoteDjango, a priced checkout, that also serves each
// legal page by page(slug): a status and a body, "" for the recorded
// fixture. It counts the pages read.
func legalDjango(
	t *testing.T, page func(slug string) (int, string),
) (*django.Client, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	mux, _ := quoteMux(t, func(django.QuoteRequest) (int, string) {
		return http.StatusOK, quoteBody(`{"price":3.50,"waivedBy":null}`,
			`{"amount":2.00,"waived":false}`,
			`{"amount":18550,"currency":"EUR"}`)
	})
	mux.HandleFunc("GET /api/v1/content-page/{slug}",
		func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			assert.Equal(t, "el", r.Header.Get("X-Language"),
				"read in the checkout's language")
			slug := r.PathValue("slug")
			status, body := page(slug)
			if body == "" {
				raw, err := os.ReadFile(filepath.Join("..", "..", "testdata",
					"fixtures", "django", "content_page_"+slug+".json"))
				assert.NoError(t, err)
				body = string(raw)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
	return serveDjango(t, mux), &reads
}

// served answers each legal page with its recorded fixture.
func served(string) (int, string) { return http.StatusOK, "" }

// A render of an open checkout links the store's terms and privacy policy
// and records the version of each it links in the checkout's language,
// as served: the order accepts those. A later render keeps them without
// reading the pages, an edit since included: no read moves what the
// order accepts. Once they are dropped (Django refused them, Flow.place),
// the next render reads, and records, the texts in force.
func TestPresentRecordsTheLegalVersionsItLinksFirst(t *testing.T) {
	termsVersion := termsHash
	dj, reads := legalDjango(t, func(slug string) (int, string) {
		if slug != django.ContentPageTerms {
			return http.StatusOK, ""
		}
		return http.StatusOK, `{"slug":"terms","contentHashes":` +
			`{"el":"` + termsVersion + `","en":"` + privacyHash + `"}}`
	})
	s := readySession()

	p, err := Present(t.Context(), dj, pricingTenant(), s)

	require.NoError(t, err)
	want := []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
		{Slug: django.ContentPagePrivacy, ContentHash: privacyHash},
	}
	assert.Equal(t, want, p.Legal)
	require.NotNil(t, s.Shown)
	assert.Equal(t, want, s.Shown.Legal)
	assert.EqualValues(t, 2, reads.Load())

	stored := s.Shown
	termsVersion = strings.Repeat("ab", 32)
	p, err = Present(t.Context(), dj, pricingTenant(), s)
	require.NoError(t, err)
	assert.Equal(t, want, p.Legal, "the versions linked first")
	assert.Same(t, stored, s.Shown, "nothing new to store")
	assert.EqualValues(t, 2, reads.Load(), "no page read again")

	dropped := *s.Shown
	dropped.Legal = nil
	s.Shown = &dropped
	_, err = Present(t.Context(), dj, pricingTenant(), s)
	require.NoError(t, err)
	assert.Equal(t, []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsVersion},
		{Slug: django.ContentPagePrivacy, ContentHash: privacyHash},
	}, s.Shown.Legal, "the texts in force")
	assert.EqualValues(t, 4, reads.Load())
}

// Versions no order can accept, a text the store had none of in the
// checkout's language, are read again by the next render, which records
// the text once the store publishes it.
func TestPresentReadsAgainAVersionNoOrderAccepts(t *testing.T) {
	privacy := `{"slug":"privacy","contentHashes":{"en":"` + privacyHash + `"}}`
	dj, reads := legalDjango(t, func(slug string) (int, string) {
		if slug == django.ContentPagePrivacy {
			return http.StatusOK, privacy
		}
		return http.StatusOK, ""
	})
	s := readySession()

	p, err := Present(t.Context(), dj, pricingTenant(), s)
	require.NoError(t, err)
	assert.Equal(t, []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
		{Slug: django.ContentPagePrivacy},
	}, s.Shown.Legal)

	assert.Equal(t, []string{"privacy"}, p.UnavailableLegal())

	privacy = `{"slug":"privacy","contentHashes":{"el":"` + privacyHash + `"}}`
	p, err = Present(t.Context(), dj, pricingTenant(), s)
	require.NoError(t, err)
	assert.Equal(t, []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
		{Slug: django.ContentPagePrivacy, ContentHash: privacyHash},
	}, s.Shown.Legal)
	assert.Empty(t, p.UnavailableLegal())
	assert.EqualValues(t, 4, reads.Load())
}

// A checkout that is being placed links no versions to record: only an
// open checkout's render is what its order accepts.
func TestPresentReadsNoLegalPageOfACheckoutBeingPlaced(t *testing.T) {
	dj, reads := legalDjango(t, served)
	s := readySession()
	s.Status = StatusCompleteInProgress

	p, err := Present(t.Context(), dj, pricingTenant(), s)

	require.NoError(t, err)
	assert.Nil(t, p.Legal)
	assert.Empty(t, p.UnavailableLegal())
	assert.Nil(t, s.Shown)
	assert.Zero(t, reads.Load())
}

// A legal page the store publishes no text of in the checkout's language,
// or does not publish, has no version, which the checkout records as
// such. One Django does not serve, or serves without its versions, is an
// error: the checkout cannot say what it links, and is not shown.
func TestPresentReadsEachLegalPage(t *testing.T) {
	for name, tc := range map[string]struct {
		page func(slug string) (int, string)
		want []ShownText
		// fails checks the error of a render that fails.
		fails func(t *testing.T, err error)
	}{
		"no Greek privacy policy": {
			page: func(slug string) (int, string) {
				if slug == django.ContentPagePrivacy {
					return http.StatusOK, `{"slug":"privacy",` +
						`"contentHashes":{"en":"` + privacyHash + `"}}`
				}
				return http.StatusOK, ""
			},
			want: []ShownText{
				{Slug: django.ContentPageTerms, ContentHash: termsHash},
				{Slug: django.ContentPagePrivacy},
			},
		},
		"no terms page": {
			page: func(slug string) (int, string) {
				if slug == django.ContentPageTerms {
					return http.StatusNotFound,
						`{"detail":"Not found.","code":"not_found"}`
				}
				return http.StatusOK, ""
			},
			want: []ShownText{
				{Slug: django.ContentPageTerms},
				{Slug: django.ContentPagePrivacy, ContentHash: privacyHash},
			},
		},
		"a page without its versions": {
			page: func(slug string) (int, string) {
				return http.StatusOK,
					`{"slug":"` + slug + `","contentHashes":null}`
			},
			fails: func(t *testing.T, err error) {
				assert.EqualError(t, err,
					"checkout: legal page terms is served without its versions")
			},
		},
		"a page Django refuses": {
			page: func(string) (int, string) {
				return http.StatusForbidden, `{"detail":"No."}`
			},
			// The cart was read, and the page is nobody's to be refused.
			fails: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "legal page terms is refused")
				require.NotErrorIs(t, err, ErrCartGone)
				assert.NotErrorIs(t, err, django.ErrForbidden)
			},
		},
		"a page Django does not serve": {
			page: func(string) (int, string) {
				return http.StatusBadGateway, `{"detail":"down"}`
			},
			fails: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, django.ErrUpstreamDown)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dj, _ := legalDjango(t, tc.page)
			s := readySession()

			p, err := Present(t.Context(), dj, pricingTenant(), s)

			if tc.fails != nil {
				require.Error(t, err)
				tc.fails(t, err)
				assert.Nil(t, s.Shown, "nothing is shown")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.Legal)
			assert.Equal(t, tc.want, s.Shown.Legal)
		})
	}
}

// An order accepts the versions its checkout linked, or is not placed: a
// checkout that linked none (or Django refused them) is read first; one
// whose store has no text of a page in its language can take no order,
// which no retry corrects.
func TestAdmitTakesOnlyTheLegalTextsTheCheckoutLinked(t *testing.T) {
	total := django.ExpectedTotal{Amount: 18550, Currency: "EUR"}
	linked := []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
		{Slug: django.ContentPagePrivacy, ContentHash: privacyHash},
	}
	for name, tc := range map[string]struct {
		legal      []ShownText
		want       error
		notReady   bool
		notWrapped error
	}{
		"none linked": {nil, ErrTermsNotShown, true,
			django.ErrLegalDocumentUnavailable},
		"only the terms": {linked[:1], ErrTermsNotShown, true,
			django.ErrLegalDocumentUnavailable},
		"in another order": {[]ShownText{linked[1], linked[0]},
			ErrTermsNotShown, true, django.ErrLegalDocumentUnavailable},
		"no Greek privacy policy": {
			[]ShownText{linked[0], {Slug: django.ContentPagePrivacy}},
			django.ErrLegalDocumentUnavailable, false, ErrNotReady},
	} {
		t.Run(name, func(t *testing.T) {
			dj, _ := legalDjango(t, served)
			s := readySession()
			s.Buyer = completeBuyer()
			s.Fulfillment.City, s.Fulfillment.Zipcode = "Αθήνα", "10431"
			s.Fulfillment.Street = "Ερμού 12"
			s.Recompute()
			require.Equal(t, StatusReadyForComplete, s.Status)
			s.Shown = &Shown{Total: total, CartDigest: quoteDigest,
				Legal: tc.legal}

			err := (&Flow{dj: dj}).admit(t.Context(), pricingTenant(), s)

			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, tc.notReady, errors.Is(err, ErrNotReady),
				"read it, then complete")
			assert.NotErrorIs(t, err, tc.notWrapped)
		})
	}
}

// What an order sends of the texts a checkout linked is a list, never
// null: Django refuses a null as it refuses an incomplete list.
func TestShownDocumentsIsAList(t *testing.T) {
	var none *Shown
	assert.Equal(t, []django.LegalDocument{}, none.documents())
	assert.Equal(t, []django.LegalDocument{}, (&Shown{}).documents())
	assert.Equal(t, []django.LegalDocument{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
	}, (&Shown{Legal: []ShownText{
		{Slug: django.ContentPageTerms, ContentHash: termsHash},
	}}).documents())
}
