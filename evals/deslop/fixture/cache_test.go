package ttlcache_test

import (
	"sync"
	"testing"
	"time"

	"ttlcache"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestBasicSetGetDelete(t *testing.T) {
	clk := newFakeClock()
	c := ttlcache.NewWithClock[string, int](10, time.Minute, clk.Now)

	if _, ok := c.Get("missing"); ok {
		t.Fatal("expected miss for absent key")
	}

	c.Set("a", 1)
	c.Set("b", 2)
	if got, ok := c.Get("a"); !ok || got != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", got, ok)
	}
	if c.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", c.Len())
	}
	if !c.Delete("a") {
		t.Fatal("Delete(a) = false, want true")
	}
	if c.Delete("a") {
		t.Fatal("second Delete(a) = true, want false")
	}
	if c.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", c.Len())
	}
}

func TestTTLExpirationAndPurge(t *testing.T) {
	clk := newFakeClock()
	c := ttlcache.NewWithClock[string, string](10, 10*time.Second, clk.Now)

	c.Set("short", "v1")
	c.SetWithTTL("long", "v2", 30*time.Second)

	clk.Advance(10 * time.Second)
	if _, ok := c.Get("short"); ok {
		t.Fatal("expected short to expire at exact TTL boundary")
	}
	if got, ok := c.Get("long"); !ok || got != "v2" {
		t.Fatalf("Get(long) = (%q, %v), want (v2, true)", got, ok)
	}

	clk.Advance(25 * time.Second)
	if n := c.PurgeExpired(); n != 1 {
		t.Fatalf("PurgeExpired() = %d, want 1", n)
	}
	if c.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", c.Len())
	}
	st := c.Stats()
	if st.Expirations != 2 {
		t.Fatalf("Expirations = %d, want 2", st.Expirations)
	}
}

func TestLRUEviction(t *testing.T) {
	clk := newFakeClock()
	c := ttlcache.NewWithClock[string, int](2, 0, clk.Now)

	c.Set("a", 1)
	c.Set("b", 2)
	if _, ok := c.Get("a"); !ok {
		t.Fatal("expected hit for a")
	}
	c.Set("c", 3) // evicts b

	if _, ok := c.Get("b"); ok {
		t.Fatal("expected b to be evicted")
	}
	if got, ok := c.Get("a"); !ok || got != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", got, ok)
	}
	if got, ok := c.Get("c"); !ok || got != 3 {
		t.Fatalf("Get(c) = (%d, %v), want (3, true)", got, ok)
	}
	if st := c.Stats(); st.Evictions != 1 {
		t.Fatalf("Evictions = %d, want 1", st.Evictions)
	}
}
