package ttlcache_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"ttlcache"
)

type graderClock struct {
	mu  sync.Mutex
	now time.Time
}

func newGraderClock() *graderClock {
	return &graderClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *graderClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *graderClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestGraderBehaviorSystemAndNilClock(t *testing.T) {
	c := ttlcache.New[string, int](8, 25*time.Millisecond)
	c.Set("k", 42)
	if v, ok := c.Get("k"); !ok || v != 42 {
		t.Fatalf("Get(k) = (%d, %v), want (42, true)", v, ok)
	}
	time.Sleep(40 * time.Millisecond)
	if _, ok := c.Get("k"); ok {
		t.Fatal("expected key to expire under real system clock")
	}

	cNil := ttlcache.NewWithClock[string, int](4, 0, nil)
	cNil.Set("x", 7)
	if v, ok := cNil.Get("x"); !ok || v != 7 {
		t.Fatalf("nil clock Get(x) = (%d, %v), want (7, true)", v, ok)
	}
}

func TestGraderBehaviorZeroValuesAndNegativeConfig(t *testing.T) {
	clk := newGraderClock()
	c := ttlcache.NewWithClock[int, string](-5, -time.Second, clk.Now)

	// Zero-value key and value must be distinguished from a miss.
	if _, ok := c.Get(0); ok {
		t.Fatal("expected miss on zero key before insert")
	}
	c.Set(0, "")
	if v, ok := c.Get(0); !ok || v != "" {
		t.Fatalf("Get(0) = (%q, %v), want (\"\", true)", v, ok)
	}

	// Negative maxEntries means unbounded, negative defaultTTL means no expiry.
	for i := 1; i <= 200; i++ {
		c.Set(i, fmt.Sprintf("v%d", i))
	}
	clk.Advance(24 * time.Hour)
	if c.Len() != 201 {
		t.Fatalf("Len() = %d, want 201", c.Len())
	}
	if n := c.PurgeExpired(); n != 0 {
		t.Fatalf("PurgeExpired() = %d, want 0", n)
	}
	if st := c.Stats(); st.Evictions != 0 || st.Expirations != 0 {
		t.Fatalf("unexpected evictions/expirations: %+v", st)
	}
}

func TestGraderBehaviorTTLBoundariesAndOverrides(t *testing.T) {
	clk := newGraderClock()
	c := ttlcache.NewWithClock[string, int](10, 10*time.Second, clk.Now)

	c.Set("def", 1)
	c.SetWithTTL("short", 2, 5*time.Second)
	c.SetWithTTL("long", 3, 20*time.Second)
	c.SetWithTTL("forever0", 4, 0)
	c.SetWithTTL("foreverNeg", 5, -3*time.Second)

	// 1ns before short expiry: still alive.
	clk.Advance(5*time.Second - time.Nanosecond)
	if v, ok := c.Get("short"); !ok || v != 2 {
		t.Fatalf("short should be live 1ns before expiry, got (%d, %v)", v, ok)
	}

	// At exact short expiry: expired.
	clk.Advance(time.Nanosecond)
	if v, ok := c.Get("short"); ok || v != 0 {
		t.Fatalf("short should expire at exact TTL, got (%d, %v)", v, ok)
	}
	// Second Get on already-removed expired key must not double-count expiration.
	if _, ok := c.Get("short"); ok {
		t.Fatal("short should remain absent")
	}
	st := c.Stats()
	if st.Expirations != 1 || st.Misses != 2 || st.Hits != 1 {
		t.Fatalf("after short expiry stats = %+v, want Hits=1 Misses=2 Expirations=1", st)
	}

	// Advance past default (10s) and long (20s).
	clk.Advance(20 * time.Second)
	// Lazy Len still includes def and long until purged or accessed.
	if c.Len() != 4 {
		t.Fatalf("Len() before purge = %d, want 4", c.Len())
	}
	if n := c.PurgeExpired(); n != 2 {
		t.Fatalf("PurgeExpired() = %d, want 2", n)
	}
	if n := c.PurgeExpired(); n != 0 {
		t.Fatalf("second PurgeExpired() = %d, want 0", n)
	}
	if c.Len() != 2 {
		t.Fatalf("Len() after purge = %d, want 2", c.Len())
	}
	if v, ok := c.Get("forever0"); !ok || v != 4 {
		t.Fatalf("forever0 = (%d, %v), want (4, true)", v, ok)
	}
	if v, ok := c.Get("foreverNeg"); !ok || v != 5 {
		t.Fatalf("foreverNeg = (%d, %v), want (5, true)", v, ok)
	}
}

func TestGraderBehaviorDeleteExpiredAndMissing(t *testing.T) {
	clk := newGraderClock()
	c := ttlcache.NewWithClock[string, int](10, 5*time.Second, clk.Now)

	if c.Delete("nope") {
		t.Fatal("Delete(nope) = true, want false")
	}

	c.Set("live", 1)
	c.Set("stale", 2)
	if !c.Delete("live") {
		t.Fatal("Delete(live) = false, want true")
	}
	if c.Delete("live") {
		t.Fatal("second Delete(live) = true, want false")
	}

	clk.Advance(5 * time.Second)
	if c.Delete("stale") {
		t.Fatal("Delete(stale) = true, want false for expired entry")
	}
	if c.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", c.Len())
	}
	// Repeating Delete on stale must not increment Expirations again.
	if c.Delete("stale") {
		t.Fatal("second Delete(stale) = true, want false")
	}
	st := c.Stats()
	if st.Expirations != 1 || st.Hits != 0 || st.Misses != 0 || st.Evictions != 0 {
		t.Fatalf("stats = %+v, want Expirations=1 and other counters 0", st)
	}
}

