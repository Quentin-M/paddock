package cmap

import (
	"sync"
	"sync/atomic"
)

const (
	numShards    = 256
	slotsPerBkt  = 4
	minShardBkts = 8
)

type slot struct {
	state atomic.Uint32
	key   atomic.Uint64
	val   atomic.Uint64
}

type bucket struct {
	slots [slotsPerBkt]slot
	next  atomic.Pointer[bucket]
}

type shardTable struct {
	buckets []bucket
	mask    uint64
}

type shard struct {
	mu      sync.Mutex
	count   atomic.Int64
	entries int
	tbl     atomic.Pointer[shardTable]
	_       [80]byte
}

// Map is a concurrent hash map from uint64 keys to uint64 values with lock-free reads.
type Map struct {
	shards [numShards]shard
}

// New returns a new Map sized using capacityHint as an initial capacity hint.
func New(capacityHint int) *Map {
	bkts := minShardBkts
	if capacityHint > 0 {
		perShard := (capacityHint + numShards - 1) / numShards
		need := (perShard + slotsPerBkt - 1) / slotsPerBkt * 2
		for bkts < need {
			bkts <<= 1
		}
	}
	m := &Map{}
	for i := range m.shards {
		m.shards[i].tbl.Store(newShardTable(bkts))
	}
	return m
}

func newShardTable(bkts int) *shardTable {
	return &shardTable{
		buckets: make([]bucket, bkts),
		mask:    uint64(bkts - 1),
	}
}

func mix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// Get returns the value stored for k and true, or (0, false) if absent.
func (m *Map) Get(k uint64) (uint64, bool) {
	h := mix64(k)
	s := &m.shards[h&(numShards-1)]
	tbl := s.tbl.Load()
	b := &tbl.buckets[(h>>8)&tbl.mask]
	for b != nil {
		for i := range slotsPerBkt {
			st := b.slots[i].state.Load()
			if st == 0 {
				return 0, false
			}
			if b.slots[i].key.Load() == k {
				if st == 1 {
					return b.slots[i].val.Load(), true
				}
				return 0, false
			}
		}
		b = b.next.Load()
	}
	return 0, false
}

// Put stores v under key k, overwriting any existing value.
func (m *Map) Put(k, v uint64) {
	h := mix64(k)
	s := &m.shards[h&(numShards-1)]
	s.mu.Lock()
	tbl := s.tbl.Load()
	b := &tbl.buckets[(h>>8)&tbl.mask]

	for {
		for i := range slotsPerBkt {
			st := b.slots[i].state.Load()
			if st == 0 {
				b.slots[i].key.Store(k)
				b.slots[i].val.Store(v)
				b.slots[i].state.Store(1)
				s.entries++
				s.count.Add(1)
				if s.entries > len(tbl.buckets)*slotsPerBkt*3/4 {
					s.grow(tbl)
				}
				s.mu.Unlock()
				return
			}
			if b.slots[i].key.Load() == k {
				b.slots[i].val.Store(v)
				if st == 2 {
					b.slots[i].state.Store(1)
					s.count.Add(1)
				}
				s.mu.Unlock()
				return
			}
		}
		next := b.next.Load()
		if next == nil {
			nb := &bucket{}
			nb.slots[0].key.Store(k)
			nb.slots[0].val.Store(v)
			nb.slots[0].state.Store(1)
			b.next.Store(nb)
			s.entries++
			s.count.Add(1)
			if s.entries > len(tbl.buckets)*slotsPerBkt*3/4 {
				s.grow(tbl)
			}
			s.mu.Unlock()
			return
		}
		b = next
	}
}

// Delete removes key k and reports whether it was present.
func (m *Map) Delete(k uint64) bool {
	h := mix64(k)
	s := &m.shards[h&(numShards-1)]
	s.mu.Lock()
	tbl := s.tbl.Load()
	b := &tbl.buckets[(h>>8)&tbl.mask]
	for b != nil {
		for i := range slotsPerBkt {
			st := b.slots[i].state.Load()
			if st == 0 {
				s.mu.Unlock()
				return false
			}
			if b.slots[i].key.Load() == k {
				if st == 1 {
					b.slots[i].state.Store(2)
					s.count.Add(-1)
					s.mu.Unlock()
					return true
				}
				s.mu.Unlock()
				return false
			}
		}
		b = b.next.Load()
	}
	s.mu.Unlock()
	return false
}

// Len returns the number of entries currently stored in the map.
func (m *Map) Len() int {
	var total int64
	for i := range m.shards {
		total += m.shards[i].count.Load()
	}
	return int(total)
}

func (s *shard) grow(old *shardTable) {
	live := int(s.count.Load())
	newSize := len(old.buckets)
	if live > newSize*slotsPerBkt/2 {
		newSize <<= 1
	}
	nt := newShardTable(newSize)
	inserted := 0
	for i := range old.buckets {
		for b := &old.buckets[i]; b != nil; b = b.next.Load() {
			for j := range slotsPerBkt {
				st := b.slots[j].state.Load()
				if st == 0 {
					break
				}
				if st != 1 {
					continue
				}
				k := b.slots[j].key.Load()
				v := b.slots[j].val.Load()
				nt.insertUnique(k, v)
				inserted++
			}
		}
	}
	s.entries = inserted
	s.tbl.Store(nt)
}

func (t *shardTable) insertUnique(k, v uint64) {
	h := mix64(k)
	b := &t.buckets[(h>>8)&t.mask]
	for {
		for i := range slotsPerBkt {
			if b.slots[i].state.Load() == 0 {
				b.slots[i].key.Store(k)
				b.slots[i].val.Store(v)
				b.slots[i].state.Store(1)
				return
			}
		}
		next := b.next.Load()
		if next == nil {
			nb := &bucket{}
			nb.slots[0].key.Store(k)
			nb.slots[0].val.Store(v)
			nb.slots[0].state.Store(1)
			b.next.Store(nb)
			return
		}
		b = next
	}
}
