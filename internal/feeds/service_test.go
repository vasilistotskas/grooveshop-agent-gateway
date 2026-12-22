package feeds

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

func demoTenant() *tenant.Tenant {
	return &tenant.Tenant{
		SchemaName: "demostore",
	}
}

// A panic in a generation comes back as an error, without the panic
// text or stack, instead of ending the process from singleflight's own
// goroutine.
func TestRefreshReturnsPanicAsError(t *testing.T) {
	rdb := unreachableRedis()
	rdb.AddHook(panicOnGet{})
	metrics := obs.NewMetrics()
	s := NewService(nil, rdb, slog.New(slog.DiscardHandler), metrics,
		"", "", time.Hour, 24*time.Hour, "test", storefront.NewSite("el"))
	res := <-s.refresh(t.Context(), demoTenant())
	require.EqualError(t, res.Err, "feeds: generation: panicked")
	assert.InDelta(t, 1, counterValue(t, metrics,
		"gateway_feed_generation_failures_total"), 0)
}

// panicOnGet panics on reading the epoch, the first thing a generation
// does; every other command goes on to fail against no server.
type panicOnGet struct{}

func (panicOnGet) DialHook(next redis.DialHook) redis.DialHook { return next }

func (panicOnGet) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" {
			panic("epoch read")
		}
		return next(ctx, cmd)
	}
}

func (panicOnGet) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

// scriptedRedis answers every command itself through answer, with no
// server, and records each command's arguments.
type scriptedRedis struct {
	mu     sync.Mutex
	seen   [][]any
	answer func(redis.Cmder) error
}

func (s *scriptedRedis) client() *redis.Client {
	rdb := unreachableRedis()
	rdb.AddHook(s)
	return rdb
}

func (s *scriptedRedis) run(cmd redis.Cmder) error {
	s.mu.Lock()
	s.seen = append(s.seen, cmd.Args())
	s.mu.Unlock()
	err := s.answer(cmd)
	cmd.SetErr(err)
	return err
}

// set reports whether a SET of key was sent.
func (s *scriptedRedis) set(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, args := range s.seen {
		if args[0] == "set" && len(args) > 1 && args[1] == key {
			return true
		}
	}
	return false
}

func (*scriptedRedis) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (s *scriptedRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error { return s.run(cmd) }
}

func (s *scriptedRedis) ProcessPipelineHook(
	redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if err := s.run(cmd); err != nil {
				return err
			}
		}
		return nil
	}
}

// A short MGET reply is a miss, never an index out of range on the
// request's goroutine.
func TestShortMGetReplyIsAMiss(t *testing.T) {
	r := &scriptedRedis{answer: func(cmd redis.Cmder) error {
		switch c := cmd.(type) {
		case *redis.SliceCmd:
			c.SetVal([]any{nil})
		case *redis.IntCmd:
			c.SetVal(1)
		}
		return nil
	}}
	s := NewService(nil, r.client(), slog.New(slog.DiscardHandler),
		obs.NewMetrics(), "", "", time.Hour, 24*time.Hour, "test",
		storefront.NewSite("el"))
	require.NotPanics(t, func() {
		_, ok, failed, err := s.cachedMeta(t.Context(),
			"demostore", formatRSS)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.False(t, failed)
	})
}

// A generation that fails before it reads the epoch (the epoch read
// itself, or the wait for a slot) is marked all the same: no
// invalidation can have overtaken it.
func TestFailureBeforeTheEpochIsMarked(t *testing.T) {
	r := &scriptedRedis{answer: func(cmd redis.Cmder) error {
		if cmd.Name() == "get" {
			return errors.New("epoch unreadable")
		}
		return nil
	}}
	metrics := obs.NewMetrics()
	s := NewService(nil, r.client(), slog.New(slog.DiscardHandler),
		metrics, "", "", time.Hour, 24*time.Hour, "test",
		storefront.NewSite("el"))
	res := <-s.refresh(t.Context(), demoTenant())
	require.ErrorContains(t, res.Err, "epoch unreadable")
	assert.True(t, r.set("ag:demostore:feed:failed"))
}

