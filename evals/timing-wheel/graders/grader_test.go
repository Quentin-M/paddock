package wheel

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestGraderExactDeadlineOrderAndNoDup(t *testing.T) {
	const start = uint64(1000)
	w := New(start)

	deadlines := make(map[uint64]uint64)
	rng := rand.New(rand.NewPCG(7, 13))
	const total = 20000
	for id := range uint64(total) {
		var at uint64
		switch id % 5 {
		case 0:
			at = start + rng.Uint64N(64)
		case 1:
			at = start + rng.Uint64N(4096)
		case 2:
			at = start + rng.Uint64N(262144)
		case 3:
			at = start + rng.Uint64N(1<<24)
		default:
			at = start + rng.Uint64N(1<<32)
		}
		w.Schedule(at, id)
		deadlines[id] = at
	}

	cancelled := make(map[uint64]bool)
	for id := range uint64(total) {
		if id%4 == 0 {
			if !w.Cancel(id) {
				t.Fatalf("Cancel(%d) = false, want true", id)
			}
			if w.Cancel(id) {
				t.Fatalf("second Cancel(%d) = true, want false", id)
			}
			delete(deadlines, id)
			cancelled[id] = true
		}
	}

	for id := range uint64(total) {
		if !cancelled[id] && id%10 == 1 {
			newAt := start + rng.Uint64N(1<<24)
			w.Schedule(newAt, id)
			deadlines[id] = newAt
		}
	}

	if w.Len() != len(deadlines) {
		t.Fatalf("Len() = %d, want %d", w.Len(), len(deadlines))
	}

	seen := make(map[uint64]int, len(deadlines))
	var lastAt uint64
	hasLast := false

	steps := []uint64{
		start,
		start + 10,
		start + 63,
		start + 64,
		start + 65,
		start + 4095,
		start + 4096,
		start + 100_000,
		start + (1 << 20),
		start + (1 << 24),
		start + (1 << 32),
	}
	for _, to := range steps {
		w.Advance(to, func(id uint64) {
			if cancelled[id] {
				t.Fatalf("cancelled timer %d fired", id)
			}
			at, ok := deadlines[id]
			if !ok {
				t.Fatalf("unknown timer %d fired", id)
			}
			if at > to {
				t.Fatalf("timer %d with deadline %d fired early at Advance(%d)", id, at, to)
			}
			if hasLast && at < lastAt {
				t.Fatalf("out-of-order fire: timer %d deadline %d < previous %d", id, at, lastAt)
			}
			lastAt = at
			hasLast = true
			seen[id]++
			if seen[id] != 1 {
				t.Fatalf("timer %d fired %d times", id, seen[id])
			}
		})
	}

	if len(seen) != len(deadlines) {
		t.Fatalf("fired %d timers, want %d", len(seen), len(deadlines))
	}
	if w.Len() != 0 {
		t.Fatalf("Len() after full advance = %d, want 0", w.Len())
	}
	for id := range deadlines {
		if w.Cancel(id) {
			t.Fatalf("Cancel(%d) after firing returned true", id)
		}
	}
}

func TestGraderEventTimeEdgeCases(t *testing.T) {
	const base = uint64(1) << 50
	w := New(base)

	w.Schedule(base-10, 1)
	w.Schedule(base, 2)
	w.Schedule(base+1, 3)

	var fired []uint64
	w.Advance(base-1, func(id uint64) { fired = append(fired, id) })
	if len(fired) != 0 {
		t.Fatalf("backwards Advance fired %v", fired)
	}

	w.Advance(base, func(id uint64) { fired = append(fired, id) })
	slices.Sort(fired)
	if !slices.Equal(fired, []uint64{1, 2}) {
		t.Fatalf("Advance(base) fired %v, want [1 2]", fired)
	}
	if w.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", w.Len())
	}

	w.Schedule(base+(1<<36), 4)
	w.Schedule(math.MaxUint64, 5)
	fired = nil
	w.Advance(base+(1<<36), func(id uint64) { fired = append(fired, id) })
	if !slices.Equal(fired, []uint64{3, 4}) {
		t.Fatalf("far Advance fired %v, want [3 4]", fired)
	}
	fired = nil
	w.Advance(math.MaxUint64, func(id uint64) { fired = append(fired, id) })
	if !slices.Equal(fired, []uint64{5}) {
		t.Fatalf("MaxUint64 Advance fired %v, want [5]", fired)
	}
}

func TestGraderReentrantCallback(t *testing.T) {
	w := New(0)
	w.Schedule(10, 1)
	w.Schedule(20, 2)
	w.Schedule(30, 3)

	var fired []uint64
	w.Advance(50, func(id uint64) {
		fired = append(fired, id)
		if id == 1 {
			if !w.Cancel(2) {
				t.Errorf("reentrant Cancel(2) = false, want true")
			}
			w.Schedule(25, 4)
			w.Schedule(10, 5)
		}
	})
	if !slices.Equal(fired, []uint64{1, 5, 4, 3}) {
		t.Fatalf("reentrant fired = %v, want [1 5 4 3]", fired)
	}
	if w.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", w.Len())
	}
}

func BenchmarkScheduleCancel(b *testing.B) {
	for _, n := range []int{1000, 1000000} {
		b.Run(fmt.Sprintf("timers=%d", n), func(b *testing.B) {
			w := New(0)
			rng := rand.New(rand.NewPCG(99, uint64(n)))
			for i := range uint64(n) {
				w.Schedule(1+rng.Uint64N(1<<24), i)
			}
			const window = 1024
			for i := range uint64(window) {
				id := uint64(n) + i
				w.Schedule(1+i*17, id)
			}
			for i := range uint64(window) {
				w.Cancel(uint64(n) + i)
			}

			b.ResetTimer()
			for i := range b.N {
				id := uint64(n) + uint64(i&(window-1))
				var at uint64
				if i&1 == 0 {
					at = 1 + uint64(i&63)
				} else {
					at = 1 + uint64((i*2654435761)&((1<<24)-1))
				}
				w.Schedule(at, id)
				w.Cancel(id)
			}
			b.StopTimer()
		})
	}
}

func BenchmarkAdvanceSteady(b *testing.B) {
	const active = 4096
	w := New(0)
	for i := range uint64(active) {
		w.Schedule(i+1, i)
	}
	now := uint64(0)
	b.ResetTimer()
	for range b.N {
		now++
		w.Advance(now, func(id uint64) {
			w.Schedule(now+active, id)
		})
	}
	b.StopTimer()
}
