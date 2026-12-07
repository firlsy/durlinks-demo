package main

import (
	"sync"
	"time"
)

// ttlCache is a bounded, string-keyed cache with per-entry expiry. The three lookup caches
// in this server (GitHub About, page meta, site icons) differ only in value type, TTL and
// capacity, so one implementation keeps their expiry and eviction rules from drifting apart.
type ttlCache[V any] struct {
	mu  sync.Mutex
	m   map[string]ttlEntry[V]
	max int
	ttl func(V) time.Duration
}

type ttlEntry[V any] struct {
	val   V
	until time.Time
}

func newTTLCache[V any](max int, ttl func(V) time.Duration) *ttlCache[V] {
	return &ttlCache[V]{m: map[string]ttlEntry[V]{}, max: max, ttl: ttl}
}

func (c *ttlCache[V]) Get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.m[key]
	if !ok || time.Now().After(it.until) {
		var zero V
		return zero, false
	}
	return it.val, true
}

func (c *ttlCache[V]) Put(key string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A long-running instance must not grow without bound: drop expired entries first and
	// clear the map only when that is still not enough.
	if len(c.m) >= c.max {
		now := time.Now()
		for k, it := range c.m {
			if now.After(it.until) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= c.max {
			c.m = map[string]ttlEntry[V]{}
		}
	}
	c.m[key] = ttlEntry[V]{val: v, until: time.Now().Add(c.ttl(v))}
}

func (c *ttlCache[V]) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m = map[string]ttlEntry[V]{}
}