// unreachableRedis fails every command at once.
func unreachableRedis() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 20 * time.Millisecond,
		MaxRetries:  -1,
		PoolSize:    1,
	})
}

// A failed generation is logged once, under the request that started
// it (even after that request has gone), and counted.
func TestRefreshFailureIsLoggedAndCounted(t *testing.T) {
	// Written on the generation's goroutine, read once its result is in.
	var logs syncBuffer
	log := slog.New(obs.NewContextHandler(slog.NewJSONHandler(&logs, nil)))
	metrics := obs.NewMetrics()
	s := NewService(nil, unreachableRedis(), log, metrics, "", "",
		time.Hour, 24*time.Hour, "test", storefront.NewSite("el"))

	ctx := obs.WithRequestID(
		obs.WithTenantSlot(t.Context()), "req-98")
	obs.SetTenant(ctx, "demostore")
	ctx, cancel := context.WithCancel(ctx)
	cancel()

	res := <-s.refresh(ctx, demoTenant())
	require.Error(t, res.Err)
	require.NotErrorIs(t, res.Err, context.Canceled,
		"the generation is detached from its request")

	lines := logLines(t, &logs, "feed generation failed")
	require.Len(t, lines, 1, logs.String())
	failed := lines[0]
	assert.Equal(t, "ERROR", failed["level"])
	assert.Equal(t, "req-98", failed[obs.KeyRequestID])
	assert.Equal(t, "demostore", failed[obs.KeyTenant])
	assert.Equal(t, res.Err.Error(), failed["error"])

	assert.InDelta(t, 1, counterValue(t, metrics,
		"gateway_feed_generation_failures_total"), 0)
}

// Every line a sweep logs names the store and the request that started
// it, the Django client's own included, though that request has gone:
// the sweep runs on the request's context, detached from its end.
func TestASweepsDjangoLinesNameTheStoreAndRequest(t *testing.T) {
	var logs syncBuffer
	log := slog.New(obs.NewContextHandler(slog.NewJSONHandler(&logs, nil)))
	// Django drops every connection: an outage, logged by the client.
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
	t.Cleanup(srv.Close)
	dj := django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		time.Second, log, obs.NewMetrics())
	_, rdb := newMemRedis(map[string]string{})
	s := feedService(dj, rdb, &logs)

	ctx := obs.WithRequestID(
		obs.WithTenantSlot(t.Context()), "req-184")
	obs.SetTenant(ctx, "demostore")
	ctx, cancel := context.WithCancel(ctx)
	cancel()

	require.Error(t, (<-s.refresh(ctx, demoTenant())).Err)

	for _, msg := range []string{
		"django request failed", "feed generation failed",
	} {
		lines := logLines(t, &logs, msg)
		require.NotEmpty(t, lines, logs.String())
		for _, line := range lines {
			assert.Equal(t, "req-184", line[obs.KeyRequestID], msg)
			assert.Equal(t, "demostore", line[obs.KeyTenant], msg)
		}
	}
}

