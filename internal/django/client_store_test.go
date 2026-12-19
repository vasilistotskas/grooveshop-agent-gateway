package django

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The checkout's legal pages are read at once, and each answered in the
// place of its slug, a page Django does not have as its own error: one
// read's refusal ends no other. Each read waits until the other has
// arrived, so pages read one after another fail the test.
func TestContentPagesReadsEveryPageAtOnce(t *testing.T) {
	var arrived sync.WaitGroup
	arrived.Add(2)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			arrived.Done()
			waited := make(chan struct{})
			go func() { arrived.Wait(); close(waited) }()
			select {
			case <-waited:
			case <-time.After(3 * time.Second):
				t.Errorf("%s: the other page was not read meanwhile",
					r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/terms") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"detail":"Not found."}`))
				return
			}
			_, _ = w.Write(fixture(t, "content_page_privacy.json"))
		}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	reads := c.ContentPages(t.Context(), "shop.example.test", "el",
		CheckoutConsentSlugs)

	require.Len(t, reads, 2)
	assert.Nil(t, reads[0].Page)
	require.ErrorIs(t, reads[0].Err, ErrNotFound)
	require.NoError(t, reads[1].Err)
	assert.Equal(t, ContentPagePrivacy, reads[1].Page.Slug)
	assert.Equal(t,
		"a8f1507101ea66e4d259140002fbf026a0d989531c01a50ca36594a2680ca647",
		reads[1].Page.ContentHashes["el"])
}
