package django

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

func TestDecodeBuilderDocuments(t *testing.T) {
	page := decodeFixture[Page[BuilderDocumentSummary]](t, "builder_documents.json")
	assert.Equal(t, int64(2), page.Count)
	require.Len(t, page.Results, 2)
	assert.Equal(t, "page:about", page.Results[0].Key)
	assert.Equal(t, int64(7), page.Results[0].DraftRevision)
	require.NotNil(t, page.Results[0].UpdatedBy)
	assert.Equal(t, "Alice Owner", page.Results[0].UpdatedBy.Name)
	require.NotNil(t, page.Results[0].PublishedVersion)
	assert.Equal(t, int64(3), *page.Results[0].PublishedVersion)
	assert.True(t, page.Results[0].HasUnpublishedChanges)
	assert.Nil(t, page.Results[1].UpdatedBy)
}

func TestDecodeBuilderDocument(t *testing.T) {
	doc := decodeFixture[BuilderDocumentDetail](t, "builder_document.json")
	assert.Equal(t, "page:about", doc.Key)
	assert.Equal(t, int64(7), doc.DraftRevision)
	assert.Equal(t, "abc123", doc.DraftCatalogueHash)
	assert.NotEmpty(t, doc.Draft)
	assert.NotEmpty(t, doc.I18n)
}

func TestDecodeBuilderVersions(t *testing.T) {
	page := decodeFixture[Page[BuilderVersion]](t, "builder_versions.json")
	require.Len(t, page.Results, 2)
	assert.Equal(t, int64(4), page.Results[0].Number)
	require.NotNil(t, page.Results[0].Agent)
	assert.Equal(t, "Claude", *page.Results[0].Agent)
	assert.Nil(t, page.Results[1].Agent)
}

func TestDecodeBuilderCatalogue(t *testing.T) {
	cat := decodeFixture[BuilderCatalogue](t, "builder_catalogue.json")
	assert.NotEmpty(t, cat.Catalogue.Hash)
	assert.Len(t, cat.Catalogue.Blocks, 5)
	assert.NotEmpty(t, cat.Catalogue.DocumentKinds)
	assert.Contains(t, cat.Catalogue.Templates, "home")
	assert.Equal(t, 40, cat.Limits.MaxSectionsPerDocument)
	assert.Equal(t, 30, cat.Limits.MaxBlocksPerNode)
	assert.Equal(t, 4, cat.Limits.MaxDepth)
	assert.Equal(t, 524288, cat.Limits.MaxDocumentBytes)
	assert.Equal(t, "el", cat.Languages.Base)
	assert.Equal(t, []string{"en"}, cat.Languages.Overlays)
	assert.Equal(t, []string{"el", "en"}, cat.Languages.Served)
}

func TestDecodeBuilderPublishCheck(t *testing.T) {
	res := decodeFixture[BuilderPublishCheckResult](t, "builder_publish_check.json")
	assert.False(t, res.Ok)
	assert.Equal(t, []string{"page:about"}, res.Changed)
	require.Len(t, res.Problems, 1)
	require.NotNil(t, res.Problems[0].Document)
	assert.Equal(t, "page:about", *res.Problems[0].Document)
	assert.Equal(t, "reference_not_found", res.Problems[0].Code)
}

func TestDecodeBuilderLinkSearch(t *testing.T) {
	res := decodeFixture[BuilderLinkSearchResult](t, "builder_link_search.json")
	require.Len(t, res.Results, 2)
	assert.Equal(t, "product", res.Results[0].Kind)
	assert.Equal(t, "42", string(res.Results[0].ID))
	require.NotNil(t, res.Results[0].Label)
	assert.Equal(t, "Blue Mug", *res.Results[0].Label)
	assert.Equal(t, "page", res.Results[1].Kind)
	assert.Equal(t, `"about"`, string(res.Results[1].ID))
	assert.Equal(t, "page", res.Results[1].Source)
}

func TestDecodeBuilderMedia(t *testing.T) {
	page := decodeFixture[Page[BuilderMediaAsset]](t, "builder_media.json")
	require.Len(t, page.Results, 1)
	a := page.Results[0]
	assert.Equal(t, int64(15), a.ID)
	assert.Equal(t, 1600, a.Width)
	assert.Equal(t, 900, a.Height)
	assert.Equal(t, "Hero image", a.Alt["en"])
}

func TestDecodeBuilderPreviewLink(t *testing.T) {
	created := decodeFixture[BuilderPreviewLinkCreated](t, "builder_preview_link.json")
	assert.Equal(t, int64(9), created.ID)
	assert.Equal(t, "prev-tok", created.Token)
	assert.Equal(t, "2026-11-28T11:15:00Z", created.ExpiresAt)
}

