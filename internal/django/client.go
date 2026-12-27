package django

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Client is the typed Django API client shared by every surface. Tenancy
// travels on X-Forwarded-Host (django-tenants resolves the schema from it),
// so every tenant-scoped call passes the tenant's domain explicitly.
type Client struct {
	hc      *http.Client
	baseURL string
	// origin is baseURL's scheme and host: the root a well-known
	// document is read from (request.atRoot).
	origin         string
	publicHost     string
	internalSecret string
	log            *slog.Logger
	metrics        *obs.Metrics
}

func New(
	baseURL, publicHost, internalSecret string,
	timeout time.Duration,
	log *slog.Logger,
	metrics *obs.Metrics,
) *Client {
	transport := &http.Transport{
		MaxIdleConnsPerHost: 32,
		MaxConnsPerHost:     64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		hc: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			// A redirect is an error (redirected), as in
			// internal/ucp/fetch.go: no Django path the client calls
			// redirects, and following one would replay the call.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseURL:        baseURL,
		origin:         originOf(baseURL),
		publicHost:     publicHost,
		internalSecret: internalSecret,
		log:            log,
		metrics:        metrics,
	}
}

// originOf is base's scheme and host. config.Load refuses a base that is
// not an absolute http(s) URL, so one that does not parse cannot reach
// here; it would leave the origin empty and every root call failing.
func originOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Timeout is the longest one call waits for Django.
func (c *Client) Timeout() time.Duration {
	return c.hc.Timeout
}

// request describes one upstream call. Path is the templated path used for
// metrics labels; query/body/headers are optional.
type request struct {
	method   string
	path     string // templated, e.g. /product/{id}
	rawPath  string // actual, e.g. /product/42; defaults to path
	host     string // X-Forwarded-Host value
	language string
	query    url.Values
	body     any
	headers  map[string]string
	out      any
	// once: a GET Django may write on (a guest cart it creates), so
	// get sends it a single time.
	once bool
	// atRoot: path is from the host's root (a well-known document), not
	// from the API root.
	atRoot bool
}

// base is what r's path is relative to.
func (c *Client) base(r request) string {
	if r.atRoot {
		return c.origin
	}
	return c.baseURL
}

// Ping reports Django reachability for /readyz's informational field.
// One attempt: the probe repeats on its own period.
func (c *Client) Ping(ctx context.Context) error {
	return c.send(ctx, http.MethodGet, request{
		path: "/health/live",
		host: c.publicHost,
	})
}

// ResolveTenant maps a storefront domain to its tenant configuration. It is
// the only host-unscoped call: the platform API host satisfies Django's
// ALLOWED_HOSTS check while the domain being resolved rides the query.
// The internal secret authenticates the gateway so Django includes the
// tenant's credential fields (aiProfile, acpBearerToken) that public
// callers never see. recognised reports whether it did: a secret Django
// does not hold gets the public body, whose empty credentials are not the
// store's.
func (c *Client) ResolveTenant(
	ctx context.Context, domain string,
) (cfg *TenantConfig, recognised bool, err error) {
	var out tenantResolve
	err = c.get(ctx, request{
		path:    "/tenant/resolve",
		host:    c.publicHost,
		query:   url.Values{"domain": {domain}},
		headers: map[string]string{"X-Internal-Token": c.internalSecret},
		out:     &out,
	})
	if err != nil {
		return nil, false, err
	}
	return &out.TenantConfig, out.recognised, nil
}

// get performs a GET with bounded retries (retryable). Only GETs are
// retried — mutations are not idempotent at the transport level; checkout
// idempotency lives in the checkout package. Nothing is retried once the
// context has ended: a caller that hung up gets callerGone, a spent
// budget the last failure.
func (c *Client) get(ctx context.Context, req request) error {
	req.method = http.MethodGet

	attempts := 3
	if req.once {
		attempts = 1
	}
	var lastErr error
	for attempt := range attempts {
		if attempt > 0 {
			delay := time.Duration(100*(1<<(attempt-1)))*time.Millisecond +
				time.Duration(rand.IntN(100))*time.Millisecond
			if err := waitToRetry(ctx, delay, req, lastErr); err != nil {
				return err
			}
		}

		err := c.do(ctx, req)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil || !retryable(err) {
			return err
		}
	}
	return lastErr
}

