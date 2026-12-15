package spsc_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"spsc"
)

func TestGraderNewValidation(t *testing.T) {
	for _, cap := range []int{-8, -1, 0, 1, 3, 5, 6, 7, 15, 100} {
		func(c int) {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%d) did not panic", c)
				}
			}()
			_ = spsc.New(c)
		}(cap)
	}
	for _, cap := range []int{2, 4, 64, 1024} {
		r := spsc.New(cap)
		if r.Cap() != cap {
			t.Fatalf("New(%d).Cap() = %d", cap, r.Cap())
		}
	}
}

func TestGraderWrapAround(t *testing.T) {
	for _, cap := range []int{2, 8, 64} {
		r := spsc.New(cap)
		var next uint64
		for round := range 10 {
			for i := range cap {
				if !r.Push(next) {
					t.Fatalf("cap=%d round=%d i=%d: Push failed", cap, round, i)
				}
				next++
			}
			if r.Push(999999) {
				t.Fatalf("cap=%d round=%d: Push succeeded on full ring", cap, round)
			}
			if got := r.Len(); got != cap {
				t.Fatalf("cap=%d round=%d: Len()=%d, want %d", cap, round, got, cap)
			}
			base := next - uint64(cap)
			for i := range cap {
				v, ok := r.Pop()
				if !ok || v != base+uint64(i) {
					t.Fatalf("cap=%d round=%d i=%d: Pop()=(%d,%v), want (%d,true)", cap, round, i, v, ok, base+uint64(i))
				}
			}
			if v, ok := r.Pop(); ok {
				t.Fatalf("cap=%d round=%d: Pop on empty returned (%d, true)", cap, round, v)
			}
			if got := r.Len(); got != 0 {
				t.Fatalf("cap=%d round=%d: Len()=%d, want 0", cap, round, got)
			}
		}
	}
}

func TestGraderStress1M(t *testing.T) {
	const total = 1_000_000
	for _, cap := range []int{64, 4096} {
		r := spsc.New(cap)
		if !r.Push(42) {
			t.Fatalf("cap=%d: sanity Push failed", cap)
		}
		if v, ok := r.Pop(); !ok || v != 42 {
			t.Fatalf("cap=%d: sanity Pop = (%d, %v), want (42, true)", cap, v, ok)
		}

		deadline := time.Now().Add(30 * time.Second)
		var timedOut atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			for i := range uint64(total) {
				for spins := 0; !r.Push(i); spins++ {
					if spins&1023 == 1023 && (timedOut.Load() || time.Now().After(deadline)) {
						timedOut.Store(true)
						return
					}
					runtime.Gosched()
				}
			}
		}()

		var errMsg string
		go func() {
			defer wg.Done()
			for want := range uint64(total) {
				var got uint64
				var ok bool
				for spins := 0; ; spins++ {
					got, ok = r.Pop()
					if ok {
						break
					}
					if spins&1023 == 1023 && (timedOut.Load() || time.Now().After(deadline)) {
						timedOut.Store(true)
						return
					}
					runtime.Gosched()
				}
				if got != want {
					errMsg = "out-of-order or corrupted item"
					timedOut.Store(true)
					return
				}
			}
		}()

		wg.Wait()
		if errMsg != "" {
			t.Fatalf("cap=%d: %s", cap, errMsg)
		}
		if timedOut.Load() {
			t.Fatalf("cap=%d: stress test timed out", cap)
		}
		if r.Len() != 0 {
			t.Fatalf("cap=%d: Len() = %d after draining all items", cap, r.Len())
		}
		if _, ok := r.Pop(); ok {
			t.Fatalf("cap=%d: extra item remained after draining %d items", cap, total)
		}
	}
}

func BenchmarkGraderPushPop(b *testing.B) {
	r := spsc.New(1024)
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

func BenchmarkGraderConcurrent(b *testing.B) {
	r := spsc.New(4096)
	if !r.Push(1) {
		b.Fatal("sanity push failed")
	}
	if v, ok := r.Pop(); !ok || v != 1 {
		b.Fatal("sanity pop failed")
	}
	n := uint64(b.N)
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(2)
	done.Add(2)

	go func() {
		defer done.Done()
		ready.Done()
		<-start
		for i := range n {
			for !r.Push(i) {
				runtime.Gosched()
			}
		}
	}()

	go func() {
		defer done.Done()
		ready.Done()
		<-start
		for i := range n {
			for {
				v, ok := r.Pop()
				if ok {
					if v != i {
						panic("mismatch")
					}
					break
				}
				runtime.Gosched()
			}
		}
	}()

	ready.Wait()
	b.ReportAllocs()
	b.ResetTimer()
	close(start)
	done.Wait()
	b.StopTimer()
}
