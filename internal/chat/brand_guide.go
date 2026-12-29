package chat

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

const (
	// brandGuideTTL and maxCachedBrandGuides match the other per-store
	// in-memory caches in the gateway (adminmcp.catalogueCache and
	// adminmcp.actionCache). The few minutes of the cache are the
	// behaviour: an edit takes effect once the entry expires.
	brandGuideTTL        = 5 * time.Minute
	brandGuideFailTTL    = time.Minute
	maxCachedBrandGuides = 512
)

// BrandGuideClient reads a store's shoppers'-chat brand guide from Django.
// *django.Client satisfies it.
type BrandGuideClient interface {
	ChatBrandGuide(ctx context.Context, host string) (*django.ChatBrandGuide, error)
}

type brandGuideKey struct {
	schema string
	host   string
}

type cachedBrandGuide struct {
	guide   *django.ChatBrandGuide
	failed  bool
	expires time.Time
}

// brandGuideCache holds one shoppers'-chat brand guide per (schema, host)
// for brandGuideTTL, bounded at maxCachedBrandGuides. Concurrent fetches
// for one store share one request to Django, and a failed read is
// remembered for brandGuideFailTTL so a hanging or failing Django is
// probed once per window rather than delaying every chat turn.
type brandGuideCache struct {
	client  BrandGuideClient
	ttl     time.Duration
	failTTL time.Duration
	timeout time.Duration
	log     *slog.Logger

	mu      sync.Mutex
	entries map[brandGuideKey]cachedBrandGuide
	flight  singleflight.Group
}

func newBrandGuideCache(
	client BrandGuideClient, timeout time.Duration, log *slog.Logger,
) *brandGuideCache {
	if client == nil {
		return nil
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &brandGuideCache{
		client:  client,
		ttl:     brandGuideTTL,
		failTTL: brandGuideFailTTL,
		timeout: timeout,
		log:     log,
		entries: map[brandGuideKey]cachedBrandGuide{},
	}
}

// get returns the store's cached brand guide or fetches it from Django.
// A disabled/unsaved guide (200 {"enabled": false}) is cached for ttl.
// A failed read is remembered for failTTL and logged once at warn, so
// subsequent turns skip Django until the window expires. Waiting is
// bounded by c.timeout (when positive) and ctx.
func (c *brandGuideCache) get(
	ctx context.Context, schema, host string,
) *django.ChatBrandGuide {
	if c == nil || c.client == nil {
		return nil
	}
	key := brandGuideKey{schema: schema, host: host}
	if guide, hit := c.lookup(key); hit {
		return guide
	}

	detached := context.WithoutCancel(ctx)
	sfKey := schema + "\x00" + host
	ch := c.flight.DoChan(sfKey, func() (_ any, err error) {
		defer obs.Recover(detached, c.log, "chat: brand guide", &err)
		if guide, hit := c.lookup(key); hit {
			return guide, nil
		}
		// Shared by every caller waiting on this store's fetch: one
		// shopper giving up must not fail another; the shutdown cut and
		// c.timeout still bound it.
		fetchCtx, stop := httpmw.UntilShutdown(detached)
		defer stop()
		if c.timeout > 0 {
			var cancel context.CancelFunc
			fetchCtx, cancel = context.WithTimeout(fetchCtx, c.timeout)
			defer cancel()
		}
		guide, err := c.client.ChatBrandGuide(fetchCtx, host)
		if err != nil {
			if !errors.Is(context.Cause(fetchCtx), httpmw.ErrShuttingDown) {
				c.store(key, cachedBrandGuide{
					failed:  true,
					expires: time.Now().Add(c.failTTL),
				})
				c.log.WarnContext(detached, "chat brand guide read failed",
					slog.String("error", err.Error()))
			}
			return nil, err
		}
		c.store(key, cachedBrandGuide{
			guide:   guide,
			expires: time.Now().Add(c.ttl),
		})
		return guide, nil
	})

	select {
	case <-ctx.Done():
		return nil
	case res := <-ch:
		if res.Err != nil || res.Val == nil {
			return nil
		}
		return res.Val.(*django.ChatBrandGuide)
	}
}

func (c *brandGuideCache) lookup(
	key brandGuideKey,
) (*django.ChatBrandGuide, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !time.Now().Before(e.expires) {
		return nil, false
	}
	if e.failed {
		return nil, true
	}
	return e.guide, true
}

func (c *brandGuideCache) store(key brandGuideKey, entry cachedBrandGuide) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxCachedBrandGuides {
		c.entries = map[brandGuideKey]cachedBrandGuide{}
	}
	c.entries[key] = entry
}
