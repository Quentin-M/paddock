package mpmc_test

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mpmc"
)

func TestGraderNewValidation(t *testing.T) {
	for _, cap := range []int{-4, -1, 0, 1, 3, 5, 6, 12, 100} {
		func(c int) {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%d) did not panic", c)
				}
			}()
			_ = mpmc.New(c)
		}(cap)
	}
	for _, cap := range []int{2, 4, 64, 1024} {
		r := mpmc.New(cap)
		if r.Cap() != cap {
			t.Fatalf("New(%d).Cap() = %d", cap, r.Cap())
		}
	}
}

func TestGraderBoundaryWrap(t *testing.T) {
	for _, cap := range []int{2, 16} {
		r := mpmc.New(cap)
		var next uint64
		for round := range 8 {
			for i := range cap {
				if !r.Push(next) {
					t.Fatalf("cap=%d round=%d i=%d: Push failed", cap, round, i)
				}
				next++
			}
			if r.Push(999999) {
				t.Fatalf("cap=%d round=%d: Push succeeded on full ring", cap, round)
			}
			base := next - uint64(cap)
			for i := range cap {
				v, ok := r.Pop()
				if !ok || v != base+uint64(i) {
					t.Fatalf("cap=%d round=%d i=%d: Pop()=(%d,%v), want (%d,true)", cap, round, i, v, ok, base+uint64(i))
				}
			}
			if _, ok := r.Pop(); ok {
				t.Fatalf("cap=%d round=%d: Pop succeeded on empty ring", cap, round)
			}
		}
	}
}

func TestGraderStressNxM(t *testing.T) {
	cases := []struct {
		producers int
		consumers int
		perProd   int
		cap       int
	}{
		{1, 4, 20000, 64},
		{4, 1, 20000, 64},
		{4, 4, 20000, 16},
		{8, 8, 15000, 256},
	}

	for _, tc := range cases {
		name := fmt.Sprintf("%dx%d_cap%d", tc.producers, tc.consumers, tc.cap)
		t.Run(name, func(t *testing.T) {
			r := mpmc.New(tc.cap)
			if !r.Push(1) {
				t.Fatal("sanity Push failed")
			}
			if v, ok := r.Pop(); !ok || v != 1 {
				t.Fatalf("sanity Pop = (%d, %v), want (1, true)", v, ok)
			}

			total := tc.producers * tc.perProd
			deadline := time.Now().Add(30 * time.Second)
			var stop atomic.Bool
			var consumed atomic.Int64
			seen := make([]atomic.Int32, total)

			var wg sync.WaitGroup
			for p := range tc.producers {
				wg.Add(1)
				go func(pid int) {
					defer wg.Done()
					for seq := range tc.perProd {
						v := (uint64(pid) << 32) | uint64(seq)
						for spins := 0; !r.Push(v); spins++ {
							if spins&1023 == 1023 && (stop.Load() || time.Now().After(deadline)) {
								stop.Store(true)
								return
							}
							runtime.Gosched()
						}
					}
				}(p)
			}

			errCh := make(chan string, tc.consumers)
			for range tc.consumers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					lastSeq := make([]int, tc.producers)
					for i := range lastSeq {
						lastSeq[i] = -1
					}
					for spins := 0; ; spins++ {
						v, ok := r.Pop()
						if !ok {
							if int(consumed.Load()) >= total || stop.Load() {
								return
							}
							if spins&1023 == 1023 && time.Now().After(deadline) {
								stop.Store(true)
								return
							}
							runtime.Gosched()
							continue
						}
						spins = 0
						pid := int(v >> 32)
						seq := int(uint32(v))
						if pid < 0 || pid >= tc.producers || seq < 0 || seq >= tc.perProd {
							errCh <- fmt.Sprintf("corrupted value %x (pid=%d seq=%d)", v, pid, seq)
							stop.Store(true)
							return
						}
						if seq <= lastSeq[pid] {
							errCh <- fmt.Sprintf("FIFO violation for producer %d: got seq %d after %d", pid, seq, lastSeq[pid])
							stop.Store(true)
							return
						}
						lastSeq[pid] = seq
						idx := pid*tc.perProd + seq
						if n := seen[idx].Add(1); n != 1 {
							errCh <- fmt.Sprintf("duplicate value pid=%d seq=%d (count=%d)", pid, seq, n)
							stop.Store(true)
							return
						}
						consumed.Add(1)
					}
				}()
			}

			wg.Wait()
			close(errCh)
			for msg := range errCh {
				t.Fatal(msg)
			}
			if stop.Load() {
				t.Fatal("stress test timed out")
			}
			for i := range seen {
				if c := seen[i].Load(); c != 1 {
					t.Fatalf("item %d seen %d times, want 1", i, c)
				}
			}
			if _, ok := r.Pop(); ok {
				t.Fatal("ring not empty after consuming all items")
			}
		})
	}
}