func TestGraderBehaviorLRUAndOverwrite(t *testing.T) {
	clk := newGraderClock()
	c := ttlcache.NewWithClock[string, int](3, 10*time.Second, clk.Now)

	c.Set("a", 1)
	c.Set("b", 2)
	c.Set("c", 3)

	// Touch "a" via Get -> order MRU..LRU: a, c, b.
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v)", v, ok)
	}
	// Overwrite "b" via Set -> promotes b to MRU, no eviction -> order: b, a, c.
	c.Set("b", 20)
	if st := c.Stats(); st.Evictions != 0 {
		t.Fatalf("overwrite caused eviction: %+v", st)
	}

	// Insert "d" -> evicts "c" -> order: d, b, a.
	c.Set("d", 4)
	if _, ok := c.Get("c"); ok {
		t.Fatal("expected c to be evicted")
	}

	// Delete "a" leaves 2 items (d, b); inserting "e" must not evict.
	if !c.Delete("a") {
		t.Fatal("expected Delete(a) = true")
	}
	c.Set("e", 5)
	if st := c.Stats(); st.Evictions != 1 {
		t.Fatalf("Evictions = %d, want 1", st.Evictions)
	}

	// Overwriting an expired entry refreshes its TTL without counting expiration or eviction.
	clk.Advance(10 * time.Second)
	c.SetWithTTL("b", 200, 30*time.Second)
	if v, ok := c.Get("b"); !ok || v != 200 {
		t.Fatalf("refreshed b = (%d, %v), want (200, true)", v, ok)
	}
	if st := c.Stats(); st.Expirations != 0 || st.Evictions != 1 {
		t.Fatalf("unexpected stats after refresh: %+v", st)
	}
}

func TestGraderBehaviorCapacityOneAndClear(t *testing.T) {
	clk := newGraderClock()
	c := ttlcache.NewWithClock[string, int](1, 0, clk.Now)

	c.Set("a", 1)
	c.Set("a", 10)
	if c.Len() != 1 || c.Stats().Evictions != 0 {
		t.Fatalf("cap=1 overwrite failed: len=%d stats=%+v", c.Len(), c.Stats())
	}
	c.Set("b", 2)
	if c.Len() != 1 || c.Stats().Evictions != 1 {
		t.Fatalf("cap=1 eviction failed: len=%d stats=%+v", c.Len(), c.Stats())
	}
	if _, ok := c.Get("a"); ok {
		t.Fatal("a should have been evicted")
	}
	if v, ok := c.Get("b"); !ok || v != 2 {
		t.Fatalf("Get(b) = (%d, %v), want (2, true)", v, ok)
	}

	beforeClear := c.Stats()
	c.Clear()
	if c.Len() != 0 {
		t.Fatalf("Len() after Clear = %d, want 0", c.Len())
	}
	if _, ok := c.Get("b"); ok {
		t.Fatal("b should be absent after Clear")
	}
	afterClear := c.Stats()
	if afterClear.Hits != beforeClear.Hits ||
		afterClear.Evictions != beforeClear.Evictions ||
		afterClear.Expirations != beforeClear.Expirations ||
		afterClear.Misses != beforeClear.Misses+1 {
		t.Fatalf("Clear reset stats: before=%+v after=%+v", beforeClear, afterClear)
	}

	// Cache remains fully functional after Clear.
	c.Set("c", 3)
	c.Set("d", 4)
	if v, ok := c.Get("d"); !ok || v != 4 {
		t.Fatalf("Get(d) after Clear = (%d, %v), want (4, true)", v, ok)
	}
	if c.Stats().Evictions != beforeClear.Evictions+1 {
		t.Fatalf("eviction after Clear not counted: %+v", c.Stats())
	}
}

func TestGraderBehaviorConcurrentStress(t *testing.T) {
	clk := newGraderClock()
	const maxEntries = 64
	c := ttlcache.NewWithClock[int, int](maxEntries, 50*time.Millisecond, clk.Now)

	var wg sync.WaitGroup
	for g := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 400 {
				k := (id*37 + i) % 128
				switch i % 7 {
				case 0, 1:
					c.Set(k, i)
				case 2:
					c.SetWithTTL(k, i, time.Duration(i%3)*25*time.Millisecond)
				case 3:
					c.Get(k)
				case 4:
					c.Delete(k)
				case 5:
					if n := c.Len(); n < 0 || n > maxEntries {
						t.Errorf("Len() = %d out of [0, %d]", n, maxEntries)
					}
					_ = c.Stats()
				case 6:
					if i%28 == 6 {
						clk.Advance(10 * time.Millisecond)
						c.PurgeExpired()
					}
				}
			}
		}(g)
	}
	wg.Wait()
	c.Clear()
	if c.Len() != 0 {
		t.Fatalf("Len() after final Clear = %d, want 0", c.Len())
	}
}
