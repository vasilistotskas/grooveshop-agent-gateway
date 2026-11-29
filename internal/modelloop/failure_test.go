package modelloop

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The provider's wait reaches the widget in whole seconds, rounded up:
// its Retry-After header first, else Gemini's hint in the body.
func TestModelRetryAfter(t *testing.T) {
	header := providerError{
		header: http.Header{"Retry-After": {"20"}}, body: "retry in 3s"}
	assert.Equal(t, 20, header.retryAfter())

	hinted := providerError{header: http.Header{},
		body: `[{"error": {"message": "Quota exceeded. ` +
			`Please retry in 12.3s."}}]`}
	assert.Equal(t, 13, hinted.retryAfter())

	assert.Equal(t, 0, providerError{body: "quota exceeded"}.retryAfter())

	dated := providerError{header: http.Header{"Retry-After": {
		time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}}}
	assert.InDelta(t, 30, dated.retryAfter(), 1, "an HTTP date counts")

	past := providerError{header: http.Header{"Retry-After": {
		time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)}},
		body: "retry in 3s"}
	assert.Equal(t, 3, past.retryAfter(), "a past date falls to the hint")
}

// A provider error is read the same way whether the provider answered the
// request with it or sent it inside the stream; anything else is none.
func TestProviderErrorOf(t *testing.T) {
	answered, ok := providerErrorOf(fmt.Errorf("chat: %w", &openai.Error{
		StatusCode: http.StatusTooManyRequests,
		Request:    &http.Request{Header: http.Header{}},
		Response: &http.Response{
			Header: http.Header{"Retry-After": {"4"}}},
	}))
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, answered.status)
	assert.Equal(t, 4, answered.retryAfter())

	streamed, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(`{"error": {"code": 429, ` +
			`"message": "Rate limit exceeded"}}`)},
	})
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, streamed.status)

	quoted, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(`{"error": {"code": "429"}}`)},
	})
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, quoted.status)

	named, ok := providerErrorOf(&ssestream.StreamError{
		Event: ssestream.Event{Data: []byte(
			`{"error": {"code": "server_error"}}`)},
	})
	require.True(t, ok)
	assert.Zero(t, named.status, "a code that is no status is none")

	_, ok = providerErrorOf(fmt.Errorf("chat: %w", http.ErrHandlerTimeout))
	assert.False(t, ok)
}

// A provider's failure never logs the request it was sent: that is the
// whole conversation, a shopper's words or a page not yet published.
func TestAFailureLogsNoRequestBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost,
		"https://provider.test/v1/chat/completions",
		strings.NewReader(`{"messages":[{"content":"unpublished copy"}]}`))
	req.Header.Set("Authorization", "Bearer sk-secret")
	f := Describe(&openai.Error{
		StatusCode: http.StatusBadRequest,
		Request:    req,
		Response: &http.Response{StatusCode: http.StatusBadRequest,
			Header: http.Header{},
			Body:   io.NopCloser(strings.NewReader(`{"error":{}}`))},
	})
	require.True(t, f.Provider)
	logged := fmt.Sprint(f.Attrs...)
	assert.NotContains(t, logged, "unpublished copy")
	assert.NotContains(t, logged, "sk-secret")
	assert.Contains(t, logged, "provider.test")
}
