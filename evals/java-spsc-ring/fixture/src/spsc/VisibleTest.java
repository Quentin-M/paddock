package spsc;

public final class VisibleTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    public static void main(String[] args) {
        LongSpscRing ring = new LongSpscRing(4);
        check(ring.capacity() == 4, "expected capacity 4");
        check(ring.isEmpty(), "expected empty");
        check(ring.size() == 0, "expected size 0");
        check(ring.poll(-1L) == -1L, "expected empty sentinel");

        for (long i = 0; i < 4; i++) {
            check(ring.offer(i + 10L), "offer failed at " + i);
        }
        check(!ring.offer(99L), "expected offer false when full");
        check(ring.size() == 4, "expected size 4");
        check(!ring.isEmpty(), "expected non-empty");

        for (long i = 0; i < 4; i++) {
            check(ring.poll(-1L) == i + 10L, "poll mismatch at " + i);
        }
        check(ring.poll(-1L) == -1L, "expected empty after drain");
        check(ring.isEmpty(), "expected empty after drain");
        System.out.println("VisibleTest OK");
    }
}
