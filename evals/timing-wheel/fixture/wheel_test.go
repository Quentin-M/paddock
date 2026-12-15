package wheel

import (
	"slices"
	"testing"
)

func TestBasicOrderAndCancel(t *testing.T) {
	w := New(100)
	w.Schedule(110, 1)
	w.Schedule(105, 2)
	w.Schedule(120, 3)
	w.Schedule(105, 4)

	if w.Len() != 4 {
		t.Fatalf("Len() = %d, want 4", w.Len())
	}
	if !w.Cancel(1) {
		t.Fatal("Cancel(1) = false, want true")
	}
	if w.Cancel(1) {
		t.Fatal("second Cancel(1) = true, want false")
	}
	if w.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", w.Len())
	}

	var fired []uint64
	w.Advance(115, func(id uint64) { fired = append(fired, id) })
	slices.Sort(fired)
	if !slices.Equal(fired, []uint64{2, 4}) {
		t.Fatalf("fired at 115 = %v, want [2 4]", fired)
	}
	if w.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", w.Len())
	}

	fired = nil
	w.Advance(120, func(id uint64) { fired = append(fired, id) })
	if !slices.Equal(fired, []uint64{3}) {
		t.Fatalf("fired at 120 = %v, want [3]", fired)
	}
	if w.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", w.Len())
	}
}

func TestFarFutureCascade(t *testing.T) {
	w := New(0)
	w.Schedule(10_000_000, 1)
	w.Schedule(100_000, 2)
	w.Schedule(1_000, 3)

	var fired []uint64
	w.Advance(10_000_000, func(id uint64) { fired = append(fired, id) })
	if !slices.Equal(fired, []uint64{3, 2, 1}) {
		t.Fatalf("fired = %v, want [3 2 1]", fired)
	}
}