// waitToRetry waits delay, or returns how the call ends if ctx ends
// first: callerGone for a caller that hung up, else the failure the
// retry was for.
func waitToRetry(
	ctx context.Context, delay time.Duration, req request, lastErr error,
) error {
	select {
	case <-ctx.Done():
		if hungUp(ctx.Err()) {
			return callerGone(req)
		}
		return lastErr
	case <-time.After(delay):
		return nil
	}
}

// send performs a call exactly once: every mutation, and Ping. Once is
// the client's own loop: net/http re-sends a request by itself when a
// reused keep-alive connection dies before the first response byte, if
// the request is a GET or carries Idempotency-Key (request.go
// isReplayable). So the key goes only on a call Django deduplicates by
// it (core/middleware/idempotency.py): today the chat's add_to_cart.
// POST /order carries none: Django deduplicates it by the checkout id in
// its body (OrderCreate.AgentCheckout), and the checkout flow, not the
// transport, decides when it is sent again.
func (c *Client) send(ctx context.Context, method string, req request) error {
	req.method = method
	if key := idempotencyKeyFrom(ctx); key != "" {
		req.headers = maps.Clone(req.headers)
		if req.headers == nil {
			req.headers = map[string]string{}
		}
		req.headers["Idempotency-Key"] = key
	}
	return c.do(ctx, req)
}

func (c *Client) do(ctx context.Context, r request) error {
	path := r.rawPath
	if path == "" {
		path = r.path
	}
	u := c.base(r) + path
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}

	var body io.Reader
	if r.body != nil {
		// Django would refuse it for its length, so it is not sent.
		if err := CheckLengths(r.body); err != nil {
			return err
		}
		raw, err := json.Marshal(r.body)
		if err != nil {
			return fmt.Errorf("django: encode body: %w", err)
		}
		body = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, r.method, u, body)
	if err != nil {
		return fmt.Errorf("django: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", r.host)
	if r.language != "" {
		req.Header.Set("X-Language", r.language)
	}
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setCaller(ctx, req.Header)
	// Proof to Django that the gateway calls, on every call, so that
	// what Django decides or logs by it holds whichever route it is.
	// Here and nowhere else: do is the only place a request to Django
	// is built, the client follows no redirect and takes no proxy, and
	// no other client of the gateway is given the secret. It keys
	// Django's throttles on the cart a call names (cart writes, the
	// quote, order creation, coupons), or on the order for the payment
	// calls, instead of on the relayed visitor, whom every buyer of
	// one AI platform shares (core/api/throttling.py,
	// GatewayIdentMixin), and it is what makes Django believe an
	// order's agent attribution and checkout id.
	req.Header.Set("X-Internal-Gateway", c.internalSecret)
	// Django logs a request under this id (core/middleware/
	// correlation_id.py), so one id finds both sides of a call.
	if id := obs.RequestID(ctx); id != "" {
		req.Header.Set("X-Correlation-ID", id)
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}

	// Each attempt is counted once, by its outcome, when it is over: a
	// body that fails after a 200 is an error, not a 200.
	start := time.Now()
	code := "error"
	defer func() {
		if c.metrics != nil {
			c.metrics.UpstreamRequests.WithLabelValues(
				r.path, r.method, code).Inc()
			c.metrics.UpstreamDuration.WithLabelValues(r.path).Observe(
				time.Since(start).Seconds())
		}
	}()

	resp, err := c.hc.Do(req)
	if err != nil {
		if hungUp(ctx.Err()) {
			code = "canceled"
			return callerGone(r)
		}
		return c.unavailable(ctx, r, atRoute(err, c.base(r)+r.path), start)
	}
	defer func() { _ = resp.Body.Close() }()
	code = strconv.Itoa(resp.StatusCode)

	var errBody []byte
	err = c.readBody(ctx, r, resp, &code, start, func(body io.Reader) error {
		var err error
		switch {
		case resp.StatusCode >= 400:
			errBody, err = io.ReadAll(io.LimitReader(body, maxErrorBody))
			return err
		case resp.StatusCode >= 300:
			_, err = io.Copy(io.Discard, io.LimitReader(body, maxErrorBody))
			return err
		case r.out == nil:
			// The status is the whole answer (Ping, a deleted cart
			// line): a body cut after it changes nothing the caller
			// reads. Read to its end so the connection is reused.
			_, _ = io.Copy(io.Discard, body)
			return nil
		}
		dec := json.NewDecoder(body)
		dec.UseNumber()
		if err := dec.Decode(r.out); err != nil {
			return fmt.Errorf("django: decode %s: %w", r.path, err)
		}
		return nil
	})
	switch {
	case err != nil:
		return err
	case resp.StatusCode >= 400:
		return c.apiError(ctx, r, resp, errBody)
	case resp.StatusCode >= 300:
		return c.redirected(ctx, r, resp)
	}
	return nil
}

