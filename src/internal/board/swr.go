package board

import (
	"context"
	"errors"
	"sync"
	"time"
)

// swr is a small stale-while-revalidate cache: once a key has a value it is
// answered at once, and refreshed in the background when older than ttl, so
// page loads (and the 30 s auto-refresh) never wait for PagerDuty and the
// page doesn't jump while something reloads.

var errNotCached = errors.New("not cached yet")

const swrRefreshTimeout = 30 * time.Second

type swrEntry[T any] struct {
	at         time.Time
	v          T
	err        error
	ok         bool // v came from a successful fetch
	refreshing bool
}

type swr[T any] struct {
	ttl, errTTL time.Duration
	now         func() time.Time

	mu sync.Mutex
	m  map[string]*swrEntry[T]
}

func newSWR[T any](ttl, errTTL time.Duration) *swr[T] {
	return &swr[T]{ttl: ttl, errTTL: errTTL, now: time.Now, m: map[string]*swrEntry[T]{}}
}

// get returns the cached value for key. Stale values are returned too, with
// a background refresh started. With nothing cached: cachedOnly returns
// errNotCached, otherwise fetch runs now.
func (c *swr[T]) get(ctx context.Context, key string, cachedOnly bool, fetch func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	e := c.m[key]
	if e != nil {
		ttl := c.ttl
		if !e.ok {
			ttl = c.errTTL
		}
		if c.now().Sub(e.at) >= ttl && !e.refreshing {
			e.refreshing = true
			go c.refresh(key, fetch)
		}
		v, err := e.v, e.err
		c.mu.Unlock()
		return v, err
	}
	c.mu.Unlock()
	if cachedOnly {
		var zero T
		return zero, errNotCached
	}
	v, err := fetch(ctx)
	c.store(key, v, err)
	return v, err
}

func (c *swr[T]) refresh(key string, fetch func(context.Context) (T, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), swrRefreshTimeout)
	defer cancel()
	v, err := fetch(ctx)
	c.store(key, v, err)
}

// store keeps a result. A failed refresh keeps the last good value (shown
// on, retried after errTTL); interrupted fetches aren't stored at all.
func (c *swr[T]) store(key string, v T, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[key]
	if interrupted(err) {
		if e != nil {
			e.refreshing = false
		}
		return
	}
	now := c.now()
	if err != nil && e != nil && e.ok {
		e.at = now.Add(c.errTTL - c.ttl) // retry after errTTL
		e.refreshing = false
		return
	}
	for k, old := range c.m { // forget keys nobody has asked for in a while
		if now.Sub(old.at) > 20*c.ttl {
			delete(c.m, k)
		}
	}
	c.m[key] = &swrEntry[T]{at: now, v: v, err: err, ok: err == nil}
}

// interrupted errors say nothing about PagerDuty (we gave up waiting), so
// they aren't cached: the next request asks again.
func interrupted(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
