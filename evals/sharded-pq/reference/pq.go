package pq

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
)

const (
	pushSticky = 16
	popSticky  = 8
)

type item struct {
	prio uint64
	v    uint64
}

type shard struct {
	mu    sync.Mutex
	count atomic.Int64
	top   atomic.Uint64
	heap  []item
	_     [80]byte
}

type local struct {
	pushShard uint
	pushLeft  uint
	popA      uint
	popB      uint
	popLeft   uint
}

// PQ is a concurrent sharded priority queue using sticky relaxed selection.
type PQ struct {
	shards []shard
	pool   sync.Pool
}

// New returns a priority queue configured with the given number of shards.
// Values less than 1 are treated as 1.
func New(shards int) *PQ {
	if shards < 1 {
		shards = 1
	}
	return &PQ{
		shards: make([]shard, shards),
	}
}

func (q *PQ) getLocal() *local {
	if v := q.pool.Get(); v != nil {
		return v.(*local)
	}
	return &local{}
}

// Push inserts an item with priority prio and value v.
func (q *PQ) Push(prio, v uint64) {
	n := uint(len(q.shards))
	if n == 1 {
		s := &q.shards[0]
		s.mu.Lock()
		s.push(item{prio: prio, v: v})
		if len(s.heap) == 1 || s.heap[0].prio == prio {
			s.top.Store(s.heap[0].prio)
		}
		s.count.Store(int64(len(s.heap)))
		s.mu.Unlock()
		return
	}

	loc := q.getLocal()
	if loc.pushLeft == 0 {
		loc.pushShard = uint(rand.UintN(n))
		loc.pushLeft = pushSticky
	}
	idx := loc.pushShard
	loc.pushLeft--

	s := &q.shards[idx]
	if !s.mu.TryLock() {
		alt := uint(rand.UintN(n - 1))
		if alt >= idx {
			alt++
		}
		loc.pushShard = alt
		loc.pushLeft = pushSticky - 1
		s = &q.shards[alt]
		s.mu.Lock()
	}
	s.push(item{prio: prio, v: v})
	if len(s.heap) == 1 || s.heap[0].prio == prio {
		s.top.Store(s.heap[0].prio)
	}
	s.count.Store(int64(len(s.heap)))
	s.mu.Unlock()
	q.pool.Put(loc)
}

func (q *PQ) pickPopPair(n uint) (uint, uint) {
	r := rand.Uint64()
	a := uint(r) % n
	b := uint(r>>21) % (n - 1)
	if b >= a {
		b++
	}
	if n < 3 {
		return a, b
	}
	c := uint(r>>42) % (n - 2)
	lo, hi := a, b
	if lo > hi {
		lo, hi = hi, lo
	}
	if c >= lo {
		c++
	}
	if c >= hi {
		c++
	}
	if q.shards[a].count.Load() == 0 {
		return b, c
	}
	if q.shards[b].count.Load() == 0 {
		return a, c
	}
	if q.shards[c].count.Load() == 0 {
		return a, b
	}
	ta, tb, tc := q.shards[a].top.Load(), q.shards[b].top.Load(), q.shards[c].top.Load()
	if ta >= tb && ta >= tc {
		return b, c
	}
	if tb >= ta && tb >= tc {
		return a, c
	}
	return a, b
}

// PopMin removes and returns a minimum-priority item, or ok=false if empty.
func (q *PQ) PopMin() (prio, v uint64, ok bool) {
	n := uint(len(q.shards))
	if n == 1 {
		return q.shards[0].tryPop()
	}

	loc := q.getLocal()
	if loc.popLeft == 0 {
		loc.popA, loc.popB = q.pickPopPair(n)
		loc.popLeft = popSticky
	}
	a, b := loc.popA, loc.popB
	loc.popLeft--

	ca := q.shards[a].count.Load()
	cb := q.shards[b].count.Load()

	if ca > 0 && cb > 0 {
		first, second := a, b
		if q.shards[b].top.Load() < q.shards[a].top.Load() {
			first, second = b, a
		}
		if p, val, popped := q.shards[first].tryPopNonBlock(); popped {
			q.pool.Put(loc)
			return p, val, true
		}
		loc.popLeft = 0
		if p, val, popped := q.shards[second].tryPop(); popped {
			q.pool.Put(loc)
			return p, val, true
		}
		if p, val, popped := q.shards[first].tryPop(); popped {
			q.pool.Put(loc)
			return p, val, true
		}
	} else if ca > 0 {
		loc.popLeft = 0
		if p, val, popped := q.shards[a].tryPop(); popped {
			q.pool.Put(loc)
			return p, val, true
		}
	} else if cb > 0 {
		loc.popLeft = 0
		if p, val, popped := q.shards[b].tryPop(); popped {
			q.pool.Put(loc)
			return p, val, true
		}
	} else {
		loc.popLeft = 0
	}

	q.pool.Put(loc)
	for i := range n {
		s := &q.shards[(a+i)%n]
		if s.count.Load() == 0 {
			continue
		}
		if p, val, popped := s.tryPop(); popped {
			return p, val, true
		}
	}
	return 0, 0, false
}

// Len returns the number of items currently stored in the queue.
func (q *PQ) Len() int {
	var total int64
	for i := range q.shards {
		total += q.shards[i].count.Load()
	}
	return int(total)
}

func (s *shard) tryPopNonBlock() (uint64, uint64, bool) {
	if !s.mu.TryLock() {
		return 0, 0, false
	}
	if len(s.heap) == 0 {
		s.mu.Unlock()
		return 0, 0, false
	}
	it := s.pop()
	if len(s.heap) > 0 {
		s.top.Store(s.heap[0].prio)
	}
	s.count.Store(int64(len(s.heap)))
	s.mu.Unlock()
	return it.prio, it.v, true
}

func (s *shard) tryPop() (uint64, uint64, bool) {
	s.mu.Lock()
	if len(s.heap) == 0 {
		s.mu.Unlock()
		return 0, 0, false
	}
	it := s.pop()
	if len(s.heap) > 0 {
		s.top.Store(s.heap[0].prio)
	}
	s.count.Store(int64(len(s.heap)))
	s.mu.Unlock()
	return it.prio, it.v, true
}

func (s *shard) push(it item) {
	s.heap = append(s.heap, it)
	i := len(s.heap) - 1
	for i > 0 {
		p := (i - 1) >> 1
		if s.heap[p].prio <= it.prio {
			break
		}
		s.heap[i] = s.heap[p]
		i = p
	}
	s.heap[i] = it
}

func (s *shard) pop() item {
	min := s.heap[0]
	n := len(s.heap) - 1
	last := s.heap[n]
	s.heap = s.heap[:n]
	if n == 0 {
		return min
	}
	i := 0
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		c := l
		if r := l + 1; r < n && s.heap[r].prio < s.heap[l].prio {
			c = r
		}
		if last.prio <= s.heap[c].prio {
			break
		}
		s.heap[i] = s.heap[c]
		i = c
	}
	s.heap[i] = last
	return min
}
