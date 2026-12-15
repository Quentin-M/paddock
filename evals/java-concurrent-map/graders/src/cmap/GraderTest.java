package cmap;

import java.util.HashMap;
import java.util.Random;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    private static void testEdgeKeysAndCollisions() {
        LongMap m = new ConcurrentLongMap();
        long[] keys = {
            0L, 1L, -1L, Long.MIN_VALUE, Long.MAX_VALUE,
            1L << 16, 2L << 16, 3L << 16, 1L << 32, 2L << 32, -1L << 32,
            0x5555555555555555L, 0xAAAAAAAAAAAAAAAAL
        };
        for (int i = 0; i < keys.length; i++) {
            long k = keys[i];
            long v = (i % 3 == 0) ? 0L : (i % 3 == 1 ? Long.MIN_VALUE : Long.MAX_VALUE);
            check(m.get(k, -77L) == -77L, "absent key " + k);
            m.put(k, v);
            // Query with missing == v and missing != v
            check(m.get(k, v) == v, "get with missing==v for " + k);
            check(m.get(k, v ^ 1L) == v, "get with missing!=v for " + k);
        }
        check(m.size() == keys.length, "edge size mismatch: " + m.size());
        for (long k : keys) {
            check(m.remove(k), "expected remove true for " + k);
            check(!m.remove(k), "expected second remove false for " + k);
            check(m.get(k, 12345L) == 12345L, "expected missing after remove for " + k);
        }
        check(m.size() == 0, "expected size 0 after removing all edge keys");
    }

    private static void testSequentialModel() {
        LongMap m = new ConcurrentLongMap();
        HashMap<Long, Long> ref = new HashMap<>();
        Random rng = new Random(0xC0FFEE1234L);
        final long missing = 0x7EADBEEFCAFEBABEL;

        for (int i = 0; i < 150_000; i++) {
            long k = rng.nextInt(4000) - 2000L;
            if (i % 97 == 0) {
                k = rng.nextLong();
            }
            int op = rng.nextInt(10);
            if (op < 4) {
                long got = m.get(k, missing);
                Long exp = ref.get(k);
                long expVal = exp == null ? missing : exp;
                check(got == expVal, "get mismatch at step " + i + " key=" + k + " got=" + got + " exp=" + expVal);
            } else if (op < 8) {
                long v = rng.nextLong();
                m.put(k, v);
                ref.put(k, v);
            } else {
                boolean got = m.remove(k);
                boolean exp = ref.remove(k) != null;
                check(got == exp, "remove mismatch at step " + i + " key=" + k + " got=" + got + " exp=" + exp);
            }
            if ((i & 255) == 0) {
                check(m.size() == ref.size(), "size mismatch at step " + i + " got=" + m.size() + " exp=" + ref.size());
            }
        }
        check(m.size() == ref.size(), "final model size mismatch");
        for (var e : ref.entrySet()) {
            check(m.get(e.getKey(), missing) == e.getValue(), "final value mismatch for key " + e.getKey());
        }
    }

    private static void testTombstoneChurn() {
        LongMap m = new ConcurrentLongMap();
        for (long i = 0; i < 200_000; i++) {
            m.put(i, i * 31L + 7L);
            check(m.get(i, -1L) == i * 31L + 7L, "churn get failed at " + i);
            check(m.remove(i), "churn remove failed at " + i);
        }
        check(m.size() == 0, "expected size 0 after churn, got " + m.size());
        for (long i = 0; i < 1000; i++) {
            check(m.get(i, -9L) == -9L, "churn leftover key " + i);
        }
    }

    private static void testConcurrentDisjointNoLoss() throws InterruptedException {
        final int threads = 16;
        final int perThread = 10_000;
        final LongMap m = new ConcurrentLongMap();
        final CountDownLatch go = new CountDownLatch(1);
        final AtomicReference<Throwable> err = new AtomicReference<>();
        Thread[] ts = new Thread[threads];

        for (int t = 0; t < threads; t++) {
            final int tid = t;
            ts[t] = new Thread(() -> {
                try {
                    go.await();
                    long base = (long) tid * perThread;
                    for (int i = 0; i < perThread; i++) {
                        long k = base + i;
                        m.put(k, k ^ 0x123456789ABCDEF0L);
                    }
                    for (int i = 0; i < perThread; i++) {
                        long k = base + i;
                        long got = m.get(k, -1L);
                        check(got == (k ^ 0x123456789ABCDEF0L), "disjoint read1 mismatch k=" + k);
                    }
                    for (int i = 0; i < perThread; i++) {
                        long k = base + i;
                        if ((i & 1) == 0) {
                            m.put(k, k * 7L + 13L);
                        } else {
                            check(m.remove(k), "disjoint remove failed k=" + k);
                            check(!m.remove(k), "disjoint double remove k=" + k);
                        }
                    }
                    for (int i = 0; i < perThread; i++) {
                        long k = base + i;
                        if ((i & 1) == 0) {
                            check(m.get(k, -1L) == k * 7L + 13L, "disjoint read2 mismatch k=" + k);
                        } else {
                            check(m.get(k, -1L) == -1L, "disjoint removed key still present k=" + k);
                        }
                    }
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            });
            ts[t].start();
        }

        go.countDown();
        for (Thread th : ts) {
            th.join();
        }
        if (err.get() != null) {
            throw new AssertionError("disjoint test failed", err.get());
        }
        check(m.size() == threads * (perThread / 2), "disjoint final size mismatch: " + m.size());
    }

    private static void testConcurrentHotSharedKeys() throws InterruptedException {
        final int threads = 32;
        final int hotKeys = 64;
        final int opsPerThread = 50_000;
        final LongMap m = new ConcurrentLongMap();
        final CountDownLatch go = new CountDownLatch(1);
        final AtomicReference<Throwable> err = new AtomicReference<>();
        final long missing = -1L;
        Thread[] ts = new Thread[threads];

        for (int t = 0; t < threads; t++) {
            final int tid = t;
            ts[t] = new Thread(() -> {
                try {
                    go.await();
                    long rng = 0x9E3779B97F4A7C15L * (tid + 1);
                    for (int i = 0; i < opsPerThread; i++) {
                        rng ^= rng >>> 12;
                        rng ^= rng << 25;
                        rng ^= rng >>> 27;
                        long x = rng * 0x2545F4914F6CDD1DL;
                        int k = (int) (x & (hotKeys - 1));
                        int action = (int) ((x >>> 10) & 7);
                        if (action < 5) {
                            long v = m.get(k, missing);
                            if (v != missing) {
                                int tag = (int) (v & 0xFFL);
                                check(tag == k, "torn or mismatched read for k=" + k + " got v=" + Long.toHexString(v));
                            }
                        } else if (action < 7) {
                            long v = (((long) tid) << 40) | (((long) i) << 8) | (k & 0xFFL);
                            m.put(k, v);
                        } else {
                            m.remove(k);
                        }
                    }
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            });
            ts[t].start();
        }

        go.countDown();
        for (Thread th : ts) {
            th.join();
        }
        if (err.get() != null) {
            throw new AssertionError("hot shared keys test failed", err.get());
        }

        int present = 0;
        for (int k = 0; k < hotKeys; k++) {
            long v = m.get(k, missing);
            if (v != missing) {
                check((int) (v & 0xFFL) == k, "final value tag mismatch for k=" + k);
                present++;
            }
        }
        check(m.size() == present, "quiescent size mismatch: size()=" + m.size() + " present=" + present);
    }

    private static void testConcurrentResize() throws InterruptedException {
        final int threads = 16;
        final int perThread = 8_000;
        final LongMap m = new ConcurrentLongMap();
        final CountDownLatch go1 = new CountDownLatch(1);
        final AtomicReference<Throwable> err = new AtomicReference<>();

        Thread[] inserters = new Thread[threads];
        for (int t = 0; t < threads; t++) {
            final int tid = t;
            inserters[t] = new Thread(() -> {
                try {
                    go1.await();
                    for (int i = 0; i < perThread; i++) {
                        long k = ((long) i << 4) | tid;
                        m.put(k, k + 100L);
                    }
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            });
            inserters[t].start();
        }
        go1.countDown();
        for (Thread th : inserters) {
            th.join();
        }
        if (err.get() != null) {
            throw new AssertionError("concurrent resize insert failed", err.get());
        }
        int total = threads * perThread;
        check(m.size() == total, "resize insert size mismatch: " + m.size() + " != " + total);
        for (int i = 0; i < total; i++) {
            check(m.get(i, -1L) == i + 100L, "missing key after concurrent resize: " + i);
        }

        final CountDownLatch go2 = new CountDownLatch(1);
        Thread[] removers = new Thread[threads];
        for (int t = 0; t < threads; t++) {
            final int tid = t;
            removers[t] = new Thread(() -> {
                try {
                    go2.await();
                    for (int i = 0; i < perThread; i++) {
                        if ((i & 1) == 1) {
                            long k = ((long) i << 4) | tid;
                            check(m.remove(k), "resize remove failed for " + k);
                        }
                    }
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            });
            removers[t].start();
        }
        go2.countDown();
        for (Thread th : removers) {
            th.join();
        }
        if (err.get() != null) {
            throw new AssertionError("concurrent resize remove failed", err.get());
        }
        check(m.size() == total / 2, "resize final size mismatch: " + m.size());
    }

    public static void main(String[] args) throws Exception {
        testEdgeKeysAndCollisions();
        testSequentialModel();
        testTombstoneChurn();
        testConcurrentDisjointNoLoss();
        testConcurrentHotSharedKeys();
        testConcurrentResize();
        System.out.println("GraderTest PASS");
    }
}
