package ttlcache

import (
	"sync"
	"time"

	"ttlcache/internal/clock"
	"ttlcache/internal/evict"
	"ttlcache/internal/metrics"
)

// cacheRecord represents a single key-value payload paired with its expiration
// metadata inside a storageBackend implementation.
type cacheRecord[V any] struct {
	value     V
	expiresAt time.Time
	createdAt time.Time
	accesses  uint64
}

func (r *cacheRecord[V]) isExpired(now time.Time) bool {
	if r == nil || r.expiresAt.IsZero() {
		return false
	}
	return !now.Before(r.expiresAt)
}

// storageBackend defines the internal contract for key-value persistence
// engines used behind Cache.
type storageBackend[K comparable, V any] interface {
	put(key K, val V, ttl time.Duration) error
	get(key K) (V, bool, error)
	remove(key K) (bool, error)
	count() int
	purgeExpired() int
	clearAll()
	snapshot() metrics.Snapshot
}

// memoryBackend implements storageBackend on top of a Go map coordinated with
// a pluggable eviction policy, clock adapter, and metrics collector.
type memoryBackend[K comparable, V any] struct {
	cfg     cacheConfig
	clock   *clock.Adapter
	policy  evict.Policy[K]
	metrics metrics.Collector
	records map[K]*cacheRecord[V]
	closed  bool
}

func newMemoryBackend[K comparable, V any](cfg cacheConfig) (*memoryBackend[K, V], error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	policy, err := evict.NewPolicy[K](cfg.strategy)
	if err != nil {
		return nil, wrapError("init-policy", err)
	}
	collector := cfg.metricsCollector
	if !cfg.enableMetrics {
		collector = metrics.NewNopCollector()
	}
	return &memoryBackend[K, V]{
		cfg:     cfg,
		clock:   clock.NewAdapter(cfg.clockProvider),
		policy:  policy,
		metrics: collector,
		records: make(map[K]*cacheRecord[V]),
	}, nil
}

func (b *memoryBackend[K, V]) ensureOpen() error {
	if b == nil {
		return wrapError("backend", errBackendUnavailable)
	}
	if b.closed {
		return wrapError("backend", errCacheClosed)
	}
	return nil
}

func (b *memoryBackend[K, V]) put(key K, val V, ttl time.Duration) error {
	if err := b.ensureOpen(); err != nil {
		return err
	}
	now := b.clock.Now()
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}
	if existing, ok := b.records[key]; ok {
		existing.value = val
		existing.expiresAt = expiresAt
		existing.accesses++
		b.policy.RecordInsert(key)
		return nil
	}
	if b.cfg.maxEntries > 0 && len(b.records) >= b.cfg.maxEntries {
		b.evictOne()
	}
	b.records[key] = &cacheRecord[V]{
		value:     val,
		expiresAt: expiresAt,
		createdAt: now,
		accesses:  1,
	}
	b.policy.RecordInsert(key)
	return nil
}

func (b *memoryBackend[K, V]) evictOne() {
	victim, ok := b.policy.EvictVictim()
	if !ok {
		return
	}
	if _, exists := b.records[victim]; exists {
		delete(b.records, victim)
		b.metrics.RecordEviction()
	}
}

func (b *memoryBackend[K, V]) get(key K) (V, bool, error) {
	var zero V
	if err := b.ensureOpen(); err != nil {
		return zero, false, err
	}
	rec, ok := b.records[key]
	if !ok {
		b.metrics.RecordMiss()
		return zero, false, nil
	}
	now := b.clock.Now()
	if rec.isExpired(now) {
		delete(b.records, key)
		b.policy.RecordDelete(key)
		b.metrics.RecordExpiration()
		b.metrics.RecordMiss()
		return zero, false, nil
	}
	rec.accesses++
	b.policy.RecordAccess(key)
	b.metrics.RecordHit()
	return rec.value, true, nil
}

