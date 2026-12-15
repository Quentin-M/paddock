package cmap;

import java.util.Locale;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderBench {
    private static final int KEY_SPACE = 65_536;
    private static final int KEY_MASK = KEY_SPACE - 1;
    private static volatile long blackhole;

    private static LongMap newPopulatedMap() {
        LongMap m = new ConcurrentLongMap();
        for (int i = 0; i < KEY_SPACE; i++) {
            m.put(i, i * 17L + 3L);
        }
        return m;
    }

    private static double[] runMixed(LongMap m, int threads, long durationMs) throws InterruptedException {
        final CountDownLatch ready = new CountDownLatch(threads);
        final CountDownLatch go = new CountDownLatch(1);
        final CountDownLatch done = new CountDownLatch(threads);
        final AtomicLong totalOps = new AtomicLong();
        final AtomicReference<Throwable> err = new AtomicReference<>();
        // Use a volatile holder so JIT cannot hoist the stop check
        final StopHolder stop = new StopHolder();

        Thread[] workers = new Thread[threads];
        for (int t = 0; t < threads; t++) {
            final int tid = t;
            workers[t] = new Thread(() -> {
                long rng = 0x9E3779B97F4A7C15L * (tid + 1) ^ 0xD1B54A32D192ED03L;
                long ops = 0;
                long acc = 0;
                ready.countDown();
                try {
                    go.await();
                    while (!stop.stopped) {
                        for (int b = 0; b < 64; b++) {
                            rng ^= rng >>> 12;
                            rng ^= rng << 25;
                            rng ^= rng >>> 27;
                            long x = rng * 0x2545F4914F6CDD1DL;
                            long k = x & KEY_MASK;
                            int r = (int) ((x >>> 16) & 1023);
                            if (r < 922) {
                                acc += m.get(k, -1L);
                            } else if (r < 973) {
                                m.put(k, x);
                            } else {
                                if (m.remove(k)) {
                                    acc++;
                                }
                            }
                        }
                        ops += 64;
                    }
                    totalOps.addAndGet(ops);
                    blackhole ^= acc;
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                } finally {
                    done.countDown();
                }
            }, "bench-" + tid);
            workers[t].start();
        }

        ready.await();
        long t0 = System.nanoTime();
        go.countDown();
        Thread.sleep(durationMs);
        stop.stopped = true;
        done.await();
        long elapsedNs = Math.max(1L, System.nanoTime() - t0);

        if (err.get() != null) {
            throw new RuntimeException("Benchmark thread failed", err.get());
        }
        long ops = Math.max(1L, totalOps.get());
        double nsPerOp = (double) elapsedNs / (double) ops;
        double opsPerSec = (double) ops / ((double) elapsedNs / 1e9);
        return new double[]{nsPerOp, opsPerSec};
    }

    private static final class StopHolder {
        volatile boolean stopped;
    }

    public static void main(String[] args) throws Exception {
        // Warm-up phase so C2 compiles hot paths before timed runs
        LongMap warm = newPopulatedMap();
        runMixed(warm, 8, 800);
        runMixed(warm, 1, 300);

        int[] levels = {1, 8, 64, 256, 1000};
        for (int n : levels) {
            LongMap m = newPopulatedMap();
            for (int r = 0; r < 2; r++) {
                double[] res = runMixed(m, n, 500);
                System.out.printf(
                    Locale.ROOT,
                    "BenchmarkMixed/threads=%d 1 %.2f ns/op %.3e ops/s%n",
                    n,
                    res[0],
                    res[1]
                );
            }
        }
    }
}
