package cmap

import (
	"sync"
	"testing"
)

func TestBasicOps(t *testing.T) {
	m := New(16)
	if m.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", m.Len())
	}
	if _, ok := m.Get(0); ok {
		t.Fatal("Get(0) on empty map returned ok=true")
	}

	m.Put(0, 0)
	m.Put(42, 99)
	if m.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", m.Len())
	}
	if v, ok := m.Get(0); !ok || v != 0 {
		t.Fatalf("Get(0) = (%d, %v), want (0, true)", v, ok)
	}
	if v, ok := m.Get(42); !ok || v != 99 {
		t.Fatalf("Get(42) = (%d, %v), want (99, true)", v, ok)
	}

	m.Put(42, 100)
	if v, ok := m.Get(42); !ok || v != 100 {
		t.Fatalf("Get(42) after overwrite = (%d, %v), want (100, true)", v, ok)
	}
	if m.Len() != 2 {
		t.Fatalf("Len() after overwrite = %d, want 2", m.Len())
	}

	if !m.Delete(42) {
		t.Fatal("Delete(42) returned false, want true")
	}
	if m.Delete(42) {
		t.Fatal("second Delete(42) returned true, want false")
	}
	if m.Len() != 1 {
		t.Fatalf("Len() after delete = %d, want 1", m.Len())
	}
}

func TestConcurrentSmoke(t *testing.T) {
	const workers = 8
	const perWorker = 500

	m := New(workers * perWorker)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			base := uint64(id * perWorker)
			for i := range perWorker {
				k := base + uint64(i)
				m.Put(k, k*3+1)
				v, ok := m.Get(k)
				if !ok || v != k*3+1 {
					t.Errorf("Get(%d) = (%d, %v), want (%d, true)", k, v, ok, k*3+1)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	if m.Len() != workers*perWorker {
		t.Fatalf("Len() = %d, want %d", m.Len(), workers*perWorker)
	}
}