// readBody runs consume over the response body; every body do reads is
// read here. When consume fails because the read did (the read error
// is kept apart from consume's: json reports a cut body as
// io.ErrUnexpectedEOF, as it does a short document), whatever the
// status:
//   - a caller that hung up: callerGone, counted canceled;
//   - a redirect: the redirect stands, it was received (nil);
//   - otherwise: an outage like one before the headers, counted error.
//
// Any other consume error is returned as it is.
func (c *Client) readBody(
	ctx context.Context, r request, resp *http.Response, code *string,
	start time.Time, consume func(io.Reader) error,
) error {
	rb := &bodyReader{r: resp.Body}
	err := consume(rb)
	switch {
	case err == nil || rb.err == nil:
		return err
	case hungUp(ctx.Err()):
		*code = "canceled"
		return callerGone(r)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil
	}
	*code = "error"
	return c.unavailable(ctx, r, rb.err, start)
}

// bodyReader keeps the error that ended a response body early.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// unavailable is a call Django gave no usable answer to: the connection
// failed or timed out before the headers or while the body was read.
// The chain is kept, so retryable judges both the same way.
func (c *Client) unavailable(
	ctx context.Context, r request, err error, start time.Time,
) error {
	c.log.WarnContext(ctx, "django request failed",
		slog.String("upstream", r.path),
		slog.String("error", err.Error()),
		slog.Int64("upstream_ms", time.Since(start).Milliseconds()),
	)
	return fmt.Errorf("%w: %w", ErrUpstreamDown, err)
}

// hungUp reports whether a context's end is its caller hanging up (a
// cancel, a shutdown included). A deadline is one of the gateway's own
// budgets running out while Django had not answered: an upstream
// failure.
func hungUp(ctxErr error) bool {
	return errors.Is(ctxErr, context.Canceled)
}

// callerGone is the error of a call whose caller hung up: it wraps
// context.Canceled and is never ErrUpstreamDown, since Django did not
// fail. It is neither logged nor retried.
func callerGone(r request) error {
	return fmt.Errorf("django: %s %s: %w", r.method, r.path, context.Canceled)
}

// redirected turns a 3xx into ErrUpstreamDown, never retried: Django
// did not answer the call it was sent, and a mutation it redirected
// may have run. Location is logged without its query. Its body was
// read (readBody), so the connection is back in the pool.
func (c *Client) redirected(
	ctx context.Context, r request, resp *http.Response,
) error {
	location := resp.Header.Get("Location")
	if u, err := url.Parse(location); err == nil {
		u.User, u.RawQuery, u.ForceQuery, u.Fragment = nil, "", false, ""
		location = u.String()
	} else {
		location = "(unparsable)"
	}
	c.log.WarnContext(ctx, "django redirected a call",
		slog.String("upstream", r.path),
		slog.Int("status", resp.StatusCode),
		slog.String("location", location),
	)
	return fmt.Errorf("%w: %s %s redirected with status %d",
		ErrUpstreamDown, r.method, r.path, resp.StatusCode)
}

// maxErrorBody bounds how much of an upstream error body is retained; the
// largest structured failure is a stock shortfall listing cart lines.
const maxErrorBody = 64 << 10

// apiError is a 4xx/5xx with its body as read (readBody), logged at
// debug with the route's template, the status and Django's `code`: the
// caller decides what the answer means, and most are an ordinary
// refusal. Its detail is never logged: it can quote what a customer
// typed.
func (c *Client) apiError(
	ctx context.Context, r request, resp *http.Response, body []byte,
) error {
	apiErr := parseAPIError(resp, body)
	c.log.DebugContext(ctx, "django answered with an error",
		slog.String("upstream", r.path),
		slog.String("method", r.method),
		slog.Int("status", apiErr.Status),
		slog.String("code", apiErr.Code),
	)
	return apiErr
}

