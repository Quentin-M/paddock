package pq

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGraderStrictAndEdgeCases(t *testing.T) {
	for _, shards := range []int{-4, 0, 1} {
		q := New(shards)
		if q.Len() != 0 {
			t.Fatalf("New(%d).Len() = %d, want 0", shards, q.Len())
		}
		if _, _, ok := q.PopMin(); ok {
			t.Fatalf("New(%d).PopMin() on empty returned ok=true", shards)
		}

		vals := []uint64{math.MaxUint64, 0, 1, math.MaxUint64, 0, 1<<63 - 1, 1 << 63, 5, 5}
		for i, p := range vals {
			q.Push(p, uint64(i))
		}
		want := slices.Clone(vals)
		slices.Sort(want)

		for i, wp := range want {
			p, _, ok := q.PopMin()
			if !ok {
				t.Fatalf("shards=%d PopMin[%d] ok=false", shards, i)
			}
			if p != wp {
				t.Fatalf("shards=%d PopMin[%d] prio=%d, want %d", shards, i, p, wp)
			}
		}
		if q.Len() != 0 {
			t.Fatalf("shards=%d Len() after drain = %d, want 0", shards, q.Len())
		}
		if _, _, ok := q.PopMin(); ok {
			t.Fatalf("shards=%d PopMin after drain returned ok=true", shards)
		}
	}
}

func TestGraderNoSpuriousEmpty(t *testing.T) {
	q := New(64)
	for i := range uint64(200) {
		q.Push(i, i*7)
		p, v, ok := q.PopMin()
		if !ok {
			t.Fatalf("iter %d: PopMin returned ok=false on 1-element queue", i)
		}
		if p != i || v != i*7 {
			t.Fatalf("iter %d: got (%d,%d), want (%d,%d)", i, p, v, i, i*7)
		}
	}
}

type fenwick struct {
	tree []int
}

func newFenwick(n int) *fenwick {
	f := &fenwick{tree: make([]int, n+1)}
	for i := 1; i <= n; i++ {
		f.tree[i]++
		if j := i + (i & -i); j <= n {
			f.tree[j] += f.tree[i]
		}
	}
	return f
}

func (f *fenwick) remove(idx int) {
	for i := idx + 1; i < len(f.tree); i += i & -i {
		f.tree[i]--
	}
}

func (f *fenwick) countLess(idx int) int {
	sum := 0
	for i := idx; i > 0; i -= i & -i {
		sum += f.tree[i]
	}
	return sum
}

func TestGraderRelaxationBound(t *testing.T) {
	const n = 50000
	for _, shards := range []int{8, 32, 64} {
		q := New(shards)
		rng := rand.New(rand.NewPCG(uint64(shards), 0x9e3779b97f4a7c15))
		perm := rng.Perm(n)
		for _, p := range perm {
			q.Push(uint64(p), uint64(p)^0x55aa)
		}
		if q.Len() != n {
			t.Fatalf("shards=%d Len() = %d, want %d", shards, q.Len(), n)
		}

		fw := newFenwick(n)
		seen := make([]bool, n)
		ranks := make([]int, n)
		var sumRank int64

		for i := range n {
			p, v, ok := q.PopMin()
			if !ok {
				t.Fatalf("shards=%d PopMin[%d] ok=false", shards, i)
			}
			if p >= n || v != (p^0x55aa) || seen[p] {
				t.Fatalf("shards=%d corrupt/dup item (%d, %d)", shards, p, v)
			}
			seen[p] = true
			r := fw.countLess(int(p))
			fw.remove(int(p))
			ranks[i] = r
			sumRank += int64(r)
		}
		if q.Len() != 0 {
			t.Fatalf("shards=%d Len() after drain = %d, want 0", shards, q.Len())
		}

		mean := float64(sumRank) / float64(n)
		slices.Sort(ranks)
		p99 := ranks[(n*99)/100]

		maxMean := float64(2 * shards)
		maxP99 := 10 * shards
		if mean > maxMean {
			t.Errorf("shards=%d mean rank = %.2f, exceeds bound %.2f", shards, mean, maxMean)
		}
		if p99 > maxP99 {
			t.Errorf("shards=%d p99 rank = %d, exceeds bound %d", shards, p99, maxP99)
		}
	}
}

func TestGraderConcurrentNoLossNoDup(t *testing.T) {
	const (
		producers = 32
		consumers = 32
		perProd   = 2500
		total     = producers * perProd
	)

	q := New(64)
	seen := make([]atomic.Int32, total)
	var consumed atomic.Int64
	var prodDone atomic.Bool
	var wg sync.WaitGroup

	wg.Add(producers)
	for p := range producers {
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(id+1), 0x1234))
			base := uint64(id * perProd)
			for i := range perProd {
				val := base + uint64(i)
				q.Push(rng.Uint64N(1<<20), val)
				if i%256 == 0 {
					_ = q.Len()
				}
			}
		}(p)
	}

	var cwg sync.WaitGroup
	cwg.Add(consumers)
	for range consumers {
		go func() {
			defer cwg.Done()
			for {
				_, v, ok := q.PopMin()
				if ok {
					if v >= total {
						t.Errorf("out-of-range value %d", v)
						continue
					}
					if seen[v].Add(1) != 1 {
						t.Errorf("duplicate value %d", v)
					}
					consumed.Add(1)
					continue
				}
				if prodDone.Load() && q.Len() == 0 {
					return
				}
			}
		}()
	}

	wg.Wait()
	prodDone.Store(true)
	cwg.Wait()

	for {
		_, v, ok := q.PopMin()
		if !ok {
			break
		}
		if v >= total {
			t.Fatalf("drain out-of-range value %d", v)
		}
		if seen[v].Add(1) != 1 {
			t.Fatalf("drain duplicate value %d", v)
		}
		consumed.Add(1)
	}

	if got := consumed.Load(); got != total {
		t.Fatalf("consumed %d items, want %d", got, total)
	}
	if q.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", q.Len())
	}
	for i := range seen {
		if seen[i].Load() != 1 {
			t.Fatalf("item %d seen %d times, want 1", i, seen[i].Load())
		}
	}
}

func BenchmarkMixed(b *testing.B) {
	for _, threads := range []int{1, 8, 64, 256, 1000} {
		b.Run(fmt.Sprintf("threads=%d", threads), func(b *testing.B) {
			const shards = 64
			const prepop = 16384
			q := New(shards)
			rng := rand.New(rand.NewPCG(1, 2))
			for i := range prepop {
				q.Push(rng.Uint64(), uint64(i))
			}

			base := b.N / threads
			rem := b.N % threads

			var ready, done sync.WaitGroup
			ready.Add(threads)
			done.Add(threads)
			startCh := make(chan struct{})

			for g := range threads {
				ops := base
				if g < rem {
					ops++
				}
				go func(id, ops int) {
					r := rand.New(rand.NewPCG(uint64(id+1), uint64(ops+7)))
					ready.Done()
					<-startCh
					for i := range ops {
						if i&1 == 0 {
							q.Push(r.Uint64(), uint64(i))
						} else {
							q.PopMin()
						}
					}
					done.Done()
				}(g, ops)
			}

			ready.Wait()
			b.ResetTimer()
			close(startCh)
			done.Wait()
			b.StopTimer()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
		})
	}
}
