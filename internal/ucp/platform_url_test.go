package ucp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidatePlatformURLAcceptsPublicHTTPS(t *testing.T) {
	for _, raw := range []string{
		"https://platform.example.com/hooks/orders",
		"https://hooks.acme.co.uk/x?y=1",
		"https://1.1.1.1/hook",
		"https://[2606:4700:4700::1111]/hook",
	} {
		assert.NoError(t, ValidatePlatformURL(raw, false), raw)
	}
}

// A platform's URL has at most 512 bytes, in the spelling that is kept too.
// The longest kinds in use are well under it.
func TestAPlatformURLHasALength(t *testing.T) {
	const prefix = "https://platform.example/"
	longest := prefix + strings.Repeat("p", maxPlatformURL-len(prefix))
	require.Len(t, longest, 512)
	for _, raw := range []string{
		longest,
		"https://shopify.dev/ucp/agent-profiles/2026-08-25/" +
			"capability-version-mismatch.json",
		// A Power Automate trigger, the longest webhook in common use.
		"https://default" + strings.Repeat("e", 32) + ".12.environment.api." +
			"powerplatform.com:443/powerautomate/automations/direct/cu/20/" +
			"workflows/" + strings.Repeat("f", 32) + "/triggers/manual/" +
			"paths/invoke?api-version=1&sp=%2Ftriggers%2Fmanual%2Frun&" +
			"sv=1.0&sig=" + strings.Repeat("s", 43),
	} {
		require.NoError(t, ValidatePlatformURL(raw, false), raw)
		_, err := NormalizeProfileURL(raw)
		require.NoError(t, err, raw)
	}

	require.ErrorIs(t, ValidatePlatformURL(longest+"p", false),
		ErrPlatformURL)
	_, err := NormalizeProfileURL(longest + "p")
	require.ErrorIs(t, err, ErrPlatformURL)

	// Each of these has two bytes as sent and six as kept.
	greek := prefix + strings.Repeat("ώ", 100)
	require.NoError(t, ValidatePlatformURL(greek, false))
	_, err = NormalizeProfileURL(greek)
	assert.ErrorIs(t, err, ErrPlatformURL)
}

func TestValidatePlatformURLRejectsEmptyAndCredentials(t *testing.T) {
	require.ErrorIs(t, ValidatePlatformURL("", false), ErrPlatformURL)
	// The host a reader sees is not the host dialled.
	assert.ErrorIs(t, ValidatePlatformURL(
		"https://ucp.dev@evil.example/profile.json", false), ErrPlatformURL)
}

// create_checkout is reachable ANONYMOUSLY, and the gateway POSTs to
// whatever is stored here on every order transition — so an unvalidated
// value turns the gateway into a blind request origin for in-cluster
// addresses, and a blackhole endpoint holds each order event's call for
// its whole budget.
func TestValidatePlatformURLRejectsInternalTargets(t *testing.T) {
	cases := map[string]string{
		"plain http":      "http://platform.example.com/hook",
		"in-cluster host": "https://backend-service/api/v1/health",
		"localhost name":  "https://localhost/hook",
		"loopback ip":     "https://127.0.0.1/hook",
		"private ip":      "https://10.0.0.3/hook",
		"private ip 172":  "https://172.16.4.5/hook",
		"link-local":      "https://169.254.169.254/latest/meta-data",
		"unspecified":     "https://0.0.0.0/hook",
		"shared cgnat":    "https://100.64.1.1/hook",
		"documentation":   "https://203.0.113.10/hook",
		"ipv6 loopback":   "https://[::1]/hook",
		"ipv6 ula":        "https://[fd00::1]/hook",
		"v4-mapped":       "https://[::ffff:10.0.0.1]/hook",
		"cluster suffix":  "https://svc.cluster.local/hook",
		"internal suffix": "https://api.internal/hook",
		"mdns suffix":     "https://printer.local/hook",
		"missing host":    "https:///hook",
		"not a url":       "://nope",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			err := ValidatePlatformURL(raw, false)
			require.Error(t, err, raw)
			assert.ErrorIs(t, err, ErrPlatformURL)
		})
	}
}

// Development and the e2e suite point webhooks at httptest servers on
// 127.0.0.1; production must not.
func TestValidatePlatformURLAllowLocal(t *testing.T) {
	local := "http://127.0.0.1:54321/ucp/orders"
	require.Error(t, ValidatePlatformURL(local, false))
	require.NoError(t, ValidatePlatformURL(local, true))

	// Even relaxed, a nonsense scheme is still refused.
	require.Error(t, ValidatePlatformURL("ftp://127.0.0.1/x", true))
}

// A redirect would carry the signed request to a target no check saw.
func TestWebhookClientDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}))
	t.Cleanup(redirector.Close)

	req, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, redirector.URL, nil)
	require.NoError(t, err)
	resp, err := platformClient(true, 5*time.Second).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.False(t, reached.Load())
}

// The dial check sees the address actually connected to, so a public
// name resolving to a private address is refused too.
func TestWebhookClientRefusesSpecialUseAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, srv.URL, nil)
	require.NoError(t, err)
	_, err = platformClient(false, 5*time.Second).Do(req)
	assert.ErrorIs(t, err, ErrPlatformURL)
}
