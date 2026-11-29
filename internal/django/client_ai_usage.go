package django

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// AIBudget is a store's current calendar-month AI token usage and budget
// status from Django (/tenant/ai-usage). MonthlyTokenBudget is nil when
// the store set no cap (Exhausted is then always false).
type AIBudget struct {
	MonthTokens        int64  `json:"monthTokens"`
	MonthlyTokenBudget *int64 `json:"monthlyTokenBudget"`
	Exhausted          bool   `json:"exhausted"`
	// ResetsAt is when this month's budget renews: midnight of the next
	// month's first day in the platform's time zone (RFC 3339).
	ResetsAt string `json:"resetsAt"`
}

// Resets is ResetsAt as a time, in UTC.
func (b AIBudget) Resets() (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, b.ResetsAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("django: AI budget resets at %q: %w",
			b.ResetsAt, err)
	}
	return at.UTC(), nil
}

// AIUsageReport records one turn's token usage against a store in Django
// (POST /tenant/ai-usage).
type AIUsageReport struct {
	SchemaName   string `json:"schemaName"`
	Feature      string `json:"feature"`
	Model        string `json:"model"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
}

// AIUsage reads a store's calendar-month AI token usage and budget status.
// Authenticated with the gateway's internal secret on the platform host.
func (c *Client) AIUsage(ctx context.Context, schema string) (AIBudget, error) {
	var out AIBudget
	err := c.get(ctx, request{
		path:    "/tenant/ai-usage",
		host:    c.publicHost,
		query:   url.Values{"schemaName": {schema}},
		headers: map[string]string{"X-Internal-Token": c.internalSecret},
		out:     &out,
	})
	return out, err
}

// ReportAIUsage records one turn's token usage in Django and returns the
// store's updated budget status. Sent once (c.send): the call is not
// idempotent.
func (c *Client) ReportAIUsage(
	ctx context.Context, report AIUsageReport,
) (AIBudget, error) {
	var out AIBudget
	err := c.send(ctx, http.MethodPost, request{
		path:    "/tenant/ai-usage",
		host:    c.publicHost,
		body:    report,
		headers: map[string]string{"X-Internal-Token": c.internalSecret},
		out:     &out,
	})
	return out, err
}
