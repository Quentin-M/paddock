package spsc

import "sync/atomic"

const cacheLineSize = 128

// Ring is a lock-free bounded single-producer single-consumer ring buffer of uint64.
type Ring struct {
	buf  []uint64
	mask uint64
	_    [cacheLineSize]byte

	tail       atomic.Uint64
	cachedHead uint64
	_          [cacheLineSize]byte

	head       atomic.Uint64
	cachedTail uint64
	_          [cacheLineSize]byte
}

// New returns a Ring with the given power-of-two capacity (>= 2).
// It panics if capacity < 2 or is not a power of two.
func New(capacity int) *Ring {
	if capacity < 2 || capacity&(capacity-1) != 0 {
		panic("spsc: capacity must be a power of two >= 2")
	}
	return &Ring{
		buf:  make([]uint64, capacity),
		mask: uint64(capacity - 1),
	}
}

// Push appends v to the ring and returns false if the ring is full.
func (r *Ring) Push(v uint64) bool {
	t := r.tail.Load()
	if t-r.cachedHead > r.mask {
		r.cachedHead = r.head.Load()
		if t-r.cachedHead > r.mask {
			return false
		}
	}
	r.buf[t&r.mask] = v
	r.tail.Store(t + 1)
	return true
}

// Pop removes and returns the oldest value from the ring, or (0, false) if empty.
func (r *Ring) Pop() (uint64, bool) {
	h := r.head.Load()
	if h == r.cachedTail {
		r.cachedTail = r.tail.Load()
		if h == r.cachedTail {
			return 0, false
		}
	}
	v := r.buf[h&r.mask]
	r.head.Store(h + 1)
	return v, true
}

// Cap returns the ring's capacity.
func (r *Ring) Cap() int {
	return len(r.buf)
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
