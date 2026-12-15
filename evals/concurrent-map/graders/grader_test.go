package cmap

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
)

func TestGraderEdgeCases(t *testing.T) {
	for _, hint := range []int{-10, 0, 1, 1024} {
		m := New(hint)
		if m.Len() != 0 {
			t.Fatalf("New(%d).Len() = %d, want 0", hint, m.Len())
		}
		if m.Delete(0) {
			t.Fatalf("New(%d).Delete(0) on empty returned true", hint)
		}

		special := []uint64{0, 1, math.MaxUint64, math.MaxUint64 - 1, 1 << 63}
		for _, k := range special {
			m.Put(k, k^0xdeadbeef)
		}
		if m.Len() != len(special) {
			t.Fatalf("hint=%d Len() = %d, want %d", hint, m.Len(), len(special))
		}
		for _, k := range special {
			v, ok := m.Get(k)
			if !ok || v != k^0xdeadbeef {
				t.Fatalf("hint=%d Get(%d) = (%d, %v), want (%d, true)", hint, k, v, ok, k^0xdeadbeef)
			}
		}
		for _, k := range special {
			if !m.Delete(k) {
				t.Fatalf("hint=%d Delete(%d) = false, want true", hint, k)
			}
			if m.Delete(k) {
				t.Fatalf("hint=%d second Delete(%d) = true, want false", hint, k)
			}
			if _, ok := m.Get(k); ok {
				t.Fatalf("hint=%d Get(%d) after delete returned ok=true", hint, k)
			}
		}
		if m.Len() != 0 {
			t.Fatalf("hint=%d Len() after deletes = %d, want 0", hint, m.Len())
		}
	}
}

func TestGraderSequentialModelCheck(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hint     int
		keySpace uint64
		ops      int
	}{
		{"small-hot", 0, 256, 50000},
		{"grow-and-churn", 4, 20000, 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(tc.hint)
			model := make(map[uint64]uint64)
			rng := rand.New(rand.NewPCG(42, tc.keySpace))

			for step := range tc.ops {
				k := rng.Uint64N(tc.keySpace)
				switch rng.IntN(10) {
				case 0, 1, 2, 3:
					v := rng.Uint64()
					m.Put(k, v)
					model[k] = v
				case 4, 5, 6:
					gotV, gotOK := m.Get(k)
					wantV, wantOK := model[k]
					if gotOK != wantOK || gotV != wantV {
						t.Fatalf("step %d: Get(%d) = (%d,%v), want (%d,%v)", step, k, gotV, gotOK, wantV, wantOK)
					}
				case 7, 8:
					got := m.Delete(k)
					_, want := model[k]
					delete(model, k)
					if got != want {
						t.Fatalf("step %d: Delete(%d) = %v, want %v", step, k, got, want)
					}
				case 9:
					if got := m.Len(); got != len(model) {
						t.Fatalf("step %d: Len() = %d, want %d", step, got, len(model))
					}
				}
			}

			if got := m.Len(); got != len(model) {
				t.Fatalf("final Len() = %d, want %d", got, len(model))
			}
			for k, wantV := range model {
				gotV, ok := m.Get(k)
				if !ok || gotV != wantV {
					t.Fatalf("final Get(%d) = (%d,%v), want (%d,true)", k, gotV, ok, wantV)
				}
			}
		})
	}
}

func TestGraderConcurrentPartitionedModelCheck(t *testing.T) {
	const (
		workers = 32
		keysPer = 512
		opsPer  = 5000
	)

	m := New(64)
	models := make([]map[uint64]uint64, workers)
	var wg sync.WaitGroup
	wg.Add(workers)

	for w := range workers {
		models[w] = make(map[uint64]uint64)
		go func(id int) {
			defer wg.Done()
			model := models[id]
			rng := rand.New(rand.NewPCG(uint64(id+1), 0xfeedface))
			for step := range opsPer {
				k := uint64(id) + rng.Uint64N(keysPer)*workers
				switch rng.IntN(10) {
				case 0, 1, 2, 3:
					v := rng.Uint64()
					m.Put(k, v)
					model[k] = v
				case 4, 5, 6, 7:
					gotV, gotOK := m.Get(k)
					wantV, wantOK := model[k]
					if gotOK != wantOK || gotV != wantV {
						t.Errorf("worker %d step %d: Get(%d) = (%d,%v), want (%d,%v)", id, step, k, gotV, gotOK, wantV, wantOK)
						return
					}
				case 8:
					got := m.Delete(k)
					_, want := model[k]
					delete(model, k)
					if got != want {
						t.Errorf("worker %d step %d: Delete(%d) = %v, want %v", id, step, k, got, want)
						return
					}
				case 9:
					_ = m.Len()
				}
			}
		}(w)
	}
	wg.Wait()

	wantLen := 0
	for _, model := range models {
		wantLen += len(model)
		for k, wantV := range model {
			gotV, ok := m.Get(k)
			if !ok || gotV != wantV {
				t.Fatalf("final Get(%d) = (%d,%v), want (%d,true)", k, gotV, ok, wantV)
			}
		}
	}
	if got := m.Len(); got != wantLen {
		t.Fatalf("final Len() = %d, want %d", got, wantLen)
	}
}

func TestGraderConcurrentSharedKeys(t *testing.T) {
	const (
		workers = 64
		keys    = 64
		opsPer  = 2000
	)

	m := New(keys)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(id+100), 0x1337))
			for range opsPer {
				k := rng.Uint64N(keys)
				switch rng.IntN(10) {
				case 0, 1:
					m.Put(k, k*1000+uint64(id))
				case 2:
					m.Delete(k)
				default:
					if v, ok := m.Get(k); ok {
						if v/1000 != k || v%1000 >= workers {
							t.Errorf("corrupt value for key %d: %d", k, v)
							return
						}
					}
				}
			}
		}(w)
	}
	wg.Wait()

	for k := range uint64(keys) {
		m.Delete(k)
	}
	if m.Len() != 0 {
		t.Fatalf("Len() after clearing all keys = %d, want 0", m.Len())
	}
}

func BenchmarkGet(b *testing.B) {
	const n = 65536
	m := New(n)
	for i := range uint64(n) {
		m.Put(i, i*3+7)
	}
	var sink uint64
	b.ResetTimer()
	for i := range b.N {
		k := uint64(i) & (n*2 - 1)
		if v, ok := m.Get(k); ok {
			sink += v
		}
	}
	b.StopTimer()
	_ = sink
}

func BenchmarkReadHeavy(b *testing.B) {
	const keySpace = 65536
	for _, threads := range []int{1, 8, 64, 256, 1000} {
		b.Run(fmt.Sprintf("threads=%d", threads), func(b *testing.B) {
			m := New(keySpace)
			for i := range uint64(keySpace) {
				if i&1 == 0 {
					m.Put(i, i^0x5a5a)
				}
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
					r := rand.New(rand.NewPCG(uint64(id+1), uint64(ops+13)))
					var sink uint64
					ready.Done()
					<-startCh
					for range ops {
						x := r.Uint64()
						k := x & (keySpace - 1)
						op := (x >> 16) % 10
						if op < 9 {
							if v, ok := m.Get(k); ok {
								sink += v
							}
						} else if (x>>24)&1 == 0 {
							m.Put(k, x)
						} else {
							m.Delete(k)
						}
					}
					_ = sink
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