// A generation stores each document as one gzip member written as the
// catalogue arrived, whose header and ISIZE the read path accepts and
// whose metadata are the document's: its length, and the weak tag of
// its SHA-256.
func TestGenerationStoresEachDocumentWithItsMetadata(t *testing.T) {
	m, rdb := newMemRedis(map[string]string{})
	s := feedService(storeCatalog(t, 3), rdb, io.Discard)
	store := &tenant.Tenant{
		SchemaName: "demostore", StoreName: "Demo Store",
		DefaultLocale: "el", DefaultCurrency: "EUR",
		Domain: "demo.example.test",
	}
	require.NoError(t, (<-s.refresh(t.Context(), store)).Err)

	docs := map[string][]byte{}
	for _, format := range formats {
		gz, ok := m.get(dataKey("demostore", format))
		require.True(t, ok, format)
		rawMeta, ok := m.get(metaKey("demostore", format))
		require.True(t, ok, format)
		meta, ok := s.decodeMeta(rawMeta)
		require.True(t, ok, format)

		require.NoError(t, intact([]byte(gz), meta.Size), format)
		var doc bytes.Buffer
		require.NoError(t, decode([]byte(gz), meta.Size, &doc), format)
		sum := sha256.Sum256(doc.Bytes())
		assert.Equal(t, `W/"`+hex.EncodeToString(sum[:16])+`"`, meta.ETag)
		docs[format] = doc.Bytes()
	}

	var rss struct {
		Items []struct {
			ID string `xml:"http://base.google.com/ns/1.0 id"`
		} `xml:"channel>item"`
	}
	require.NoError(t, xml.Unmarshal(docs[formatRSS], &rss))
	require.Len(t, rss.Items, 3)
	for i, item := range rss.Items {
		assert.Equal(t, strconv.Itoa(i+1), item.ID, "in catalogue order")
	}

	var acp any
	require.NoError(t, json.Unmarshal(docs[formatACP], &acp))
	require.NoError(t, validateACP(t, "ProductsResponse", acp))
	products, _ := acp.(map[string]any)["products"].([]any)
	assert.Len(t, products, 3)
}

// brandCatalog serves an empty category tree and one page of three
// products: one with a brand, one without a brand but with a GTIN and an
// MPN, and one with neither, which the store declares to have no
// identifiers. The first omits hasNoIdentifiers, as a Django without the
// field does. It counts the catalogue pages it serves.
func brandCatalog(t *testing.T, pages *atomic.Int32) *django.Client {
	t.Helper()
	product := func(id int, extra string) string {
		return fmt.Sprintf(`{"id":%d,"translations":{"el":{"name":"P"}},`+
			`"slug":"p","category":1,"effectivePrice":1.24,`+
			`"priorPrice":null,"announcedDiscountPercent":null,"stock":1,`+
			`"active":true,"mainImagePath":"m.jpg"%s}`, id, extra)
	}
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/product/category/all") {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			pages.Add(1)
			_, _ = fmt.Fprintf(w, `{"links":{"next":null,"previous":null},`+
				`"count":3,"totalPages":1,"pageSize":3,"page":1,`+
				`"results":[%s,%s,%s]}`,
				product(1, `,"brandName":"Spigen"`),
				product(2, `,"gtin":"5901234123457","mpn":"WS-20",`+
					`"hasNoIdentifiers":false`),
				product(3, `,"hasNoIdentifiers":true`))
		}))
	t.Cleanup(srv.Close)
	return django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		5*time.Second, discard, obs.NewMetrics())
}

