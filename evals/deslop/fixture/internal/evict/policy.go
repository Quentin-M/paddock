// Package evict defines pluggable cache eviction strategies and a registry
// factory used to instantiate eviction policies by symbolic name.
package evict

import (
	"container/list"
	"errors"
	"fmt"
)

// StrategyKind identifies a supported cache eviction algorithm.
type StrategyKind string

const (
	// StrategyLRU evicts the least-recently-used key first.
	StrategyLRU StrategyKind = "lru"
	// StrategyFIFO evicts keys strictly in insertion order.
	StrategyFIFO StrategyKind = "fifo"
)

// Sentinel errors emitted by eviction strategy factories and registries.
var (
	ErrUnknownStrategy = errors.New("evict: unknown eviction strategy")
	ErrEmptyPolicy     = errors.New("evict: policy contains no keys to evict")
)

// Policy tracks key recency or frequency metadata and selects eviction victims
// when the cache exceeds its configured capacity.
type Policy[K comparable] interface {
	// RecordInsert registers a newly inserted key in the eviction index.
	RecordInsert(key K)
	// RecordAccess updates recency or frequency metadata for an existing key.
	RecordAccess(key K)
	// RecordDelete removes a key from the eviction index if present.
	RecordDelete(key K)
	// EvictVictim removes and returns the next eviction candidate.
	EvictVictim() (K, bool)
	// Len returns the number of keys currently tracked by the policy.
	Len() int
	// Reset clears all state tracked by the policy.
	Reset()
	// Kind returns the StrategyKind implemented by this policy.
	Kind() StrategyKind
}

// NewPolicy constructs a Policy implementation for the requested StrategyKind.
func NewPolicy[K comparable](kind StrategyKind) (Policy[K], error) {
	switch kind {
	case StrategyLRU, "":
		return NewLRUPolicy[K](), nil
	case StrategyFIFO:
		return NewFIFOPolicy[K](), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownStrategy, kind)
	}
}

// LRUPolicy maintains keys in a doubly-linked list ordered from most recently
// used (front) to least recently used (back).
type LRUPolicy[K comparable] struct {
	order *list.List
	index map[K]*list.Element
}

// NewLRUPolicy allocates an empty LRUPolicy.
func NewLRUPolicy[K comparable]() *LRUPolicy[K] {
	return &LRUPolicy[K]{
		order: list.New(),
		index: make(map[K]*list.Element),
	}
}

// RecordInsert places key at the most-recently-used front of the list.
func (p *LRUPolicy[K]) RecordInsert(key K) {
	if elem, ok := p.index[key]; ok {
		p.order.MoveToFront(elem)
		return
	}
	p.index[key] = p.order.PushFront(key)
}

// RecordAccess promotes an existing key to the front of the LRU list.
func (p *LRUPolicy[K]) RecordAccess(key K) {
	if elem, ok := p.index[key]; ok {
		p.order.MoveToFront(elem)
	}
}

// RecordDelete unlinks key from the LRU list and index map.
func (p *LRUPolicy[K]) RecordDelete(key K) {
	if elem, ok := p.index[key]; ok {
		p.order.Remove(elem)
		delete(p.index, key)
	}
}

// EvictVictim removes and returns the least-recently-used key at the back.
func (p *LRUPolicy[K]) EvictVictim() (K, bool) {
	var zero K
	elem := p.order.Back()
	if elem == nil {
		return zero, false
	}
	key := elem.Value.(K)
	p.order.Remove(elem)
	delete(p.index, key)
	return key, true
}

// Len returns the number of keys tracked by the LRU policy.
func (p *LRUPolicy[K]) Len() int {
	return len(p.index)
}

// Reset discards all tracked keys.
func (p *LRUPolicy[K]) Reset() {
	p.order.Init()
	clear(p.index)
}

// Kind returns StrategyLRU.
func (p *LRUPolicy[K]) Kind() StrategyKind {
	return StrategyLRU
}

// FIFOPolicy evicts keys in strict first-in first-out insertion order.
type FIFOPolicy[K comparable] struct {
	order *list.List
	index map[K]*list.Element
}

// NewFIFOPolicy allocates an empty FIFOPolicy.
func NewFIFOPolicy[K comparable]() *FIFOPolicy[K] {
	return &FIFOPolicy[K]{
		order: list.New(),
		index: make(map[K]*list.Element),
	}
}

// RecordInsert appends key to the back of the FIFO queue if not already tracked.
func (p *FIFOPolicy[K]) RecordInsert(key K) {
	if _, ok := p.index[key]; ok {
		return
	}
	p.index[key] = p.order.PushBack(key)
}

// RecordAccess is a no-op for FIFO eviction ordering.
func (p *FIFOPolicy[K]) RecordAccess(_ K) {}

// RecordDelete removes key from the FIFO queue if present.
func (p *FIFOPolicy[K]) RecordDelete(key K) {
	if elem, ok := p.index[key]; ok {
		p.order.Remove(elem)
		delete(p.index, key)
	}
}

// EvictVictim removes and returns the oldest inserted key.
func (p *FIFOPolicy[K]) EvictVictim() (K, bool) {
	var zero K
	elem := p.order.Front()
	if elem == nil {
		return zero, false
	}
	key := elem.Value.(K)
	p.order.Remove(elem)
	delete(p.index, key)
	return key, true
}

// Len returns the number of keys tracked by the FIFO policy.
func (p *FIFOPolicy[K]) Len() int {
	return len(p.index)
}

// Reset discards all tracked keys.
func (p *FIFOPolicy[K]) Reset() {
	p.order.Init()
	clear(p.index)
}

// Kind returns StrategyFIFO.
func (p *FIFOPolicy[K]) Kind() StrategyKind {
	return StrategyFIFO
}
