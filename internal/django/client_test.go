package django

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(
		"..", "..", "testdata", "fixtures", "django", name,
	))
	// assert, not require: handlers call it on the server's goroutine.
	assert.NoError(t, err)
	return b
}

func newTestClient(t *testing.T, srvURL string) *Client {
	t.Helper()
	return New(srvURL+"/api/v1", "api.example.test", "test-secret",
		2*time.Second, testLogger(), nil)
}

func TestResolveTenantDecodesFixture(t *testing.T) {
	var gotProto, gotHost, gotDomain string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/tenant/resolve", r.URL.Path)
			gotProto = r.Header.Get("X-Forwarded-Proto")
			gotHost = r.Header.Get("X-Forwarded-Host")
			gotDomain = r.URL.Query().Get("domain")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "tenant_resolve_demostore.json"))
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	cfg, _, err := c.ResolveTenant(t.Context(), "shop.example.test")
	require.NoError(t, err)

	assert.Equal(t, "https", gotProto)
	assert.Equal(t, "api.example.test", gotHost)
	assert.Equal(t, "shop.example.test", gotDomain)

	assert.Equal(t, "demostore", cfg.SchemaName)
	assert.Equal(t, "Demo Store", cfg.StoreName)
	assert.Equal(t, "el", cfg.DefaultLocale)
	assert.Equal(t, "EUR", cfg.DefaultCurrency)
	assert.Equal(t, "shop.example.test", cfg.PrimaryDomain)
	assert.Equal(t, StoreFeatures{
		CustomerAccounts: true, Catalogue: true, Cart: true,
		ProductReviews: true, ProductAlerts: true, Favourites: true,
		Loyalty: true,
	}, cfg.Features)
	require.NotNil(t, cfg.AIProfile)
	assert.Equal(t, AIProfile{
		Provider:        "gemini",
		BaseURL:         "https://generativelanguage.googleapis.com/v1beta/openai/",
		Model:           "gemini-3.5-flash-lite",
		APIKey:          "sk-test-fake",
		ReasoningEffort: "low",
	}, *cfg.AIProfile)
	assert.Equal(t, "acp-bearer-demostore-fixture", cfg.ACPBearerToken)
}

// Django adds acpBearerToken (possibly empty) only for a caller whose
// X-Internal-Token it recognises (tenant/views.py); its presence is what
// tells the gateway it was recognised. aiProfile absent or null means the
// store has no AI profile (chat off).
func TestResolveTenantReportsWhetherDjangoRecognisedTheGateway(t *testing.T) {
	cases := []struct {
		name, body string
		recognised bool
		hasProfile bool
	}{
		{"keys with values", `{"schemaName": "demostore",
			"aiProfile": {"provider": "openai", "baseUrl": "https://api.openai.com/v1/", "model": "gpt-4.1-mini", "apiKey": "sk", "reasoningEffort": ""},
			"acpBearerToken": "acp"}`, true, true},
		{"keys present, null/empty", `{"schemaName": "demostore",
			"aiProfile": null, "acpBearerToken": ""}`, true, false},
		{"acpBearerToken alone, aiProfile absent", `{"schemaName": "demostore",
			"acpBearerToken": ""}`, true, false},
		{"no keys", `{"schemaName": "demostore"}`, false, false},
		{"aiProfile without acpBearerToken", `{"schemaName": "demostore",
			"aiProfile": null}`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.body))
				}))
			defer srv.Close()

			cfg, recognised, err := newTestClient(t, srv.URL).
				ResolveTenant(t.Context(), "shop.example.test")
			require.NoError(t, err)
			assert.Equal(t, tc.recognised, recognised)
			assert.Equal(t, tc.hasProfile, cfg.AIProfile != nil)
			assert.Equal(t, "demostore", cfg.SchemaName)
		})
	}
}

func TestResolveTenantNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail": "Store not found."}`))
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, _, err := c.ResolveTenant(t.Context(), "nope.example.test")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotFound)

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "Store not found.", apiErr.Detail)
}

func TestGetRetriesServerErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "tenant_resolve_demostore.json"))
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	cfg, _, err := c.ResolveTenant(t.Context(), "shop.example.test")
	require.NoError(t, err)
	assert.Equal(t, int32(3), calls.Load())
	assert.Equal(t, "demostore", cfg.SchemaName)
}

func TestGetDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, _, err := c.ResolveTenant(t.Context(), "shop.example.test")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrValidation)
	assert.Equal(t, int32(1), calls.Load())
}

