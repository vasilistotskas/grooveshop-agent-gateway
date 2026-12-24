package modelloop

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Failure is what a failed turn's error says about the model provider,
// and what to log about it.
type Failure struct {
	// Provider: the provider answered the turn with an error, or sent
	// one inside its stream.
	Provider bool
	// Throttled: the provider throttled the turn (429). RetryAfter is
	// then its wait in whole seconds, 0 when it named none.
	Throttled  bool
	RetryAfter int
	// Status is the provider's HTTP status (inside its stream, the error's
	// code when that is a number); 0 when it is not a provider error or
	// named none.
	Status int
	// Answer is what the provider answered with: the response's body, or
	// the stream's error event; "" when it is not a provider error.
	Answer string
	// Attrs are what the turn's error line carries: the error, and what
	// the provider answered. The request a provider error carries is
	// there as its method, URL and headers, credentials redacted, and as
	// its shape (requestShape), never its body: that is the whole
	// conversation, with whatever a shopper typed or a page the editor
	// has not published, at any log level.
	Attrs []any
}

// Describe reads a failed turn's error.
func Describe(err error) Failure {
	f := Failure{Attrs: []any{
		// A provider error's text carries its body: capped like
		// upstream_response.
		slog.String("error", text.Ellipsize(err.Error(), 2048)),
	}}
	// The status line alone is undebuggable — surface the model
	// API's error body and the failing request shape.
	if apierr, ok := errors.AsType[*openai.Error](err); ok &&
		apierr.Request != nil {
		// The turn has ended the request's context by the time its
		// failure is read, and a dump of a request whose context ended
		// is empty: it is dumped on one that has not.
		dumped := *apierr
		dumped.Request = apierr.Request.WithContext(
			context.WithoutCancel(apierr.Request.Context()))
		f.Attrs = append(f.Attrs,
			slog.String("upstream_request",
				redactAuth(string(dumped.DumpRequest(false)))),
			slog.String("upstream_request_shape",
				requestShape(apierr.Request)))
	}
	perr, ok := providerErrorOf(err)
	if !ok {
		return f
	}
	f.Provider = true
	f.Status = perr.status
	f.Answer = perr.answer()
	f.Attrs = append(f.Attrs, slog.String("upstream_response",
		text.Ellipsize(perr.body, 2048)))
	if perr.status != 0 {
		f.Attrs = append(f.Attrs, slog.Int("upstream_status", perr.status))
	}
	// Rate limits are the one upstream failure the person can act on
	// (wait). Lift which quota died out of the body so triage reads one
	// field instead of a 2KB blob.
	if perr.status == http.StatusTooManyRequests {
		f.Throttled = true
		f.RetryAfter = perr.retryAfter()
		for field, re := range quotaFields {
			if m := re.FindStringSubmatch(perr.body); m != nil {
				f.Attrs = append(f.Attrs, slog.String(field, m[1]))
			}
		}
	}
	return f
}

// quotaFields lift the salient parts of a Gemini RESOURCE_EXHAUSTED body
// into structured log fields: which quota died (per-day vs per-minute),
// for which model, at what limit, and the upstream retry hint. Providers
// that phrase 429s differently simply match nothing.
var quotaFields = map[string]*regexp.Regexp{
	"quota_metric": regexp.MustCompile(`"quotaId":\s*"([^"]+)"`),
	"quota_limit":  regexp.MustCompile(`limit:\s*(\d+)`),
	"quota_model":  regexp.MustCompile(`model:\s*([a-z0-9.-]+)`),
	"retry_hint":   regexp.MustCompile(`retry in ([0-9.]+s)`),
}

// providerError is the model provider's error a turn ended on, whether it
// answered the request with one or sent one inside the stream.
type providerError struct {
	// status is the HTTP status. Inside the stream it is the error's
	// code when that is a number, quoted or not, as OpenRouter's
	// mid-stream errors carry it; 0 for a named code ("not_found").
	status int
	// body is the response dump, or the stream event's data.
	body string
	// header is the response's; nil inside the stream.
	header http.Header
}

func providerErrorOf(err error) (providerError, bool) {
	if apierr, ok := errors.AsType[*openai.Error](err); ok {
		var header http.Header
		if apierr.Response != nil {
			header = apierr.Response.Header
		}
		// RawJSON misses non-object error bodies (Gemini wraps errors in
		// an ARRAY) — the response dump is the source of truth.
		return providerError{
			status: apierr.StatusCode,
			body:   string(apierr.DumpResponse(true)),
			header: header,
		}, true
	}
	if serr, ok := errors.AsType[*ssestream.StreamError](err); ok {
		var event struct {
			Error struct {
				Code json.RawMessage `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(serr.Event.Data, &event)
		status, _ := strconv.Atoi(strings.Trim(string(event.Error.Code), `"`))
		return providerError{status: status, body: string(serr.Event.Data)},
			true
	}
	return providerError{}, false
}

// answer is the body without a response dump's status line and headers.
func (m providerError) answer() string {
	if _, body, found := strings.Cut(m.body, "\r\n\r\n"); found {
		return body
	}
	return m.body
}

// retryAfter is how long the model provider asked to wait, in whole
// seconds rounded up: its Retry-After header, in seconds or as an HTTP
// date (RFC 9110), else the hint in its body (Gemini's "retry in
// 12.3s"); 0 when it said neither.
func (m providerError) retryAfter() int {
	if header := m.header.Get("Retry-After"); header != "" {
		if s, err := strconv.Atoi(header); err == nil && s > 0 {
			return s
		}
		if at, err := http.ParseTime(header); err == nil {
			if wait := time.Until(at); wait > 0 {
				return httpmw.RetryAfterSeconds(wait)
			}
		}
	}
	if hint := quotaFields["retry_hint"].FindStringSubmatch(m.body); hint != nil {
		if d, err := time.ParseDuration(hint[1]); err == nil && d > 0 {
			return httpmw.RetryAfterSeconds(d)
		}
	}
	return 0
}

// redactAuth strips credential header values from a dumped HTTP request
// before it reaches the logs.
var authHeaderRe = regexp.MustCompile(`(?mi)^(Authorization:).*$`)

func redactAuth(dump string) string {
	return authHeaderRe.ReplaceAllString(dump, "$1 [redacted]")
}
