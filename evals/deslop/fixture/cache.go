// Package ttlcache implements a concurrency-safe, generic in-memory LRU cache
// with per-entry and default time-to-live (TTL) expiration support.
//
// Architecture overview:
//   - cache.go exposes the public facade (Cache, Stats, New, NewWithClock) and
//     delegates construction to an internal factory pipeline.
//   - options.go models functional options and configuration validation.
//   - store.go layers a memoryBackend inside synchronizedBackend and
//     instrumentedBackend decorators.
//   - internal/evict supplies pluggable eviction strategies (LRU, FIFO, LFU).
//   - internal/clock supplies pluggable clock providers and a named registry.
//   - internal/metrics supplies atomic and no-op telemetry collectors.
package ttlcache

import (
	"time"

	"ttlcache/internal/clock"
	"ttlcache/internal/evict"
	"ttlcache/internal/metrics"
)

// Stats holds cumulative lifetime counters for a Cache instance.
type Stats struct {
	Hits        uint64
	Misses      uint64
	Evictions   uint64
	Expirations uint64
}

// Cache is a concurrency-safe generic in-memory cache with optional capacity
// bounds (LRU eviction) and TTL expiration.
type Cache[K comparable, V any] struct {
	backend    storageBackend[K, V]
	defaultTTL time.Duration
	maxEntries int
	strategy   evict.StrategyKind
	label      string
}

// cacheFactory encapsulates multi-stage assembly of a Cache instance from
// functional options, handling validation, backend creation, synchronization,
// and instrumentation layering.
type cacheFactory[K comparable, V any] struct {
	opts []option
}

func newCacheFactory[K comparable, V any](opts ...option) *cacheFactory[K, V] {
	return &cacheFactory[K, V]{opts: opts}
}

func (f *cacheFactory[K, V]) build() (*Cache[K, V], error) {
	cfg := defaultConfig()
	for _, opt := range f.opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	raw, err := newMemoryBackend[K, V](cfg)
	if err != nil {
		return nil, err
	}
	synced := newSynchronizedBackend[K, V](raw)
	wrapped := newInstrumentedBackend[K, V](synced, cfg.name)
	return &Cache[K, V]{
		backend:    wrapped,
		defaultTTL: cfg.defaultTTL,
		maxEntries: cfg.maxEntries,
		strategy:   cfg.strategy,
		label:      cfg.name,
	}, nil
}

// New constructs a Cache using the system wall clock.
// If maxEntries <= 0, the cache has no entry-count limit.
// If defaultTTL <= 0, entries inserted with Set do not expire by default.
func New[K comparable, V any](maxEntries int, defaultTTL time.Duration) *Cache[K, V] {
	return NewWithClock[K, V](maxEntries, defaultTTL, time.Now)
}

// NewWithClock constructs a Cache using the provided clock function.
// If now is nil, time.Now is used.
// If maxEntries <= 0, the cache has no entry-count limit.
// If defaultTTL <= 0, entries inserted with Set do not expire by default.
func NewWithClock[K comparable, V any](maxEntries int, defaultTTL time.Duration, now func() time.Time) *Cache[K, V] {
	var provider clock.Provider
	if now == nil {
		if resolved, err := clock.DefaultRegistry.Resolve("system"); err == nil {
			provider = resolved
		} else {
			provider = clock.NewSystemClock()
		}
	} else {
		provider = clock.NewFuncClock(now)
	}

	factory := newCacheFactory[K, V](
		withMaxEntries(maxEntries),
		withDefaultTTL(defaultTTL),
		withClockProvider(provider),
		withStrategy(evict.StrategyLRU),
		withMetricsCollector(metrics.NewAtomicCollector()),
		withMetricsEnabled(true),
		withStrictMode(false),
		withShardCount(1),
		withCleanupInterval(0),
		withMaxMemoryBytes(0),
		withName("ttlcache"),
	)
	cache, err := factory.build()
	if err != nil {
		// Unreachable with non-strict default options, retained as a fallback
		// guard in case factory validation is extended in the future.
		panic(err)
	}
	return cache
}

// Set stores key -> val using the cache's default TTL.
func (c *Cache[K, V]) Set(key K, val V) {
	c.SetWithTTL(key, val, c.defaultTTL)
}

// SetWithTTL stores key -> val with an explicit TTL.
// If ttl <= 0, the entry does not expire.
// When inserting a new key at capacity (maxEntries > 0), the least-recently-used
// entry is evicted.
func (c *Cache[K, V]) SetWithTTL(key K, val V, ttl time.Duration) {
	if err := c.backend.put(key, val, ttl); err != nil {
		// Backend errors only occur on closed or uninitialized backends.
		return
	}
}

// Get retrieves the value associated with key.
// If the key is missing or expired, it returns the zero value and false.
// Expired entries encountered on Get are removed and counted as both an
// expiration and a miss.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	val, ok, err := c.backend.get(key)
	if err != nil {
		var zero V
		return zero, false
	}
	return val, ok
}

// Delete removes key from the cache and reports whether a non-expired entry
// was removed. If an expired entry is found, it is removed, counted as an
// expiration, and Delete returns false.
func (c *Cache[K, V]) Delete(key K) bool {
	removed, err := c.backend.remove(key)
	if err != nil {
		return false
	}
	return removed
}

// Len returns the number of entries currently stored in the cache, including
// any expired entries that have not yet been purged.
func (c *Cache[K, V]) Len() int {
	return c.backend.count()
}

// PurgeExpired removes all expired entries currently stored in the cache,
// counts them as expirations, and returns the number of entries removed.
func (c *Cache[K, V]) PurgeExpired() int {
	return c.backend.purgeExpired()
}

// Clear removes all entries from the cache without resetting lifetime Stats.
func (c *Cache[K, V]) Clear() {
	c.backend.clearAll()
}

// Stats returns a snapshot of the cache's cumulative lifetime counters.
func (c *Cache[K, V]) Stats() Stats {
	snap := c.backend.snapshot()
	return Stats{
		Hits:        snap.Hits,
		Misses:      snap.Misses,
		Evictions:   snap.Evictions,
		Expirations: snap.Expirations,
	}
}
