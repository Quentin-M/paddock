package cmap;

public final class VisibleTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    public static void main(String[] args) {
        LongMap m = new ConcurrentLongMap();
        check(m.size() == 0, "expected initial size 0");
        check(m.get(0L, -1L) == -1L, "expected missing for key 0");

        m.put(0L, 42L);
        m.put(Long.MIN_VALUE, 0L);
        m.put(Long.MAX_VALUE, -99L);
        check(m.size() == 3, "expected size 3, got " + m.size());
        check(m.get(0L, -1L) == 42L, "expected 42 for key 0");
        check(m.get(Long.MIN_VALUE, -1L) == 0L, "expected 0 for MIN_VALUE");
        check(m.get(Long.MAX_VALUE, -1L) == -99L, "expected -99 for MAX_VALUE");

        m.put(0L, 100L);
        check(m.size() == 3, "overwrite should not change size");
        check(m.get(0L, -1L) == 100L, "expected overwritten value 100");

        check(m.remove(0L), "expected remove(0) true");
        check(!m.remove(0L), "expected second remove(0) false");
        check(m.size() == 2, "expected size 2 after remove");
        check(m.get(0L, -1L) == -1L, "expected missing after remove");

        System.out.println("VisibleTest OK");
    }
}
