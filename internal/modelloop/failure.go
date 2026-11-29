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

// Failure is what a failed turn's error says about the model provider.
type Failure struct {
	// Provider: the provider answered the turn with an error, or sent
	// one inside its stream.
	Provider bool
	// Throttled: the provider throttled the turn (429). RetryAfter is
	// then its wait in whole seconds, 0 when it named none.
	Throttled  bool
	RetryAfter int
}

// LogFailure logs a turn that failed while its request was still live, at
// error as msg with attrs, adding what the model provider answered, and
// reports what err says about the provider. The request a provider error
// carries is logged without its body (the whole conversation, with
// whatever personal data the person typed) and without its credentials;
// the body goes to a debug line of its own, msg + " request body".
func LogFailure(
	ctx context.Context, log *slog.Logger, msg string, err error,
	attrs ...any,
) Failure {
	named := attrs
	attrs = append(attrs[:len(attrs):len(attrs)],
		// A provider error's text carries its body: capped like
		// upstream_response.
		slog.String("error", text.Ellipsize(err.Error(), 2048)))
	// The status line alone is undebuggable — surface the model
	// API's error body and the failing request shape.
	if apierr, ok := errors.AsType[*openai.Error](err); ok {
		attrs = append(attrs,
			slog.String("upstream_request",
				redactAuth(string(apierr.DumpRequest(false)))),
		)
		log.DebugContext(ctx, msg+" request body", append(named,
			slog.String("upstream_request", text.Ellipsize(
				redactAuth(string(apierr.DumpRequest(true))), 8192)))...)
	}
	var f Failure
	if perr, ok := providerErrorOf(err); ok {
		f.Provider = true
		attrs = append(attrs, slog.String("upstream_response",
			text.Ellipsize(perr.body, 2048)))
		if perr.status != 0 {
			attrs = append(attrs,
				slog.Int("upstream_status", perr.status))
		}
		// Rate limits are the one upstream failure the person can act
		// on (wait). Lift which quota died out of the body so triage
		// reads one field instead of a 2KB blob.
		if perr.status == http.StatusTooManyRequests {
			f.Throttled = true
			f.RetryAfter = perr.retryAfter()
			for field, re := range quotaFields {
				if m := re.FindStringSubmatch(perr.body); m != nil {
					attrs = append(attrs, slog.String(field, m[1]))
				}
			}
		}
	}
	log.ErrorContext(ctx, msg, attrs...)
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

// retryAfter is how long the model provider asked to wait, in whole
// seconds rounded up: its Retry-After header, else the hint in its body
// (Gemini's "retry in 12.3s"); 0 when it said neither.
func (m providerError) retryAfter() int {
	if s, err := strconv.Atoi(m.header.Get("Retry-After")); err == nil &&
		s > 0 {
		return s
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
