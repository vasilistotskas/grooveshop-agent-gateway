//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// The Greek versions the legal page fixtures serve.
const (
	fixtureTermsHash   = "87acd6709ce3df406d9024d6af16535f142500de4637e2613bd37caabf270aaa"
	fixturePrivacyHash = "a8f1507101ea66e4d259140002fbf026a0d989531c01a50ca36594a2680ca647"
)

// legalDocumentsOf is the legalDocuments an order carries for the version
// of the terms given and the fixture's privacy policy, as the fake
// decodes the body.
func legalDocumentsOf(terms string) []any {
	return []any{
		map[string]any{"slug": "terms", "contentHash": terms},
		map[string]any{"slug": "privacy", "contentHash": fixturePrivacyHash},
	}
}

// An order accepts the versions of the terms and privacy policy its
// checkout linked. One whose terms the store edited since is refused by
// Django and places nothing; the checkout stays ready, but no complete
// sends those versions again: it is refused until a read links, and
// stores, the texts in force, and the order then accepts those.
func TestAnOrderAcceptsTheLegalTextsItsCheckoutLinked(t *testing.T) {
	stack := startUCPGateway(t)
	for _, surface := range completionSurfaces(t, stack) {
		t.Run(surface.name, func(t *testing.T) {
			ctx := t.Context()
			id := surface.ready(t)

			assert.Equal(t, "completed",
				surface.complete(ctx, id, uuid.NewString(), nil))
			assert.Equal(t,
				legalDocumentsOf(fixtureTermsHash),
				stack.faults.legalSent.Load(),
				"the versions the checkout's read linked")

			id = surface.ready(t)
			placed := stack.faults.ordersPlaced.Load()
			stack.faults.termsEdited.Store(true)
			defer stack.faults.termsEdited.Store(false)

			refused := surface.answer(ctx, id, uuid.NewString(), nil)
			assert.Equal(t, placed, stack.faults.ordersPlaced.Load(),
				"no order accepts a text the buyer was not linked")
			assert.Empty(t, refused.status, "no order is placed")
			switch surface.name {
			case "ucp":
				assert.Contains(t, refused.refusal, "legal_document_changed")
				assert.Contains(t, refused.refusal,
					"present its terms_of_service and privacy_policy links")
			case "acp":
				assert.Equal(t, "400 legal_document_changed", refused.refusal)
			}

			// ACP's refusal shows no session: completed again before a
			// read, the versions Django refused are not sent again. UCP's
			// links the texts in force itself.
			if surface.name == "acp" {
				sent := stack.faults.orderCreates.Load()
				again := surface.answer(ctx, id, uuid.NewString(), nil)
				assert.Equal(t, sent, stack.faults.orderCreates.Load(),
					"nothing is sent before the texts are linked again")
				assert.Equal(t, "400 missing", again.refusal)
			}

			read := surface.read(ctx, id)
			assert.Contains(t,
				[]string{"ready_for_complete", "ready_for_payment"},
				read.status, "the checkout is ready again")
			assert.Equal(t, "completed",
				surface.complete(ctx, id, uuid.NewString(), nil))
			assert.Equal(t,
				legalDocumentsOf(editedTermsHash),
				stack.faults.legalSent.Load(),
				"the versions linked since")
		})
	}
}

// A UCP refusal for edited terms links the texts in force, and stores them. The
// same call is refused again; a new one, with no read between, places the order
// under them.
func TestAUCPRefusalLinksTheTextsInForce(t *testing.T) {
	stack := startUCPGateway(t)
	surface := surfacesByName(t, stack)["ucp"]
	ctx := t.Context()
	id, key := surface.ready(t), uuid.NewString()
	setFault(t, &stack.faults.termsEdited)
	refused := surface.answer(ctx, id, key, nil)
	require.Contains(t, refused.refusal, "legal_document_changed")
	require.NotEmpty(t, refused.products)

	assert.Equal(t, refused, surface.answer(ctx, id, key, nil))
	assert.Equal(t, "completed",
		surface.complete(ctx, id, uuid.NewString(), nil))
	assert.Equal(t, legalDocumentsOf(editedTermsHash),
		stack.faults.legalSent.Load())
}

