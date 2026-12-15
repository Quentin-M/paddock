package spsc

// Ring is a lock-free bounded single-producer single-consumer ring buffer of uint64.
type Ring struct {
	capacity int
}

// New returns a Ring with the given power-of-two capacity (>= 2).
// It panics if capacity < 2 or is not a power of two.
func New(capacity int) *Ring {
	return &Ring{capacity: capacity}
}

// Push appends v to the ring and returns false if the ring is full.
func (r *Ring) Push(v uint64) bool {
	return false
}

// Pop removes and returns the oldest value from the ring, or (0, false) if empty.
func (r *Ring) Pop() (uint64, bool) {
	return 0, false
}

// Cap returns the ring's capacity.
func (r *Ring) Cap() int {
	return r.capacity
}

// Len returns an approximate count of items currently in the ring.
func (r *Ring) Len() int {
	return 0
}