func TestBuilderTypedErrors(t *testing.T) {
	t.Run("revision_conflict", func(t *testing.T) {
		body := fixture(t, "builder_revision_conflict.json")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, `"7"`, r.Header.Get("If-Match"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		c := New(srv.URL+"/api/v1", "api.example.test", "secret",
			2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())
		_, err := c.SaveBuilderDraft(t.Context(), "shop.example.test", "el",
			Bearer("tok"), "page:about", 7, BuilderDraftWrite{Draft: json.RawMessage(`{}`)})

		require.ErrorIs(t, err, ErrConflict)
		conflict, ok := errors.AsType[*BuilderRevisionConflict](err)
		require.True(t, ok)
		assert.Equal(t, int64(9), conflict.CurrentRevision)
		require.NotNil(t, conflict.UpdatedBy)
		assert.Equal(t, "Bob Admin", conflict.UpdatedBy.Name)
		assert.Equal(t, "2026-11-28T10:20:00Z", conflict.UpdatedAt)
	})

	t.Run("invalid_document", func(t *testing.T) {
		body := fixture(t, "builder_document_invalid.json")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		c := New(srv.URL+"/api/v1", "api.example.test", "secret",
			2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())
		_, err := c.SaveBuilderDraft(t.Context(), "shop.example.test", "el",
			Bearer("tok"), "page:about", 7, BuilderDraftWrite{Draft: json.RawMessage(`{}`)})

		require.ErrorIs(t, err, ErrValidation)
		inv, ok := errors.AsType[*BuilderDocumentInvalid](err)
		require.True(t, ok)
		require.Len(t, inv.Problems, 1)
		assert.Equal(t, "/sections/hero_1/settings/heading", inv.Problems[0].Path)
		assert.Equal(t, "invalid_settings", inv.Problems[0].Code)
	})

	t.Run("agent_cannot_publish", func(t *testing.T) {
		body := fixture(t, "builder_agent_cannot_publish.json")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		c := New(srv.URL+"/api/v1", "api.example.test", "secret",
			2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())
		_, err := c.SaveBuilderDraft(t.Context(), "shop.example.test", "el",
			Bearer("tok"), "page:about", 7, BuilderDraftWrite{Draft: json.RawMessage(`{}`)})

		require.ErrorIs(t, err, ErrForbidden)
		apiErr, ok := errors.AsType[*APIError](err)
		require.True(t, ok)
		assert.Equal(t, CodeAgentCannotPublish, apiErr.Code)
	})
}

func TestDecodeBuilderStaffSession(t *testing.T) {
	s := decodeFixture[BuilderStaffSession](t, "builder_staff_session.json")
	assert.Equal(t, int64(12), s.Staff.ID)
	assert.Equal(t, "owner", s.Staff.Role)
}

func TestDecodeBuilderBrandGuide(t *testing.T) {
	g := decodeFixture[BuilderBrandGuide](t, "builder_brand_guide.json")
	assert.Equal(t, int64(3), g.Revision)
	assert.Equal(t, "formal", g.FormOfAddress)
	assert.Equal(t, []string{"Acme", "AeroBlend"}, g.NeverTranslate)
	assert.Equal(t, []string{"el", "en"}, g.ServedLanguages)
	require.Contains(t, g.Languages, "el")
	assert.Equal(t, "Κατάστημα χειροποίητων κεραμικών από την Αθήνα.", g.Languages["el"].About)
	assert.Equal(t, "Ζεστό, ξεκάθαρο και φιλόξενο χωρίς υπερβολές.", g.Languages["el"].Tone)
	assert.Equal(t, "Κλισέ πωλήσεων και θαυμαστικά σε κάθε πρόταση.", g.Languages["el"].Avoid)
	assert.Equal(t, []string{
		"Χειροποίητα κεραμικά φτιαγμένα για το καθημερινό τραπέζι.",
		"Αποστολή σε όλη την Ελλάδα σε 2–3 εργάσιμες.",
	}, g.Languages["el"].Examples)
	require.Contains(t, g.Languages, "en")
	assert.Equal(t, "Handmade ceramics studio based in Athens.", g.Languages["en"].About)
}

// A builder call carries the credential in the scheme it was given: an
// editor's session as StaffBearer, an AI app's token as Bearer.
func TestBuilderCallsSendTheCredentialsScheme(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(t, "builder_staff_session.json"))
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL+"/api/v1", "api.example.test", "secret",
		2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())

	_, err := c.BuilderStaffSession(t.Context(), "shop.example.test", "el",
		StaffBearer("sess-1"))
	require.NoError(t, err)
	_, err = c.BuilderStaffSession(t.Context(), "shop.example.test", "el",
		Bearer("app-1"))
	require.NoError(t, err)

	assert.Equal(t, []string{"StaffBearer sess-1", "Bearer app-1"}, got)
}