// A read after the store edited its terms, which the buyer may never
// have been shown (an agent's background read), does not move the
// versions the order accepts: it sends those the checkout linked first,
// Django refuses them as changed, and nothing is placed. The read after
// that refusal links, and stores, the texts in force, and the order
// accepts those.
func TestAReadAfterAnEditKeepsTheVersionsTheCheckoutLinkedFirst(t *testing.T) {
	stack := startUCPGateway(t)
	for _, surface := range completionSurfaces(t, stack) {
		t.Run(surface.name, func(t *testing.T) {
			ctx := t.Context()
			id := surface.ready(t)
			stack.faults.termsEdited.Store(true)
			defer stack.faults.termsEdited.Store(false)

			read := surface.read(ctx, id)
			require.Contains(t,
				[]string{"ready_for_complete", "ready_for_payment"},
				read.status)
			placed := stack.faults.ordersPlaced.Load()
			refused := surface.answer(ctx, id, uuid.NewString(), nil)
			assert.Empty(t, refused.status, "no order is placed")
			switch surface.name {
			case "ucp":
				assert.Contains(t, refused.refusal, "legal_document_changed")
			case "acp":
				assert.Equal(t, "400 legal_document_changed", refused.refusal)
			}
			assert.Equal(t,
				legalDocumentsOf(fixtureTermsHash),
				stack.faults.legalSent.Load(),
				"the versions the checkout linked first")
			assert.Equal(t, placed, stack.faults.ordersPlaced.Load())

			surface.read(ctx, id)
			assert.Equal(t, "completed",
				surface.complete(ctx, id, uuid.NewString(), nil))
			assert.Equal(t,
				legalDocumentsOf(editedTermsHash),
				stack.faults.legalSent.Load(),
				"the versions the read after the refusal linked")
		})
	}
}

// A store with no text of a legal page in the checkout's language can take
// no order: a checkout whose read found none sends no order, and one that
// Django refuses for it (the text gone since the read) places none. Both
// say so as the store's fault, which no retry corrects.
func TestALegalTextTheStoreHasNoneOfPlacesNoOrder(t *testing.T) {
	stack := startUCPGateway(t)
	for _, surface := range completionSurfaces(t, stack) {
		t.Run(surface.name, func(t *testing.T) {
			ctx := t.Context()
			placed := stack.faults.ordersPlaced.Load()
			unavailable := func(answer surfaceAnswer) {
				t.Helper()
				assert.Empty(t, answer.status)
				switch surface.name {
				case "ucp":
					assert.Contains(t, answer.refusal,
						"legal_document_unavailable")
					assert.Contains(t, answer.refusal,
						"Do not complete again")
					assert.NotEmpty(t, answer.products, "in the checkout")
				case "acp":
					assert.Equal(t, "400 legal_document_unavailable",
						answer.refusal)
				}
			}

			id := surface.ready(t)
			// As after a version change, the next read takes fresh texts.
			stack.become(t, id, func(s *checkout.Session) {
				s.Shown.Legal = nil
			})
			stack.faults.privacyUntranslated.Store(true)
			want := map[string]string{
				"ucp": "incomplete", "acp": "not_ready_for_payment",
			}
			require.Equal(t, want[surface.name], surface.read(ctx, id).status)
			sent := stack.faults.orderCreates.Load()
			unavailable(surface.answer(ctx, id, uuid.NewString(), nil))
			assert.Equal(t, sent, stack.faults.orderCreates.Load(),
				"an order the store cannot take is not sent")
			stack.faults.privacyUntranslated.Store(false)

			stack.faults.privacyWithdrawn.Store(true)
			defer stack.faults.privacyWithdrawn.Store(false)
			id = surface.ready(t)
			unavailable(surface.answer(ctx, id, uuid.NewString(), nil))
			assert.Equal(t, placed, stack.faults.ordersPlaced.Load())
		})
	}
}

// Django's refusal of the legal texts a completion sent places nothing,
// and the session is stored ready without them: the next render links,
// and stores, the texts in force.
func TestARefusedLegalTextIsDroppedFromTheSession(t *testing.T) {
	for name, fault := range map[string]func(f flowStack){
		"changed":     func(f flowStack) { f.faults.termsEdited.Store(true) },
		"unavailable": func(f flowStack) { f.faults.privacyWithdrawn.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := startFlow(t, 5*time.Second)
			s := f.readySession(t)
			fault(f)

			placement, err := f.flow.Complete(t.Context(), f.tenant, s)

			require.ErrorIs(t, err, django.ErrConflict)
			assert.Equal(t, checkout.NothingPlaced, placement)
			stored := f.stored(t, s)
			assert.Equal(t, checkout.StatusReadyForComplete, stored.Status)
			assert.Empty(t, stored.Shown.Legal)
			assert.Equal(t, fixtureShownTotal, stored.Shown.Total,
				"the total it showed stays")
			assert.EqualValues(t, 1, f.faults.orderCreates.Load())
		})
	}
}
