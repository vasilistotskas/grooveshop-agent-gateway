package mcpsrv

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// A canonical result is exactly one of a checkout or an error response,
// which its ucp.status tells apart though both objects are open
// (mcptool.OutputSchema): a checkout with messages still validates, with a
// member added since the client listed its tools.
func TestACheckoutResultWithMessagesAndANewMemberValidates(t *testing.T) {
	raw, err := json.Marshal(ucp.Checkout{
		UCP: ucp.Envelope{Version: ucp.Version,
			Capabilities:    map[string][]ucp.CapabilityRef{},
			PaymentHandlers: map[string][]ucp.PaymentHandler{}},
		ID: "c1", LineItems: []ucp.LineItem{}, Status: "incomplete",
		Currency: "EUR", Totals: []ucp.LineItemTotal{}, Links: []ucp.Link{},
		Messages: []ucp.Message{{Type: "error", Code: "missing",
			Text: "An email is required.", Severity: "recoverable"}},
	})
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal(raw, &result))
	result["added"] = 1
	resolved, err := checkoutResultSchema.Resolve(nil)
	require.NoError(t, err)

	assert.NoError(t, resolved.Validate(result))
}
