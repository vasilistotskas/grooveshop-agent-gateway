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
	assert.Len(t, cat.Catalogue.Blocks, 9)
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

// What the blocks name, and the icons, come with the blocks.
func TestDecodeBuilderCatalogueShortForm(t *testing.T) {
	short := decodeFixture[BuilderCatalogue](t, "builder_catalogue_short.json")
	assert.Len(t, short.Catalogue.Defs, 8)
	assert.Len(t, short.Catalogue.ChildGroups["element"], 51)
	assert.Len(t, short.Catalogue.IconSets["lucide"], 2549)
	require.Len(t, short.Catalogue.Icons, 39)
	assert.Equal(t, BuilderCatalogueIcon{Name: "i-fa6-solid-desktop",
		Labels: map[string]string{"el": "Οθόνη υπολογιστή", "en": "Desktop computer"}},
		short.Catalogue.Icons[0])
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

func TestDecodeChatBrandGuide(t *testing.T) {
	g := decodeFixture[ChatBrandGuide](t, "chat_brand_guide.json")
	assert.True(t, g.Enabled)
	assert.Equal(t, int64(3), g.Revision)
	assert.Equal(t, "formal", g.FormOfAddress)
	assert.Equal(t, []string{"Acme", "AeroBlend"}, g.NeverTranslate)
	require.Contains(t, g.Languages, "el")
	assert.Equal(t, "Κατάστημα χειροποίητων κεραμικών από την Αθήνα.", g.Languages["el"].About)
	assert.Equal(t, "Ζεστό, ξεκάθαρο και φιλόξενο χωρίς υπερβολές.", g.Languages["el"].Tone)
	assert.Equal(t, []string{
		"Χειροποίητα κεραμικά φτιαγμένα για το καθημερινό τραπέζι.",
		"Αποστολή σε όλη την Ελλάδα σε 2–3 εργάσιμες.",
	}, g.Languages["el"].Examples)
	require.Contains(t, g.Languages, "en")
	assert.Equal(t, "Handmade ceramics studio based in Athens.", g.Languages["en"].About)
}

func TestChatBrandGuide(t *testing.T) {
	t.Run("sends tenant host and internal secret", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/agent/internal/brand-guide", r.URL.Path)
			assert.Equal(t, "shop.acme.test", r.Header.Get("X-Forwarded-Host"))
			assert.Equal(t, "https", r.Header.Get("X-Forwarded-Proto"))
			assert.Equal(t, "secret", r.Header.Get("X-Internal-Token"))
			assert.Empty(t, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"enabled":false}`))
		}))
		t.Cleanup(srv.Close)

		c := New(srv.URL+"/api/v1", "api.platform.test", "secret",
			2*time.Second, slog.New(slog.DiscardHandler), nil)
		g, err := c.ChatBrandGuide(t.Context(), "shop.acme.test")
		require.NoError(t, err)
		assert.False(t, g.Enabled)
		assert.Zero(t, g.Revision)
		assert.Empty(t, g.Languages)
	})

	t.Run("404 unwraps to ErrNotFound", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not found."}`))
		}))
		t.Cleanup(srv.Close)

		c := New(srv.URL+"/api/v1", "api.platform.test", "secret",
			2*time.Second, slog.New(slog.DiscardHandler), nil)
		_, err := c.ChatBrandGuide(t.Context(), "shop.acme.test")
		require.ErrorIs(t, err, ErrNotFound)
	})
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

func TestDecodeBuilderBrainSearch(t *testing.T) {
	res := decodeFixture[BuilderBrainSearchResult](t, "builder_brain_search.json")
	assert.Equal(t, []string{"product", "blogPost", "page", "contentPage"}, res.Kinds)
	require.Len(t, res.Results, 4)

	assert.Equal(t, "product", res.Results[0].Kind)
	assert.Equal(t, "product", res.Results[0].Ref.Kind)
	assert.Equal(t, "42", string(res.Results[0].Ref.ID))
	assert.Equal(t, "Blue Ceramic Mug", res.Results[0].Title)
	assert.Equal(t, "Handmade stoneware mug glazed in Aegean blue, dishwasher safe.", res.Results[0].Snippet)
	assert.Equal(t, "en", res.Results[0].Locale)
	assert.Empty(t, res.Results[0].Source)

	assert.Equal(t, "blogPost", res.Results[1].Kind)
	assert.Equal(t, "11", string(res.Results[1].Ref.ID))

	assert.Equal(t, "page", res.Results[2].Kind)
	assert.Equal(t, `"about"`, string(res.Results[2].Ref.ID))
	assert.Equal(t, "page", res.Results[2].Source)

	assert.Equal(t, "contentPage", res.Results[3].Kind)
	assert.Equal(t, `"shipping-returns"`, string(res.Results[3].Ref.ID))
	assert.Empty(t, res.Results[3].Source)
}

