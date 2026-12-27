package mcpsrv

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

func TestAlertTargetPrice(t *testing.T) {
	valid := map[string]json.Number{
		"":      "",
		"19.9":  "19.90",
		"19.90": "19.90",
		"20":    "20.00",
		"20.":   "20.00",
	}
	for in, want := range valid {
		got, err := alertTargetPrice(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"abc", "19,90", "-5", "0", "1e3"} {
		_, err := alertTargetPrice(in)
		assert.Error(t, err, in)
	}
}

// The texts a tool hands to the store go without the white space around them,
// which is no part of their length.
func TestAToolsTextsAreHandedOverWithoutTheSpaceAroundThem(t *testing.T) {
	bodies := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			body, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case optionsPath:
				_, _ = w.Write([]byte(`[` + shippingRow(
					"boxnow", "pickup_point", false, false) + `]`))
			case nearestPath, "/api/v1/product/alert":
				bodies[r.URL.Path] = string(body)
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	t.Cleanup(srv.Close)
	h := &handlers{deps: Deps{Site: testSite, Django: django.New(
		srv.URL+"/api/v1", "api.example.test", "secret", 5*time.Second,
		slog.New(slog.DiscardHandler), nil)}}
	email := strings.Repeat("a", 241) + "@example.test"
	street := strings.Repeat("ώ", 255)

	_, _, _ = h.subscribeProductAlert(storeContext(), nil, SubscribeAlertIn{
		ProductID: 1, Kind: "restock", Email: "  " + email + "\n"})
	_, _, _ = h.findPickupPoints(storeContext(), nil, PickupPointsIn{
		CountryCode: "GR", PostalCode: " 54624 ", City: " Θεσσαλονίκη ",
		Street: "  " + street + "\n"})

	assert.JSONEq(t, `{"kind": "restock", "product": 1, "email": "`+email+
		`"}`, bodies["/api/v1/product/alert"])
	assert.JSONEq(t, `{"city": "Θεσσαλονίκη", "street": "`+street+
		`", "postalCode": "54624"}`, bodies[nearestPath])
}
