package hotpath;

import java.util.Arrays;
import java.util.Locale;
import java.util.SplittableRandom;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderBench {
    static final int LEVELS = 1 << 16;
    static final int TOTAL_SLOTS = 1 << 20;
    static final int MAX_LIMIT = 1000;
    static final int BATCH = 64;
    static volatile long blackhole;

    static final class Result {
        double nsPerOp;
        double opsPerSec;
        double p99NsPerOp;
    }

    static Result run(long[] levels, long[] limits, int threads, long totalOps, long seed) throws InterruptedException {
        int slots = TOTAL_SLOTS / threads;
        RiskBook book = new RiskBook(levels, limits, threads, slots);
        long lo = levels[0] - 64;
        long span = levels[levels.length - 1] + 64 - lo;
        long opsPerThread = totalOps / threads;
        int batches = (int) (opsPerThread / BATCH);
        long[][] lat = new long[threads][];
        CountDownLatch ready = new CountDownLatch(threads);
        CountDownLatch go = new CountDownLatch(1);
        AtomicReference<Throwable> err = new AtomicReference<>();
        Thread[] ts = new Thread[threads];
        SplittableRandom seeds = new SplittableRandom(seed);
        for (int t = 0; t < threads; t++) {
            final int shard = t;
            final long tseed = seeds.nextLong() | 1;
            ts[t] = new Thread(() -> {
                try {
                    long x = tseed;
                    for (int s = 0; s < slots; s++) {
                        x ^= x << 13;
                        x ^= x >>> 7;
                        x ^= x << 17;
                        book.submit(shard, s, lo + Long.remainderUnsigned(x, span), 1 + (x >>> 40) % MAX_LIMIT);
                    }
                    long[] l = new long[batches];
                    ready.countDown();
                    go.await();
                    long sum = 0;
                    for (int b = 0; b < batches; b++) {
                        long t0 = System.nanoTime();
                        for (int i = 0; i < BATCH; i++) {
                            x ^= x << 13;
                            x ^= x >>> 7;
                            x ^= x << 17;
                            int slot = (int) ((x >>> 32) * slots >>> 32);
                            if ((x & 7) == 0) {
                                sum += book.cancel(shard, slot);
                            } else {
                                long price = lo + Long.remainderUnsigned(x, span);
                                long qty = 1 + ((x >>> 8) & 0xFFFFFF) % (MAX_LIMIT + MAX_LIMIT / 10);
                                sum += book.submit(shard, slot, price, qty);
                            }
                        }
                        l[b] = System.nanoTime() - t0;
                    }
                    lat[shard] = l;
                    blackhole ^= sum ^ book.exposure(shard);
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            }, "bench-" + t);
            ts[t].start();
        }
        ready.await();
        long t0 = System.nanoTime();
        go.countDown();
        for (Thread th : ts) {
            th.join();
        }
        long elapsed = Math.max(1, System.nanoTime() - t0);
        if (err.get() != null) {
            throw new RuntimeException("benchmark failed", err.get());
        }
        long ops = (long) batches * BATCH * threads;
        long[] all = new long[batches * threads];
        for (int t = 0; t < threads; t++) {
            System.arraycopy(lat[t], 0, all, t * batches, batches);
        }
        Arrays.sort(all);
        Result r = new Result();
        r.nsPerOp = (double) elapsed / ops;
        r.opsPerSec = ops / (elapsed / 1e9);
        r.p99NsPerOp = (double) all[(int) (all.length * 0.99)] / BATCH;
        return r;
    }

    public static void main(String[] args) throws Exception {
        SplittableRandom rnd = new SplittableRandom(42);
        long[] levels = new long[LEVELS];
        long[] limits = new long[LEVELS];
        long p = 1_000_000;
        for (int i = 0; i < LEVELS; i++) {
            p += 1 + rnd.nextInt(64);
            levels[i] = p;
            limits[i] = 1 + rnd.nextInt(MAX_LIMIT);
        }
        int cores = 18;
        run(levels, limits, 1, 4_000_000, 1);
        run(levels, limits, cores, 8_000_000, 2);
        int[] configs = {1, cores, 1000};
        long[] ops = {20_000_000, 60_000_000, 60_000_000};
        for (int c = 0; c < configs.length; c++) {
            for (int rep = 0; rep < 3; rep++) {
                Result r = run(levels, limits, configs[c], ops[c], 100 + rep);
                System.out.printf(Locale.ROOT, "BenchmarkHot/threads=%d %d %.2f ns/op %.4e ops/s %.2f p99-ns/op%n",
                    configs[c], ops[c], r.nsPerOp, r.opsPerSec, r.p99NsPerOp);
            }
        }
    }
}
