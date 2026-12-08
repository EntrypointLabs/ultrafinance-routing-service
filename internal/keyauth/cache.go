// A small in-process cache with a time to live per entry and a fixed size limit. When full it drops expired entries,
// at most once a second, and otherwise one arbitrary entry, so a flood of new keys can never grow it without bound.

package keyauth

import (
	"sync"
	"time"
)

// sweepEvery is the shortest gap between two passes that drop expired entries from a full cache.
const sweepEvery = time.Second

// cacheEntry is one cached value and when it stops being valid.
type cacheEntry[V any] struct {
	val     V
	expires time.Time
}

// ttlCache holds at most max values, each until its own expiry.
type ttlCache[V any] struct {
	mu        sync.Mutex
	max       int
	items     map[string]cacheEntry[V]
	nextSweep time.Time
}

// newTTLCache returns an empty cache that holds at most max entries.
func newTTLCache[V any](max int) *ttlCache[V] {
	return &ttlCache[V]{max: max, items: make(map[string]cacheEntry[V], min(max, 1024))}
}

// get returns the value under key while it is still valid.
func (c *ttlCache[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok || !time.Now().Before(e.expires) {
		var zero V
		return zero, false
	}
	return e.val, true
}

// put stores v under key for ttl, making room first when the cache is full.
func (c *ttlCache[V]) put(key string, v V, ttl time.Duration) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[key]; !ok && len(c.items) >= c.max {
		c.makeRoom(now)
	}
	c.items[key] = cacheEntry[V]{val: v, expires: now.Add(ttl)}
}

// makeRoom drops expired entries when a sweep is due, and one arbitrary entry when that freed nothing.
func (c *ttlCache[V]) makeRoom(now time.Time) {
	if !now.Before(c.nextSweep) {
		c.nextSweep = now.Add(sweepEvery)
		for k, e := range c.items {
			if !now.Before(e.expires) {
				delete(c.items, k)
			}
		}
	}
	for k := range c.items {
		if len(c.items) < c.max {
			return
		}
		delete(c.items, k)
	}
}
