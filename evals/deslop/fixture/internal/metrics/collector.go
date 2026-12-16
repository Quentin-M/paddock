// Package metrics provides pluggable telemetry collectors for cache hit, miss,
// eviction, and expiration counters.
package metrics

import "sync/atomic"

// Snapshot represents an immutable point-in-time view of cache counter totals.
type Snapshot struct {
	Hits        uint64
	Misses      uint64
	Evictions   uint64
	Expirations uint64
}

// Collector records cache lifecycle events and produces counter snapshots.
type Collector interface {
	RecordHit()
	RecordMiss()
	RecordEviction()
	RecordExpiration()
	Snapshot() Snapshot
	Reset()
}

// AtomicCollector tracks cache counters using lock-free atomic integers so
// telemetry can be read safely from any goroutine.
type AtomicCollector struct {
	hits        atomic.Uint64
	misses      atomic.Uint64
	evictions   atomic.Uint64
	expirations atomic.Uint64
}

// NewAtomicCollector constructs a zero-initialized AtomicCollector.
func NewAtomicCollector() *AtomicCollector {
	return &AtomicCollector{}
}

// RecordHit increments the hit counter by one.
func (c *AtomicCollector) RecordHit() {
	c.hits.Add(1)
}

// RecordMiss increments the miss counter by one.
func (c *AtomicCollector) RecordMiss() {
	c.misses.Add(1)
}

// RecordEviction increments the capacity eviction counter by one.
func (c *AtomicCollector) RecordEviction() {
	c.evictions.Add(1)
}

// RecordExpiration increments the TTL expiration counter by one.
func (c *AtomicCollector) RecordExpiration() {
	c.expirations.Add(1)
}

// Snapshot returns the current values of all counters.
func (c *AtomicCollector) Snapshot() Snapshot {
	return Snapshot{
		Hits:        c.hits.Load(),
		Misses:      c.misses.Load(),
		Evictions:   c.evictions.Load(),
		Expirations: c.expirations.Load(),
	}
}

// Reset zeroes every counter in this collector.
func (c *AtomicCollector) Reset() {
	c.hits.Store(0)
	c.misses.Store(0)
	c.evictions.Store(0)
	c.expirations.Store(0)
}

// NopCollector discards all recorded events and always reports zero counts.
type NopCollector struct{}

// NewNopCollector returns a no-op Collector implementation.
func NewNopCollector() *NopCollector {
	return &NopCollector{}
}

// RecordHit is a no-op.
func (*NopCollector) RecordHit() {}

// RecordMiss is a no-op.
func (*NopCollector) RecordMiss() {}

// RecordEviction is a no-op.
func (*NopCollector) RecordEviction() {}

// RecordExpiration is a no-op.
func (*NopCollector) RecordExpiration() {}

// Snapshot returns an all-zero Snapshot.
func (*NopCollector) Snapshot() Snapshot { return Snapshot{} }

// Reset is a no-op.
func (*NopCollector) Reset() {}