// One generation, one catalogue sweep, stores every format, and
// google.xml differs from meta.xml and tiktok.xml only in g:brand (the
// store's name for the two products without a brand on Meta and TikTok,
// nothing on Google) and in g:identifier_exists, which only Google's has.
func TestGoogleFeedDiffersOnlyInIdentifiers(t *testing.T) {
	var pages atomic.Int32
	m, rdb := newMemRedis(map[string]string{})
	s := feedService(brandCatalog(t, &pages), rdb, io.Discard)
	store := &tenant.Tenant{
		SchemaName: "demostore", StoreName: "Demo Store",
		DefaultLocale: "el", DefaultCurrency: "EUR",
		Domain: "demo.example.test",
	}
	ctx := tenant.NewContext(t.Context(), store)
	bodies := map[string]string{}
	for _, kind := range []string{KindGoogle, KindMeta, KindTikTok} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet,
			"/feeds/"+kind+".xml", nil)
		rec := httptest.NewRecorder()
		s.Handler(kind).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, kind)
		bodies[kind] = rec.Body.String()
	}
	assert.EqualValues(t, 1, pages.Load(), "one sweep renders every format")
	for _, format := range formats {
		_, ok := m.get(dataKey("demostore", format))
		assert.True(t, ok, format)
		_, ok = m.get(metaKey("demostore", format))
		assert.True(t, ok, format)
	}

	assert.Equal(t, bodies[KindMeta], bodies[KindTikTok])
	const storeBrand = "\n      <g:brand>Demo Store</g:brand>"
	assert.Equal(t, 2, strings.Count(bodies[KindMeta], storeBrand))
	const noIdentifiers = "\n      <g:identifier_exists>no</g:identifier_exists>"
	assert.Equal(t, 1, strings.Count(bodies[KindGoogle], noIdentifiers))
	assert.Equal(t, strings.ReplaceAll(bodies[KindMeta], storeBrand, ""),
		strings.ReplaceAll(bodies[KindGoogle], noIdentifiers, ""))
	assert.Equal(t, 1, strings.Count(bodies[KindGoogle], "<g:brand>"))
	assert.Contains(t, bodies[KindGoogle], "<g:brand>Spigen</g:brand>")
}

// Only the product the store declares to have no identifiers says so, and
// only on Google's document: one whose flag is false or absent gets no
// element. Meta counts the brand its document always carries as an
// identifier, and TikTok's and ACP's have no such field.
func TestFeedsStateThatAProductHasNoIdentifiers(t *testing.T) {
	var pages atomic.Int32
	_, rdb := newMemRedis(map[string]string{})
	s := feedService(brandCatalog(t, &pages), rdb, io.Discard)
	ctx := tenant.NewContext(t.Context(), &tenant.Tenant{
		SchemaName: "demostore", StoreName: "Demo Store",
		DefaultLocale: "el", DefaultCurrency: "EUR",
		Domain: "demo.example.test",
	})
	get := func(kind, file string) string {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet,
			"/feeds/"+file, nil)
		rec := httptest.NewRecorder()
		s.Handler(kind).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, kind)
		return rec.Body.String()
	}

	for _, kind := range []string{KindGoogle, KindMeta, KindTikTok} {
		var doc struct {
			Items []struct {
				ID               string   `xml:"http://base.google.com/ns/1.0 id"`
				IdentifierExists []string `xml:"http://base.google.com/ns/1.0 identifier_exists"`
			} `xml:"channel>item"`
		}
		require.NoError(t, xml.Unmarshal([]byte(get(kind, kind+".xml")), &doc))
		want := map[string][]string{"1": nil, "2": nil, "3": nil}
		if kind == KindGoogle {
			want["3"] = []string{"no"}
		}
		got := map[string][]string{}
		for _, item := range doc.Items {
			got[item.ID] = item.IdentifierExists
		}
		assert.Equal(t, want, got, kind)
	}
	assert.NotContains(t, get(KindACP, "acp.json"), "identifier")
}

// Invalidate drops every format's blob and metadata, and the failure
// mark.
func TestInvalidateDropsEveryFormat(t *testing.T) {
	vals := map[string]string{failedKey("demostore"): "1"}
	for _, format := range formats {
		vals[dataKey("demostore", format)] = "gz"
		vals[metaKey("demostore", format)] = "{}"
	}
	require.Contains(t, vals, dataKey("demostore", formatOf(KindGoogle)))
	m, rdb := newMemRedis(vals)
	s := feedService(nil, rdb, io.Discard)
	removed, err := s.Invalidate(t.Context(), "demostore")
	require.NoError(t, err)
	assert.EqualValues(t, len(formats)*2+1, removed)
	m.mu.Lock()
	defer m.mu.Unlock()
	assert.Empty(t, m.vals)
}

func counterValue(t *testing.T, m *obs.Metrics, name string) float64 {
	t.Helper()
	families, err := m.Registry.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			require.Len(t, f.GetMetric(), 1)
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not registered", name)
	return 0
}