func TestGraderLinearizable(t *testing.T) {
	const (
		producers = 4
		consumers = 4
		perProd   = 120
		total     = producers * perProd
	)
	type interval struct {
		start uint64
		end   uint64
	}

	r := mpmc.New(8)
	if !r.Push(1) {
		t.Fatal("sanity Push failed")
	}
	if v, ok := r.Pop(); !ok || v != 1 {
		t.Fatalf("sanity Pop = (%d, %v), want (1, true)", v, ok)
	}

	deadline := time.Now().Add(15 * time.Second)
	var stop atomic.Bool
	var clock atomic.Uint64
	pushInt := make([]interval, total)
	popInt := make([]interval, total)
	var emptyMu sync.Mutex
	var emptyPops []interval
	var popped atomic.Int64

	var wg sync.WaitGroup
	for p := range producers {
		wg.Add(1)
		go func(pid int) {
			defer wg.Done()
			for seq := range perProd {
				id := pid*perProd + seq
				for spins := 0; ; spins++ {
					s := clock.Add(1)
					ok := r.Push(uint64(id))
					e := clock.Add(1)
					if ok {
						pushInt[id] = interval{start: s, end: e}
						break
					}
					if spins&1023 == 1023 && (stop.Load() || time.Now().After(deadline)) {
						stop.Store(true)
						return
					}
					runtime.Gosched()
				}
			}
		}(p)
	}

	for range consumers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var localEmpty []interval
			for spins := 0; int(popped.Load()) < total && !stop.Load(); spins++ {
				s := clock.Add(1)
				v, ok := r.Pop()
				e := clock.Add(1)
				if ok {
					spins = 0
					if int(v) < 0 || int(v) >= total {
						stop.Store(true)
						return
					}
					popInt[int(v)] = interval{start: s, end: e}
					popped.Add(1)
				} else {
					if len(localEmpty) < 256 {
						localEmpty = append(localEmpty, interval{start: s, end: e})
					}
					if spins&1023 == 1023 && time.Now().After(deadline) {
						stop.Store(true)
						return
					}
					runtime.Gosched()
				}
			}
			emptyMu.Lock()
			emptyPops = append(emptyPops, localEmpty...)
			emptyMu.Unlock()
		}()
	}

	wg.Wait()
	if stop.Load() {
		t.Fatal("linearizability test timed out or observed corrupted value")
	}

	for id := range total {
		if pushInt[id].start == 0 || popInt[id].start == 0 {
			t.Fatalf("missing push or pop interval for id %d", id)
		}
		if !(pushInt[id].start < popInt[id].end) {
			t.Fatalf("id %d popped before push started: push=%+v pop=%+v", id, pushInt[id], popInt[id])
		}
	}

	for a := range total {
		for b := range total {
			if a == b {
				continue
			}
			if pushInt[a].end < pushInt[b].start && popInt[b].end < popInt[a].start {
				t.Fatalf("real-time FIFO violation: push(%d) %+v < push(%d) %+v, but pop(%d) %+v < pop(%d) %+v",
					a, pushInt[a], b, pushInt[b], b, popInt[b], a, popInt[a])
			}
		}
	}

	for _, ep := range emptyPops {
		overlappingPush := false
		for j := range total {
			if pushInt[j].start < ep.end && pushInt[j].end > ep.start {
				overlappingPush = true
				break
			}
		}
		if overlappingPush {
			continue
		}
		for id := range total {
			if pushInt[id].end < ep.start && popInt[id].start > ep.end {
				t.Fatalf("spurious empty Pop %+v while id %d was present with no in-flight Push (push=%+v pop=%+v)",
					ep, id, pushInt[id], popInt[id])
			}
		}
	}

	for round := range 32 {
		const wave = 4
		var pushWG sync.WaitGroup
		pushWG.Add(wave)
		for p := range wave {
			go func(id uint64) {
				defer pushWG.Done()
				if !r.Push(id) {
					t.Errorf("round %d: Push(%d) failed with free capacity", round, id)
				}
			}(uint64(round*wave + p))
		}
		pushWG.Wait()

		var popWG sync.WaitGroup
		popWG.Add(wave)
		seen := make([]atomic.Int32, wave)
		for range wave {
			go func() {
				defer popWG.Done()
				v, ok := r.Pop()
				if !ok {
					t.Errorf("round %d: spurious empty Pop with %d committed items", round, wave)
					return
				}
				idx := int(v) - round*wave
				if idx < 0 || idx >= wave || seen[idx].Add(1) != 1 {
					t.Errorf("round %d: unexpected popped value %d", round, v)
				}
			}()
		}
		popWG.Wait()
	}
}

func BenchmarkGraderAlloc(b *testing.B) {
	r := mpmc.New(1024)
	b.ReportAllocs()
	var i uint64
	for b.Loop() {
		if !r.Push(i) {
			b.Fatal("push failed")
		}
		v, ok := r.Pop()
		if !ok || v != i {
			b.Fatal("pop mismatch")
		}
		i++
	}
}

func BenchmarkGraderScaling(b *testing.B) {
	for _, threads := range []int{1, 8, 64, 256, 1000} {
		b.Run(fmt.Sprintf("threads=%d", threads), func(b *testing.B) {
			r := mpmc.New(4096)
			for i := range uint64(2048) {
				if !r.Push(i) {
					b.Fatal("prefill failed")
				}
			}

			var remaining atomic.Int64
			remaining.Store(int64(b.N))
			chunk := int64(64)
			if int64(b.N) < int64(threads)*chunk {
				chunk = 1
			}

			start := make(chan struct{})
			var ready, done sync.WaitGroup
			ready.Add(threads)
			done.Add(threads)

			for tid := range threads {
				go func(id uint64) {
					defer done.Done()
					ready.Done()
					<-start
					v := id
					for {
						n := remaining.Add(-chunk)
						count := chunk
						if n < 0 {
							count += n
							if count <= 0 {
								return
							}
						}
						for range count {
							for !r.Push(v) {
								runtime.Gosched()
							}
							for {
								if _, ok := r.Pop(); ok {
									break
								}
								runtime.Gosched()
							}
							v++
						}
					}
				}(uint64(tid))
			}

			ready.Wait()
			b.ReportAllocs()
			b.ResetTimer()
			close(start)
			done.Wait()
			b.StopTimer()

			totalOps := float64(b.N) * 2
			b.ReportMetric(totalOps/b.Elapsed().Seconds(), "ops/s")
		})
	}
}
