package pq

// PQ is a concurrent priority queue supporting min-priority extraction.
type PQ struct{}

// New returns a priority queue configured with the given number of shards.
// Values less than 1 are treated as 1.
func New(shards int) *PQ {
	return &PQ{}
}

// Push inserts an item with priority prio and value v.
func (q *PQ) Push(prio, v uint64) {}

// PopMin removes and returns a minimum-priority item, or ok=false if empty.
func (q *PQ) PopMin() (prio, v uint64, ok bool) {
	return 0, 0, false
}

// Len returns the number of items currently stored in the queue.
func (q *PQ) Len() int {
	return 0
}
