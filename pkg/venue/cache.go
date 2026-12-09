// Cache keeps one slow-to-load value, such as a market list or price table. Callers that arrive while a load runs
// share it, and an out-of-date value is served while a single refresh runs in the background. A failed refresh keeps
// the old value and waits a full time to live before the next try; only the first load can fail callers. GetFresh adds a max age for values that must not be trusted
// once old: past it, the caller starts a refresh if none runs, waits for it and fails with ErrUpstream if the value is
// still too old.

package venue

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// DefaultPriceMaxAge is how old a cached price may be when VENUE_PRICE_MAX_AGE is not set.
const DefaultPriceMaxAge = 60 * time.Second

// Cache holds one value loaded by a function and refreshes it after a time to live.
type Cache[T any] struct {
	ttl     time.Duration
	load    func(ctx context.Context) (T, error)
	onStale func(error)
	mu      sync.Mutex
	val     T
	loaded  bool
	fetched time.Time
	loadAt  time.Time
	running *cacheLoad[T]
}

// cacheLoad tracks one running load so other callers can wait for it.
type cacheLoad[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// NewCache creates a cache that loads with load, keeps values for ttl and reports failed refreshes to onStale.
func NewCache[T any](ttl time.Duration, load func(ctx context.Context) (T, error), onStale func(error)) *Cache[T] {
	return &Cache[T]{ttl: ttl, load: load, onStale: onStale}
}

// Get returns the cached value, starting a refresh when it is out of date and waiting only for the first load.
func (c *Cache[T]) Get(ctx context.Context) (T, error) {
	c.mu.Lock()
	if c.loaded && time.Since(c.fetched) < c.ttl {
		v := c.val
		c.mu.Unlock()
		return v, nil
	}
	run := c.start(ctx)
	if c.loaded {
		v := c.val
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	select {
	case <-run.done:
		return run.val, run.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// start returns the load that is running, starting one when none is; the caller holds the lock.
func (c *Cache[T]) start(ctx context.Context) *cacheLoad[T] {
	if c.running == nil {
		c.running = &cacheLoad[T]{done: make(chan struct{})}
		go c.refresh(context.WithoutCancel(ctx), c.running)
	}
	return c.running
}

// GetFresh returns the cached value like Get, but refuses with ErrUpstream a value loaded more than maxAge ago, after
// waiting for any refresh already running to finish.
func (c *Cache[T]) GetFresh(ctx context.Context, maxAge time.Duration) (T, error) {
	var zero T
	v, err := c.Get(ctx)
	if err != nil {
		return zero, err
	}
	c.mu.Lock()
	age, run := time.Since(c.loadAt), c.running
	if age > maxAge {
		run = c.start(ctx)
	}
	c.mu.Unlock()
	if age <= maxAge {
		return v, nil
	}
	if run != nil {
		select {
		case <-run.done:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
		c.mu.Lock()
		v, age = c.val, time.Since(c.loadAt)
		c.mu.Unlock()
		if age <= maxAge {
			return v, nil
		}
	}
	return zero, fmt.Errorf("cached value is %s old, over the %s limit: %w", age.Round(time.Second), maxAge, ErrUpstream)
}

// Expire marks the cached value as out of date so the next Get starts a refresh.
func (c *Cache[T]) Expire() {
	c.mu.Lock()
	c.fetched = time.Time{}
	c.mu.Unlock()
}

// refresh runs one load and saves its value; a failed load keeps the old value and is not tried again until the time to live has passed.
func (c *Cache[T]) refresh(ctx context.Context, run *cacheLoad[T]) {
	v, err := c.load(ctx)
	c.mu.Lock()
	switch {
	case err == nil:
		now := time.Now()
		c.val, c.loaded, c.fetched, c.loadAt = v, true, now, now
	case c.loaded:
		c.fetched = time.Now()
		if c.onStale != nil {
			c.onStale(err)
		}
		err = nil
	}
	run.val, run.err = c.val, err
	c.running = nil
	c.mu.Unlock()
	close(run.done)
}
