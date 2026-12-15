package mpmc

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBasicFIFO(t *testing.T) {
	r := New(4)
	if r.Cap() != 4 {
		t.Fatalf("Cap() = %d, want 4", r.Cap())
	}
	if _, ok := r.Pop(); ok {
		t.Fatal("Pop on empty ring succeeded")
	}
	for i := uint64(1); i <= 4; i++ {
		if !r.Push(i) {
			t.Fatalf("Push(%d) returned false", i)
		}
	}
	if r.Push(5) {
		t.Fatal("Push on full ring succeeded")
	}
	for i := uint64(1); i <= 4; i++ {
		got, ok := r.Pop()
		if !ok || got != i {
			t.Fatalf("Pop() = (%d, %v), want (%d, true)", got, ok, i)
		}
	}
}

func TestSmallConcurrent(t *testing.T) {
	const items = 1000
	r := New(64)
	if !r.Push(1) {
		t.Fatal("sanity Push failed")
	}
	if v, ok := r.Pop(); !ok || v != 1 {
		t.Fatalf("sanity Pop = (%d, %v), want (1, true)", v, ok)
	}
	deadline := time.Now().Add(5 * time.Second)
	var timedOut atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range uint64(items) {
			for spins := 0; !r.Push(i); spins++ {
				if spins&1023 == 1023 && (timedOut.Load() || time.Now().After(deadline)) {
					timedOut.Store(true)
					return
				}
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for want := range uint64(items) {
			for spins := 0; ; spins++ {
				v, ok := r.Pop()
				if ok {
					if v != want {
						t.Errorf("got %d, want %d", v, want)
						timedOut.Store(true)
						return
					}
					break
				}
				if spins&1023 == 1023 && (timedOut.Load() || time.Now().After(deadline)) {
					timedOut.Store(true)
					return
				}
				runtime.Gosched()
			}
		}
	}()
	wg.Wait()
	if timedOut.Load() {
		t.Fatal("concurrent test timed out")
	}
}
