package chat

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
)

const (
	// brandGuideTTL and maxCachedBrandGuides match the other per-store
	// in-memory caches in the gateway (adminmcp.catalogueCache and
	// adminmcp.actionCache).
	brandGuideTTL        = 5 * time.Minute
	maxCachedBrandGuides = 512
)

// BrandGuideClient reads a store's shoppers'-chat brand guide from Django.
// *django.Client satisfies it.
type BrandGuideClient interface {
	ChatBrandGuide(ctx context.Context, host string) (*django.ChatBrandGuide, error)
}

type cachedBrandGuide struct {
	guide   *django.ChatBrandGuide
	expires time.Time
}

// brandGuideCache holds one shoppers'-chat brand guide per store schema
// for brandGuideTTL, bounded at maxCachedBrandGuides. Concurrent fetches
// for one store share one request to Django, and an invalidation wins
// over a read already in flight (a fetch started before an invalidation
// does not store its result).
type brandGuideCache struct {
	client  BrandGuideClient
	ttl     time.Duration
	timeout time.Duration

	mu      sync.Mutex
	entries map[string]cachedBrandGuide
	drops   uint64
	flight  singleflight.Group
}

func newBrandGuideCache(
	client BrandGuideClient, timeout time.Duration,
) *brandGuideCache {
	if client == nil {
		return nil
	}
	return &brandGuideCache{
		client:  client,
		ttl:     brandGuideTTL,
		timeout: timeout,
		entries: map[string]cachedBrandGuide{},
	}
}

// get returns the store's cached brand guide or fetches it from Django.
// Errors are not cached so a transient outage recovers on the next turn;
// a disabled/unsaved guide (200 {"enabled": false}) is cached for ttl.
// Waiting is bounded by c.timeout (when positive) and ctx.
func (c *brandGuideCache) get(
	ctx context.Context, schema, host string,
) (*django.ChatBrandGuide, error) {
	if c == nil || c.client == nil {
		return nil, nil
	}
	c.mu.Lock()
	if e, ok := c.entries[schema]; ok && time.Now().Before(e.expires) {
		c.mu.Unlock()
		return e.guide, nil
	}
	startDrops := c.drops
	c.mu.Unlock()

	readCtx := ctx
	if c.timeout > 0 {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	key := fmt.Sprintf("%s\x00%d", schema, startDrops)
	ch := c.flight.DoChan(key, func() (any, error) {
		// Shared by every caller waiting on this store's fetch: one
		// shopper giving up must not fail another; the shutdown cut and
		// c.timeout still bound it.
		fetchCtx, stop := httpmw.UntilShutdown(context.WithoutCancel(ctx))
		defer stop()
		if c.timeout > 0 {
			var cancel context.CancelFunc
			fetchCtx, cancel = context.WithTimeout(fetchCtx, c.timeout)
			defer cancel()
		}
		guide, err := c.client.ChatBrandGuide(fetchCtx, host)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.drops == startDrops {
			if len(c.entries) >= maxCachedBrandGuides {
				c.entries = map[string]cachedBrandGuide{}
			}
			c.entries[schema] = cachedBrandGuide{
				guide:   guide,
				expires: time.Now().Add(c.ttl),
			}
		}
		c.mu.Unlock()
		return guide, nil
	})

	select {
	case <-readCtx.Done():
		return nil, readCtx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*django.ChatBrandGuide), nil
	}
}

// invalidate drops the cached brand guide for schema and prevents any
// fetch already in flight from storing its stale answer.
func (c *brandGuideCache) invalidate(schema string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, schema)
	c.drops++
	c.mu.Unlock()
}