func (b *memoryBackend[K, V]) remove(key K) (bool, error) {
	if err := b.ensureOpen(); err != nil {
		return false, err
	}
	rec, ok := b.records[key]
	if !ok {
		return false, nil
	}
	now := b.clock.Now()
	delete(b.records, key)
	b.policy.RecordDelete(key)
	if rec.isExpired(now) {
		b.metrics.RecordExpiration()
		return false, nil
	}
	return true, nil
}

func (b *memoryBackend[K, V]) count() int {
	if b == nil {
		return 0
	}
	return len(b.records)
}

func (b *memoryBackend[K, V]) purgeExpired() int {
	if b == nil || len(b.records) == 0 {
		return 0
	}
	now := b.clock.Now()
	removed := 0
	for key, rec := range b.records {
		if rec.isExpired(now) {
			delete(b.records, key)
			b.policy.RecordDelete(key)
			b.metrics.RecordExpiration()
			removed++
		}
	}
	return removed
}

func (b *memoryBackend[K, V]) clearAll() {
	if b == nil {
		return
	}
	clear(b.records)
	b.policy.Reset()
}

func (b *memoryBackend[K, V]) snapshot() metrics.Snapshot {
	if b == nil || b.metrics == nil {
		return metrics.Snapshot{}
	}
	return b.metrics.Snapshot()
}

// synchronizedBackend wraps any storageBackend with a mutual exclusion lock so
// concurrent callers can share a backend safely.
type synchronizedBackend[K comparable, V any] struct {
	mu    sync.Mutex
	inner storageBackend[K, V]
}

func newSynchronizedBackend[K comparable, V any](inner storageBackend[K, V]) *synchronizedBackend[K, V] {
	return &synchronizedBackend[K, V]{inner: inner}
}

func (s *synchronizedBackend[K, V]) put(key K, val V, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.put(key, val, ttl)
}

func (s *synchronizedBackend[K, V]) get(key K) (V, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.get(key)
}

func (s *synchronizedBackend[K, V]) remove(key K) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.remove(key)
}

func (s *synchronizedBackend[K, V]) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.count()
}

func (s *synchronizedBackend[K, V]) purgeExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.purgeExpired()
}

func (s *synchronizedBackend[K, V]) clearAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.clearAll()
}

func (s *synchronizedBackend[K, V]) snapshot() metrics.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.snapshot()
}

// instrumentedBackend decorates a storageBackend with optional lifecycle
// hooks and defensive nil-receiver handling.
type instrumentedBackend[K comparable, V any] struct {
	delegate storageBackend[K, V]
	label    string
}

func newInstrumentedBackend[K comparable, V any](delegate storageBackend[K, V], label string) *instrumentedBackend[K, V] {
	return &instrumentedBackend[K, V]{
		delegate: delegate,
		label:    label,
	}
}

func (i *instrumentedBackend[K, V]) put(key K, val V, ttl time.Duration) error {
	if i == nil || i.delegate == nil {
		return wrapError("put", errBackendUnavailable)
	}
	return i.delegate.put(key, val, ttl)
}

func (i *instrumentedBackend[K, V]) get(key K) (V, bool, error) {
	var zero V
	if i == nil || i.delegate == nil {
		return zero, false, wrapError("get", errBackendUnavailable)
	}
	return i.delegate.get(key)
}

func (i *instrumentedBackend[K, V]) remove(key K) (bool, error) {
	if i == nil || i.delegate == nil {
		return false, wrapError("remove", errBackendUnavailable)
	}
	return i.delegate.remove(key)
}

func (i *instrumentedBackend[K, V]) count() int {
	if i == nil || i.delegate == nil {
		return 0
	}
	return i.delegate.count()
}

func (i *instrumentedBackend[K, V]) purgeExpired() int {
	if i == nil || i.delegate == nil {
		return 0
	}
	return i.delegate.purgeExpired()
}

func (i *instrumentedBackend[K, V]) clearAll() {
	if i == nil || i.delegate == nil {
		return
	}
	i.delegate.clearAll()
}

func (i *instrumentedBackend[K, V]) snapshot() metrics.Snapshot {
	if i == nil || i.delegate == nil {
		return metrics.Snapshot{}
	}
	return i.delegate.snapshot()
}