// parseAPIError reads a 4xx/5xx's status, Retry-After and body.
func parseAPIError(resp *http.Response, body []byte) *APIError {
	apiErr := &APIError{Status: resp.StatusCode, Body: body}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil &&
		s > 0 {
		apiErr.RetryAfter = time.Duration(s) * time.Second
	}
	// Each member is decoded on its own: `code` is a coupon code's field
	// errors (a list) when the request had a `code` field, and one
	// mistyped member must not cost the others.
	var parsed map[string]json.RawMessage
	if json.Unmarshal(body, &parsed) != nil {
		return apiErr
	}
	_ = json.Unmarshal(parsed["detail"], &apiErr.Detail)
	_ = json.Unmarshal(parsed["code"], &apiErr.Code)
	_ = json.Unmarshal(parsed["reason"], &apiErr.Reason)
	_ = json.Unmarshal(parsed["param"], &apiErr.Param)
	if apiErr.Detail == "" {
		var fields any
		if json.Unmarshal(parsed["fields"], &fields) == nil {
			apiErr.Detail = text.Ellipsize(
				strings.Join(fieldMessages(fields), "; "), 512)
		}
	}
	return apiErr
}

// FieldError is one message of a validation error's `fields`: the
// field's JSON pointer (a nested serializer's field nested, a list's row
// by its position; empty for an error of the whole body), Django's code
// and its message, in the request's language.
type FieldError struct {
	Path    string
	Code    string
	Message string
}

// FieldErrors are the messages of the body's `fields` ({field: [{message,
// code}]}, nested where the serializer nests), in the order of their
// paths, so a refusal reads the same every time; none when the body has
// no fields.
func (e *APIError) FieldErrors() []FieldError {
	var parsed struct {
		Fields any `json:"fields"`
	}
	if json.Unmarshal(e.Body, &parsed) != nil {
		return nil
	}
	return fieldErrors("", parsed.Fields)
}

// wholeBody are the keys Django gives an error that is no one field's.
var wholeBody = []string{"nonFieldErrors", "detail"}

func fieldErrors(path string, v any) []FieldError {
	var out []FieldError
	switch v := v.(type) {
	case map[string]any:
		if msg, ok := v["message"].(string); ok {
			code, _ := v["code"].(string)
			return []FieldError{{Path: path, Code: code, Message: msg}}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			p := path + "/" + k
			if path == "" && slices.Contains(wholeBody, k) {
				p = ""
			}
			out = append(out, fieldErrors(p, v[k])...)
		}
	case []any:
		for _, item := range v {
			out = append(out, fieldErrors(path, item)...)
		}
	}
	return out
}

// fieldMessages flattens a validation error's `fields` into "field:
// message" lines, the nested path dotted; an error of the whole body is
// its message alone.
func fieldMessages(fields any) []string {
	errs := fieldErrors("", fields)
	out := make([]string, 0, len(errs))
	for _, f := range errs {
		if f.Path == "" {
			out = append(out, f.Message)
			continue
		}
		out = append(out, strings.ReplaceAll(
			strings.TrimPrefix(f.Path, "/"), "/", ".")+": "+f.Message)
	}
	return out
}

// retryable: a 5xx, or an ErrUpstreamDown that is a net.Error but not a
// timeout (every transport failure before the headers: refused, reset,
// DNS, TLS; and a reset in the body) or io.ErrUnexpectedEOF (a
// connection closed in the body). Not a timeout, the client's own or a
// context deadline: a Django that hangs would get the same call twice
// more while it hangs, and the caller would wait three timeouts instead
// of one. Not a redirect, a body-phase error of any other kind, a body
// that is not the JSON expected, or a caller that hung up.
func retryable(err error) bool {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.Status >= 500
	}
	if !errors.Is(err, ErrUpstreamDown) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && !netErr.Timeout()
}

// atRoute names the route's template in a transport error, like the
// metric label: a *url.Error prints the URL it was given, and only the
// template belongs in a log line or an error a caller may log.
func atRoute(err error, route string) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return &url.Error{Op: ue.Op, URL: route, Err: ue.Err}
	}
	return err
}
