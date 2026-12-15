package mpmc

import (
	"runtime"
	"sync/atomic"
)

const cacheLineSize = 128

type slot struct {
	seq atomic.Uint64
	val uint64
	_   [cacheLineSize - 16]byte
}

// Ring is a lock-free bounded multi-producer multi-consumer ring buffer of uint64.
type Ring struct {
	slots []slot
	mask  uint64
	_     [cacheLineSize]byte

	tail atomic.Uint64
	_    [cacheLineSize]byte

	head atomic.Uint64
	_    [cacheLineSize]byte
}

// New returns a Ring with the given power-of-two capacity (>= 2).
// It panics if capacity < 2 or is not a power of two.
func New(capacity int) *Ring {
	if capacity < 2 || capacity&(capacity-1) != 0 {
		panic("mpmc: capacity must be a power of two >= 2")
	}
	slots := make([]slot, capacity)
	for i := range slots {
		slots[i].seq.Store(uint64(i))
	}
	return &Ring{
		slots: slots,
		mask:  uint64(capacity - 1),
	}
}

// Push appends v to the ring and returns false if the ring is full.
func (r *Ring) Push(v uint64) bool {
	pos := r.tail.Load()
	for spins := 0; ; spins++ {
		s := &r.slots[pos&r.mask]
		seq := s.seq.Load()
		diff := int64(seq) - int64(pos)
		if diff == 0 {
			if r.tail.CompareAndSwap(pos, pos+1) {
				s.val = v
				s.seq.Store(pos + 1)
				return true
			}
			pos = r.tail.Load()
		} else if diff < 0 {
			return false
		} else {
			pos = r.tail.Load()
		}
		if spins&7 == 7 {
			runtime.Gosched()
		}
	}
}

// Pop removes and returns a value from the ring, or (0, false) if empty.
func (r *Ring) Pop() (uint64, bool) {
	pos := r.head.Load()
	for spins := 0; ; spins++ {
		s := &r.slots[pos&r.mask]
		seq := s.seq.Load()
		diff := int64(seq) - int64(pos+1)
		if diff == 0 {
			if r.head.CompareAndSwap(pos, pos+1) {
				v := s.val
				s.seq.Store(pos + r.mask + 1)
				return v, true
			}
			pos = r.head.Load()
		} else if diff < 0 {
			return 0, false
		} else {
			pos = r.head.Load()
		}
		if spins&7 == 7 {
			runtime.Gosched()
		}
	}
}

// Cap returns the ring's capacity.
func (r *Ring) Cap() int {
	return len(r.slots)
}

// Len returns an approximate count of items currently in the ring.
func (r *Ring) Len() int {
	t := r.tail.Load()
	h := r.head.Load()
	if t <= h {
		return 0
	}
	return int(t - h)
}