func TestDecodeBuilderBrainReviews(t *testing.T) {
	res := decodeFixture[BuilderBrainReviewSummary](t, "builder_brain_reviews.json")
	assert.Equal(t, 12, res.Count)
	require.NotNil(t, res.Average)
	assert.InDelta(t, 4.6, *res.Average, 0.001)
	assert.Equal(t, map[string]int{"1": 0, "2": 1, "3": 1, "4": 3, "5": 7}, res.Distribution)
	require.Len(t, res.Excerpts, 2)
	assert.InDelta(t, 5.0, res.Excerpts[0].Rating, 0.001)
	assert.Equal(t, "Holds heat well and the glaze colour matches the photos.", res.Excerpts[0].Text)
	assert.Equal(t, "en", res.Excerpts[0].Locale)
	assert.Equal(t, "2026-11", res.Excerpts[0].Month)
	assert.Equal(t, "product", res.Excerpts[0].Product.Kind)
	assert.Equal(t, "42", string(res.Excerpts[0].Product.ID))
}

func TestBuilderBrainSearchRequest(t *testing.T) {
	var paths, queries, auths []string
	body := fixture(t, "builder_brain_search.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL+"/api/v1", "api.example.test", "secret",
		2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())

	_, err := c.BuilderBrainSearch(t.Context(), "shop.example.test", "el",
		Bearer("app-1"), "ceramic mug", "", "el", nil)
	require.NoError(t, err)

	limit := 3
	_, err = c.BuilderBrainSearch(t.Context(), "shop.example.test", "en",
		StaffBearer("sess-1"), "ceramic", "product,page", "en", &limit)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"/api/v1/builder/brain/search",
		"/api/v1/builder/brain/search",
	}, paths)
	assert.Equal(t, []string{
		"locale=el&q=ceramic+mug",
		"kinds=product%2Cpage&limit=3&locale=en&q=ceramic",
	}, queries)
	assert.Equal(t, []string{"Bearer app-1", "StaffBearer sess-1"}, auths)
}

func TestBuilderBrainReviewsRequest(t *testing.T) {
	var paths, queries, auths []string
	body := fixture(t, "builder_brain_reviews.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL+"/api/v1", "api.example.test", "secret",
		2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())

	_, err := c.BuilderBrainReviews(t.Context(), "shop.example.test", "el",
		Bearer("app-1"), nil, "", "")
	require.NoError(t, err)

	prod := int64(42)
	_, err = c.BuilderBrainReviews(t.Context(), "shop.example.test", "el",
		StaffBearer("sess-1"), &prod, "glaze", "en")
	require.NoError(t, err)

	assert.Equal(t, []string{
		"/api/v1/builder/brain/reviews",
		"/api/v1/builder/brain/reviews",
	}, paths)
	assert.Equal(t, []string{
		"",
		"locale=en&product=42&q=glaze",
	}, queries)
	assert.Equal(t, []string{"Bearer app-1", "StaffBearer sess-1"}, auths)
}

func TestBuilderBrainAPIErrorReadsParam(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"q cannot contain an email address or phone number.","code":"invalid_review_summary","param":"q"}`))
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL+"/api/v1", "api.example.test", "secret",
		2*time.Second, slog.New(slog.DiscardHandler), obs.NewMetrics())
	_, err := c.BuilderBrainReviews(t.Context(), "shop.example.test", "en",
		Bearer("app-1"), nil, "test@example.com", "")
	require.ErrorIs(t, err, ErrValidation)
	apiErr, ok := errors.AsType[*APIError](err)
	require.True(t, ok)
	assert.Equal(t, CodeInvalidReviewSummary, apiErr.Code)
	assert.Equal(t, "q", apiErr.Param)
	assert.Equal(t, "q cannot contain an email address or phone number.", apiErr.Detail)
}
