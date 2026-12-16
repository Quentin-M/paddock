package ttlcache

import (
	"container/list"
	"sync"
	"time"
)

// Stats holds cumulative lifetime counters for a Cache.
type Stats struct {
	Hits        uint64
	Misses      uint64
	Evictions   uint64
	Expirations uint64
}

type entry[K comparable, V any] struct {
	key       K
	val       V
	expiresAt time.Time
}

func (e *entry[K, V]) expired(now time.Time) bool {
	return !e.expiresAt.IsZero() && !now.Before(e.expiresAt)
}

// Cache is a concurrency-safe generic in-memory LRU cache with TTL expiration.
type Cache[K comparable, V any] struct {
	mu         sync.Mutex
	maxEntries int
	defaultTTL time.Duration
	now        func() time.Time
	items      map[K]*list.Element
	order      *list.List
	stats      Stats
}

// New constructs a Cache using time.Now.
func New[K comparable, V any](maxEntries int, defaultTTL time.Duration) *Cache[K, V] {
	return NewWithClock[K, V](maxEntries, defaultTTL, time.Now)
}

// NewWithClock constructs a Cache using now (or time.Now if nil).
func NewWithClock[K comparable, V any](maxEntries int, defaultTTL time.Duration, now func() time.Time) *Cache[K, V] {
	if now == nil {
		now = time.Now
	}
	return &Cache[K, V]{
		maxEntries: max(0, maxEntries),
		defaultTTL: max(0, defaultTTL),
		now:        now,
		items:      make(map[K]*list.Element),
		order:      list.New(),
	}
}

// Set stores key -> val using the default TTL.
func (c *Cache[K, V]) Set(key K, val V) { c.SetWithTTL(key, val, c.defaultTTL) }

// SetWithTTL stores key -> val with ttl (<= 0 means no expiration).
func (c *Cache[K, V]) SetWithTTL(key K, val V, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var exp time.Time
	if ttl > 0 {
		exp = c.now().Add(ttl)
	}
	if elem, ok := c.items[key]; ok {
		e := elem.Value.(*entry[K, V])
		e.val, e.expiresAt = val, exp
		c.order.MoveToFront(elem)
		return
	}
	if c.maxEntries > 0 && len(c.items) >= c.maxEntries {
		victim := c.order.Back()
		c.order.Remove(victim)
		delete(c.items, victim.Value.(*entry[K, V]).key)
		c.stats.Evictions++
	}
	c.items[key] = c.order.PushFront(&entry[K, V]{key: key, val: val, expiresAt: exp})
}

// Get returns the value for key, or the zero value and false if missing or expired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	elem, ok := c.items[key]
	if !ok {
		c.stats.Misses++
		return zero, false
	}
	e := elem.Value.(*entry[K, V])
	if e.expired(c.now()) {
		c.order.Remove(elem)
		delete(c.items, key)
		c.stats.Expirations++
		c.stats.Misses++
		return zero, false
	}
	c.order.MoveToFront(elem)
	c.stats.Hits++
	return e.val, true
}

// Delete removes key and reports whether a non-expired entry was removed.
func (c *Cache[K, V]) Delete(key K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return false
	}
	e := elem.Value.(*entry[K, V])
	c.order.Remove(elem)
	delete(c.items, key)
	if e.expired(c.now()) {
		c.stats.Expirations++
		return false
	}
	return true
}

// Len returns the number of entries currently stored in the cache.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// PurgeExpired removes all expired entries and returns the count removed.
func (c *Cache[K, V]) PurgeExpired() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	removed := 0
	for k, elem := range c.items {
		if elem.Value.(*entry[K, V]).expired(now) {
			c.order.Remove(elem)
			delete(c.items, k)
			removed++
		}
	}
	c.stats.Expirations += uint64(removed)
	return removed
}

// Clear removes all entries without resetting lifetime stats.
func (c *Cache[K, V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.items)
	c.order.Init()
}

// Stats returns cumulative lifetime cache counters.
func (c *Cache[K, V]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}