// A refusal is logged at debug with the route's template, the status and
// Django's code, never its detail: the caller decides what it means.
func TestAnErrorAnswerIsLoggedAtDebug(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(
				`{"code":"insufficient_stock","detail":"customer-text-4e1a"}`))
		}))
	defer srv.Close()
	var out bytes.Buffer
	c := New(srv.URL+"/api/v1", "api.example.test", "test-secret",
		2*time.Second, slog.New(slog.NewJSONHandler(&out,
			&slog.HandlerOptions{Level: slog.LevelDebug})), nil)

	err := c.do(t.Context(), request{method: http.MethodPost,
		path: "/cart/item/{id}", rawPath: "/cart/item/7",
		host: "shop.example.test"})

	require.ErrorIs(t, err, ErrConflict)
	var line map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &line))
	assert.Equal(t, "DEBUG", line["level"])
	assert.Equal(t, "django answered with an error", line["msg"])
	assert.Equal(t, "/cart/item/{id}", line["upstream"])
	assert.Equal(t, http.MethodPost, line["method"])
	assert.EqualValues(t, http.StatusConflict, line["status"])
	assert.Equal(t, "insufficient_stock", line["code"])
	assert.NotContains(t, out.String(), "customer-text-4e1a")
}

func TestGetPersistentServerErrorWrapsUpstreamDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, _, err := c.ResolveTenant(t.Context(), "shop.example.test")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUpstreamDown)
}

func TestConnectionRefusedWrapsUpstreamDown(t *testing.T) {
	c := New("http://127.0.0.1:1/api/v1", "api.example.test", "test-secret",
		200*time.Millisecond, testLogger(), nil)
	_, _, err := c.ResolveTenant(t.Context(), "shop.example.test")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUpstreamDown)
}

func TestAPIErrorSentinels(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{404, ErrNotFound},
		{409, ErrConflict},
		{429, ErrThrottled},
		{400, ErrValidation},
		{500, ErrUpstreamDown},
		{503, ErrUpstreamDown},
	}
	for _, tc := range cases {
		err := &APIError{Status: tc.status, Detail: "x"}
		assert.ErrorIs(t, err, tc.want, "status %d", tc.status)
	}
}

func TestAIUsage(t *testing.T) {
	var gotHost, gotToken, gotSchema string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/tenant/ai-usage", r.URL.Path)
			gotHost = r.Header.Get("X-Forwarded-Host")
			gotToken = r.Header.Get("X-Internal-Token")
			gotSchema = r.URL.Query().Get("schemaName")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "tenant_ai_usage_budget.json"))
		}))
	defer srv.Close()

	got, err := newTestClient(t, srv.URL).AIUsage(t.Context(), "demostore")
	require.NoError(t, err)
	assert.Equal(t, "api.example.test", gotHost)
	assert.Equal(t, "test-secret", gotToken)
	assert.Equal(t, "demostore", gotSchema)
	assert.Equal(t, int64(1234), got.MonthTokens)
	require.NotNil(t, got.MonthlyTokenBudget)
	assert.Equal(t, int64(50000), *got.MonthlyTokenBudget)
	assert.False(t, got.Exhausted)
}

func TestReportAIUsage(t *testing.T) {
	var gotHost, gotToken string
	var gotBody AIUsageReport
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/tenant/ai-usage", r.URL.Path)
			gotHost = r.Header.Get("X-Forwarded-Host")
			gotToken = r.Header.Get("X-Internal-Token")
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(
				`{"monthTokens":50000,"monthlyTokenBudget":50000,"exhausted":true}`))
		}))
	defer srv.Close()

	want := AIUsageReport{
		SchemaName:   "demostore",
		Feature:      "chat",
		Model:        "gemini-3.5-flash-lite",
		InputTokens:  120,
		OutputTokens: 45,
	}
	got, err := newTestClient(t, srv.URL).ReportAIUsage(t.Context(), want)
	require.NoError(t, err)
	assert.Equal(t, "api.example.test", gotHost)
	assert.Equal(t, "test-secret", gotToken)
	assert.Equal(t, want, gotBody)
	assert.True(t, got.Exhausted)
}

func TestReportAIUsageDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
	defer srv.Close()

	_, err := newTestClient(t, srv.URL).ReportAIUsage(t.Context(), AIUsageReport{
		SchemaName: "demostore", Feature: "chat", Model: "m",
		InputTokens: 10, OutputTokens: 5,
	})
	require.Error(t, err)
	assert.EqualValues(t, 1, calls.Load())
}
