package pq

import (
	"math/rand/v2"
	"sync"
	"testing"
)

func TestStrictSingleShard(t *testing.T) {
	q := New(1)
	if _, _, ok := q.PopMin(); ok {
		t.Fatal("PopMin on empty queue returned ok=true")
	}
	if q.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", q.Len())
	}

	prios := []uint64{42, 7, 100, 7, 0, 19}
	for i, p := range prios {
		q.Push(p, uint64(i))
	}
	if q.Len() != len(prios) {
		t.Fatalf("Len() = %d, want %d", q.Len(), len(prios))
	}

	want := []uint64{0, 7, 7, 19, 42, 100}
	for i, wp := range want {
		p, _, ok := q.PopMin()
		if !ok {
			t.Fatalf("PopMin[%d] returned ok=false", i)
		}
		if p != wp {
			t.Fatalf("PopMin[%d] prio = %d, want %d", i, p, wp)
		}
	}
	if q.Len() != 0 {
		t.Fatalf("Len() after drain = %d, want 0", q.Len())
	}
	if _, _, ok := q.PopMin(); ok {
		t.Fatal("PopMin after drain returned ok=true")
	}
}

func TestConcurrentSmoke(t *testing.T) {
	const workers = 8
	const perWorker = 500

	q := New(16)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			base := uint64(id * perWorker)
			for i := range perWorker {
				q.Push(rand.Uint64N(10000), base+uint64(i))
			}
		}(w)
	}
	wg.Wait()

	if q.Len() != workers*perWorker {
		t.Fatalf("Len() = %d, want %d", q.Len(), workers*perWorker)
	}

	seen := make([]bool, workers*perWorker)
	for i := range workers * perWorker {
		_, v, ok := q.PopMin()
		if !ok {
			t.Fatalf("PopMin[%d] returned ok=false", i)
		}
		if v >= uint64(len(seen)) || seen[v] {
			t.Fatalf("invalid or duplicate value %d", v)
		}
		seen[v] = true
	}
	if q.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", q.Len())
	}
}
