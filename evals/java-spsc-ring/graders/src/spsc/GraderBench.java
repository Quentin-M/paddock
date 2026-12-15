package spsc;

import java.util.Locale;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderBench {
    private static volatile long blackhole;

    private static double[] runTransfer(int capacity, long count) throws InterruptedException {
        final LongSpscRing ring = new LongSpscRing(capacity);
        final CountDownLatch ready = new CountDownLatch(2);
        final CountDownLatch go = new CountDownLatch(1);
        final AtomicReference<Throwable> err = new AtomicReference<>();
        final long deadline = System.nanoTime() + 10_000_000_000L;

        Thread producer = new Thread(() -> {
            ready.countDown();
            try {
                go.await();
                for (long i = 0; i < count; i++) {
                    int spins = 0;
                    while (!ring.offer(i)) {
                        if ((++spins & 0xFFFF) == 0 && System.nanoTime() > deadline) {
                            throw new AssertionError("producer timed out at " + i);
                        }
                        Thread.onSpinWait();
                    }
                }
            } catch (Throwable ex) {
                err.compareAndSet(null, ex);
            }
        }, "bench-prod");

        Thread consumer = new Thread(() -> {
            ready.countDown();
            try {
                go.await();
                long sum = 0;
                for (long i = 0; i < count; i++) {
                    long v;
                    int spins = 0;
                    while ((v = ring.poll(-1L)) == -1L) {
                        if ((++spins & 0xFFFF) == 0 && System.nanoTime() > deadline) {
                            throw new AssertionError("consumer timed out at " + i);
                        }
                        Thread.onSpinWait();
                    }
                    sum += v;
                }
                long expectedSum = (count - 1) * count / 2;
                if (sum != expectedSum) {
                    throw new AssertionError("checksum mismatch: got=" + sum + " expected=" + expectedSum);
                }
                blackhole ^= sum;
            } catch (Throwable ex) {
                err.compareAndSet(null, ex);
            }
        }, "bench-cons");

        producer.start();
        consumer.start();
        ready.await();

        long t0 = System.nanoTime();
        go.countDown();
        producer.join();
        consumer.join();
        long elapsedNs = Math.max(1L, System.nanoTime() - t0);

        if (err.get() != null) {
            throw new RuntimeException("Benchmark failed", err.get());
        }
        double nsPerOp = (double) elapsedNs / (double) count;
        double opsPerSec = (double) count / ((double) elapsedNs / 1e9);
        return new double[]{nsPerOp, opsPerSec};
    }

    public static void main(String[] args) throws Exception {
        // Warm-up phase
        runTransfer(8192, 10_000_000L);
        runTransfer(8192, 10_000_000L);

        for (int r = 0; r < 3; r++) {
            double[] res = runTransfer(8192, 50_000_000L);
            System.out.printf(
                Locale.ROOT,
                "BenchmarkTransfer 1 %.2f ns/op %.3e ops/s%n",
                res[0],
                res[1]
            );
        }
    }
}
