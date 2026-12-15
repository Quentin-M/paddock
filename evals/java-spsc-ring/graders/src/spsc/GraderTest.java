package spsc;

import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    private static void testInvalidCapacities() {
        int[] bad = {-8, -1, 0, 1, 3, 5, 6, 7, 12, 100};
        for (int c : bad) {
            boolean threw = false;
            try {
                new LongSpscRing(c);
            } catch (IllegalArgumentException expected) {
                threw = true;
            }
            check(threw, "expected IllegalArgumentException for capacity " + c);
        }
    }

    private static void testSingleThreadedWraparoundAndEdges() {
        LongSpscRing ring = new LongSpscRing(2);
        long[] specials = {0L, -1L, 1L, Long.MIN_VALUE, Long.MAX_VALUE, 0x123456789ABCDEF0L};
        for (long v : specials) {
            long sentinel = v ^ 0x5555555555555555L;
            check(ring.offer(v), "offer failed for " + v);
            check(ring.size() == 1, "expected size 1");
            check(!ring.isEmpty(), "expected non-empty");
            check(ring.poll(sentinel) == v, "poll mismatch for " + v);
            check(ring.poll(sentinel) == sentinel, "expected empty sentinel");
            check(ring.size() == 0 && ring.isEmpty(), "expected empty");
        }

        LongSpscRing r8 = new LongSpscRing(8);
        long nextWrite = 0;
        long nextRead = 0;
        for (int round = 0; round < 500; round++) {
            int batch = (round % 7) + 1;
            for (int i = 0; i < batch; i++) {
                if (r8.offer(nextWrite)) {
                    nextWrite++;
                }
            }
            int drain = ((round * 3) % 7) + 1;
            for (int i = 0; i < drain; i++) {
                long v = r8.poll(-1L);
                if (v != -1L) {
                    check(v == nextRead, "wraparound order mismatch got=" + v + " exp=" + nextRead);
                    nextRead++;
                }
            }
            check(r8.size() == (int) (nextWrite - nextRead), "wraparound size mismatch");
        }
        while (nextRead < nextWrite) {
            long v = r8.poll(-1L);
            check(v == nextRead, "final drain mismatch");
            nextRead++;
        }
        check(r8.isEmpty() && r8.size() == 0, "expected empty after full drain");
    }

    private static void testConcurrentOrderedTransfer(int capacity, long count) throws InterruptedException {
        final LongSpscRing ring = new LongSpscRing(capacity);
        final CountDownLatch go = new CountDownLatch(1);
        final AtomicReference<Throwable> err = new AtomicReference<>();
        final long deadline = System.nanoTime() + 15_000_000_000L;

        Thread producer = new Thread(() -> {
            try {
                go.await();
                for (long i = 0; i < count; i++) {
                    int spins = 0;
                    while (!ring.offer(i)) {
                        if ((++spins & 0xFFFF) == 0 && System.nanoTime() > deadline) {
                            throw new AssertionError("producer timed out at item " + i);
                        }
                        Thread.onSpinWait();
                    }
                }
            } catch (Throwable ex) {
                err.compareAndSet(null, ex);
            }
        }, "spsc-producer");

        Thread consumer = new Thread(() -> {
            try {
                go.await();
                for (long expected = 0; expected < count; expected++) {
                    long got;
                    int spins = 0;
                    while ((got = ring.poll(-1L)) == -1L) {
                        if ((++spins & 0xFFFF) == 0 && System.nanoTime() > deadline) {
                            throw new AssertionError("consumer timed out at item " + expected);
                        }
                        Thread.onSpinWait();
                    }
                    if (got != expected) {
                        throw new AssertionError("ordered transfer mismatch: expected=" + expected + " got=" + got);
                    }
                }
            } catch (Throwable ex) {
                err.compareAndSet(null, ex);
            }
        }, "spsc-consumer");

        producer.start();
        consumer.start();
        go.countDown();
        producer.join();
        consumer.join();

        if (err.get() != null) {
            throw new AssertionError("concurrent transfer failed (cap=" + capacity + ")", err.get());
        }
        check(ring.isEmpty(), "ring not empty after transfer");
        check(ring.size() == 0, "ring size not 0 after transfer: " + ring.size());
        check(ring.poll(-1L) == -1L, "ring still returned item after transfer");
    }

    public static void main(String[] args) throws Exception {
        testInvalidCapacities();
        testSingleThreadedWraparoundAndEdges();
        testConcurrentOrderedTransfer(16, 2_000_000L);
        testConcurrentOrderedTransfer(1024, 10_000_000L);
        System.out.println("GraderTest PASS");
    }
}
