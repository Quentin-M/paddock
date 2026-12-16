package hotpath;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.SplittableRandom;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicReference;

public final class GraderTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    private interface Body {
        void run();
    }

    private static void expectThrows(Class<? extends Throwable> type, String what, Body body) {
        try {
            body.run();
        } catch (Throwable t) {
            if (type.isInstance(t)) {
                return;
            }
            throw new AssertionError(what + ": expected " + type.getSimpleName() + ", got " + t, t);
        }
        throw new AssertionError(what + ": expected " + type.getSimpleName());
    }

    static int lowerBound(long[] levels, long price) {
        int lo = 0;
        int hi = levels.length;
        while (lo < hi) {
            int mid = (lo + hi) >>> 1;
            if (levels[mid] < price) {
                lo = mid + 1;
            } else {
                hi = mid;
            }
        }
        return lo;
    }

    static long[] randomLevels(SplittableRandom rnd, int n, long start, int maxGap) {
        long[] levels = new long[n];
        long p = start;
        for (int i = 0; i < n; i++) {
            p += 1 + rnd.nextInt(maxGap);
            levels[i] = p;
        }
        return levels;
    }

    static long[] randomLimits(SplittableRandom rnd, int n, int max) {
        long[] limits = new long[n];
        for (int i = 0; i < n; i++) {
            limits[i] = rnd.nextInt(10) == 0 ? 0 : 1 + rnd.nextInt(max);
        }
        return limits;
    }

    /** Straightforward single-shard model of the RiskBook contract. */
    static final class ShardModel {
        final long[] levels;
        final long[] limits;
        final boolean[] live;
        final long[] price;
        final long[] qty;
        final int[] level;
        final long[] seq;
        long accepted;
        long rejected;
        long cancelled;
        long exposure;
        long lastSeq;

        ShardModel(long[] levels, long[] limits, int slots) {
            this.levels = levels;
            this.limits = limits;
            live = new boolean[slots];
            price = new long[slots];
            qty = new long[slots];
            level = new int[slots];
            seq = new long[slots];
        }

        boolean accepts(long p, long q) {
            int l = lowerBound(levels, p);
            return q > 0 && l < levels.length && q <= limits[l];
        }

        void submit(int slot, long p, long q, long got, String ctx) {
            if (!accepts(p, q)) {
                check(got == -1, ctx + ": expected rejection (-1), got " + got);
                rejected++;
                return;
            }
            check(got > 0, ctx + ": expected positive sequence, got " + got);
            check(got > lastSeq, ctx + ": sequence " + got + " not increasing within shard after " + lastSeq);
            lastSeq = got;
            if (live[slot]) {
                exposure -= qty[slot];
            }
            live[slot] = true;
            price[slot] = p;
            qty[slot] = q;
            level[slot] = lowerBound(levels, p);
            seq[slot] = got;
            accepted++;
            exposure += q;
        }

        long cancel(int slot) {
            if (!live[slot]) {
                return 0;
            }
            live[slot] = false;
            cancelled++;
            exposure -= qty[slot];
            return qty[slot];
        }

        void verify(RiskBook book, int shard, String ctx) {
            check(book.accepted(shard) == accepted, ctx + ": accepted " + book.accepted(shard) + " want " + accepted);
            check(book.rejected(shard) == rejected, ctx + ": rejected " + book.rejected(shard) + " want " + rejected);
            check(book.cancelled(shard) == cancelled, ctx + ": cancelled " + book.cancelled(shard) + " want " + cancelled);
            check(book.exposure(shard) == exposure, ctx + ": exposure " + book.exposure(shard) + " want " + exposure);
            for (int s = 0; s < live.length; s++) {
                verifySlot(book, shard, s, ctx);
            }
        }

        void verifySlot(RiskBook book, int shard, int s, String ctx) {
            String at = ctx + " shard=" + shard + " slot=" + s;
            if (live[s]) {
                check(book.qty(shard, s) == qty[s], at + ": qty " + book.qty(shard, s) + " want " + qty[s]);
                check(book.price(shard, s) == price[s], at + ": price " + book.price(shard, s) + " want " + price[s]);
                check(book.level(shard, s) == level[s], at + ": level " + book.level(shard, s) + " want " + level[s]);
                check(book.sequence(shard, s) == seq[s], at + ": sequence " + book.sequence(shard, s) + " want " + seq[s]);
            } else {
                check(book.qty(shard, s) == 0, at + ": empty slot qty " + book.qty(shard, s));
                check(book.price(shard, s) == 0, at + ": empty slot price " + book.price(shard, s));
                check(book.level(shard, s) == -1, at + ": empty slot level " + book.level(shard, s));
                check(book.sequence(shard, s) == 0, at + ": empty slot sequence " + book.sequence(shard, s));
            }
        }
    }

    static long randomPrice(SplittableRandom rnd, long[] levels) {
        int r = rnd.nextInt(10);
        long lo = levels[0];
        long hi = levels[levels.length - 1];
        if (r == 0) {
            return levels[rnd.nextInt(levels.length)];
        }
        if (r == 1) {
            long l = levels[rnd.nextInt(levels.length)];
            return rnd.nextBoolean() ? l - 1 : l + 1;
        }
        if (r == 2) {
            return hi + 1 + rnd.nextInt(1000);
        }
        if (r == 3) {
            return lo - 1 - rnd.nextInt(1000);
        }
        if (r == 4) {
            return rnd.nextBoolean() ? Long.MAX_VALUE : Long.MIN_VALUE;
        }
        return lo + rnd.nextLong(hi - lo + 1);
    }

    static long randomQty(SplittableRandom rnd, int maxLimit) {
        int r = rnd.nextInt(20);
        if (r == 0) {
            return 0;
        }
        if (r == 1) {
            return -1 - rnd.nextInt(100);
        }
        if (r == 2) {
            return Long.MAX_VALUE;
        }
        return 1 + rnd.nextInt(maxLimit + maxLimit / 4 + 1);
    }

    static void testConstructor() {
        long[] lv = {1, 2, 3};
        long[] lm = {1, 1, 1};
        expectThrows(IllegalArgumentException.class, "empty levels", () -> new RiskBook(new long[0], new long[0], 1, 1));
        expectThrows(IllegalArgumentException.class, "length mismatch", () -> new RiskBook(lv, new long[]{1, 1}, 1, 1));
        expectThrows(IllegalArgumentException.class, "duplicate level", () -> new RiskBook(new long[]{1, 2, 2}, lm, 1, 1));
        expectThrows(IllegalArgumentException.class, "decreasing level", () -> new RiskBook(new long[]{1, 3, 2}, lm, 1, 1));
        expectThrows(IllegalArgumentException.class, "negative limit", () -> new RiskBook(lv, new long[]{1, -1, 1}, 1, 1));
        expectThrows(IllegalArgumentException.class, "zero shards", () -> new RiskBook(lv, lm, 0, 1));
        expectThrows(IllegalArgumentException.class, "zero slots", () -> new RiskBook(lv, lm, 1, 0));
        expectThrows(IllegalArgumentException.class, "too many orders", () -> new RiskBook(lv, lm, 1 << 14, 1 << 13));
        expectThrows(IllegalArgumentException.class, "overflowing orders", () -> new RiskBook(lv, lm, 1 << 20, 1 << 20));

        long[] lvCopy = lv.clone();
        long[] lmCopy = lm.clone();
        RiskBook b = new RiskBook(lvCopy, lmCopy, 3, 5);
        lvCopy[2] = 100;
        lmCopy[0] = 0;
        check(b.shards() == 3 && b.slotsPerShard() == 5 && b.levelCount() == 3, "dimensions");
        check(b.levelOf(4) == 3, "constructor must copy levels");
        check(b.submit(0, 0, 1, 1) > 0, "constructor must copy limits");

        RiskBook ext = new RiskBook(new long[]{Long.MIN_VALUE, 0, Long.MAX_VALUE}, new long[]{5, 6, 7}, 1, 2);
        check(ext.levelOf(Long.MIN_VALUE) == 0, "levelOf MIN at MIN level");
        check(ext.levelOf(Long.MIN_VALUE + 1) == 1, "levelOf MIN+1");
        check(ext.levelOf(Long.MAX_VALUE) == 2, "levelOf MAX at MAX level");
        check(ext.levelOf(Long.MAX_VALUE - 1) == 2, "levelOf MAX-1");
        check(ext.submit(0, 0, Long.MAX_VALUE, 7) > 0, "accept at MAX level");
        check(ext.level(0, 0) == 2 && ext.price(0, 0) == Long.MAX_VALUE, "MAX level state");
        check(ext.submit(0, 1, Long.MIN_VALUE, 6) == -1, "limit at MIN level");

        RiskBook one = new RiskBook(new long[]{42}, new long[]{0}, 1, 1);
        check(one.levelOf(41) == 0 && one.levelOf(42) == 0 && one.levelOf(43) == 1, "single level");
        check(one.submit(0, 0, 42, 1) == -1, "zero limit rejects");
        check(one.rejected(0) == 1 && one.accepted(0) == 0, "zero limit counters");
    }

    static void testBounds() {
        RiskBook b = new RiskBook(new long[]{10, 20}, new long[]{5, 5}, 2, 3);
        int[][] bad = {{-1, 0}, {2, 0}, {0, -1}, {0, 3}, {1, 3}, {Integer.MIN_VALUE, 0}, {0, Integer.MAX_VALUE}};
        for (int[] p : bad) {
            String at = "shard=" + p[0] + " slot=" + p[1];
            expectThrows(IndexOutOfBoundsException.class, "submit " + at, () -> b.submit(p[0], p[1], 10, 1));
            expectThrows(IndexOutOfBoundsException.class, "cancel " + at, () -> b.cancel(p[0], p[1]));
            expectThrows(IndexOutOfBoundsException.class, "qty " + at, () -> b.qty(p[0], p[1]));
            expectThrows(IndexOutOfBoundsException.class, "price " + at, () -> b.price(p[0], p[1]));
            expectThrows(IndexOutOfBoundsException.class, "level " + at, () -> b.level(p[0], p[1]));
            expectThrows(IndexOutOfBoundsException.class, "sequence " + at, () -> b.sequence(p[0], p[1]));
        }
        for (int s : new int[]{-1, 2}) {
            expectThrows(IndexOutOfBoundsException.class, "accepted " + s, () -> b.accepted(s));
            expectThrows(IndexOutOfBoundsException.class, "rejected " + s, () -> b.rejected(s));
            expectThrows(IndexOutOfBoundsException.class, "cancelled " + s, () -> b.cancelled(s));
            expectThrows(IndexOutOfBoundsException.class, "exposure " + s, () -> b.exposure(s));
        }
        for (int sh = 0; sh < 2; sh++) {
            check(b.accepted(sh) == 0 && b.rejected(sh) == 0 && b.cancelled(sh) == 0 && b.exposure(sh) == 0,
                "failed calls must not change counters");
        }
    }

    static void testLevelOf(SplittableRandom rnd) {
        int[] sizes = {1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 100, 127, 128, 129, 1000, 1023, 1024, 1025, 65535, 65536, 100_003};
        for (int n : sizes) {
            long[] levels = randomLevels(rnd, n, rnd.nextLong(-1_000_000_000L, 1_000_000_000L), 1 + rnd.nextInt(1000));
            RiskBook b = new RiskBook(levels, new long[n], 1, 1);
            check(b.levelCount() == n, "levelCount n=" + n);
            int probes = Math.min(4 * n + 64, 50_000);
            for (int i = 0; i < probes; i++) {
                long p = randomPrice(rnd, levels);
                int got = b.levelOf(p);
                int want = lowerBound(levels, p);
                check(got == want, "levelOf n=" + n + " price=" + p + " got=" + got + " want=" + want);
            }
            if (n <= 2000) {
                for (int i = 0; i < n; i++) {
                    check(b.levelOf(levels[i]) == i, "levelOf exact n=" + n + " i=" + i);
                    check(b.levelOf(levels[i] + 1) == i + 1, "levelOf above n=" + n + " i=" + i);
                }
            }
        }
    }

    static void testDifferential(SplittableRandom rnd) {
        for (int round = 0; round < 40; round++) {
            int n = 1 + rnd.nextInt(round < 10 ? 8 : 3000);
            int shards = 1 + rnd.nextInt(9);
            int slots = 1 + rnd.nextInt(round < 10 ? 4 : 400);
            int maxLimit = 1 + rnd.nextInt(1000);
            long[] levels = randomLevels(rnd, n, rnd.nextLong(-1_000_000L, 1_000_000L), 1 + rnd.nextInt(50));
            long[] limits = randomLimits(rnd, n, maxLimit);
            RiskBook book = new RiskBook(levels, limits, shards, slots);
            ShardModel[] model = new ShardModel[shards];
            for (int s = 0; s < shards; s++) {
                model[s] = new ShardModel(levels, limits, slots);
            }
            HashSet<Long> seen = new HashSet<>();
            int ops = 20_000 + rnd.nextInt(20_000);
            for (int i = 0; i < ops; i++) {
                int sh = rnd.nextInt(shards);
                int sl = rnd.nextInt(slots);
                String ctx = "round=" + round + " op=" + i;
                if (rnd.nextInt(4) == 0) {
                    long got = book.cancel(sh, sl);
                    long want = model[sh].cancel(sl);
                    check(got == want, ctx + ": cancel shard=" + sh + " slot=" + sl + " got=" + got + " want=" + want);
                } else {
                    long p = randomPrice(rnd, levels);
                    long q = randomQty(rnd, maxLimit);
                    long got = book.submit(sh, sl, p, q);
                    model[sh].submit(sl, p, q, got, ctx + ": submit shard=" + sh + " slot=" + sl + " price=" + p + " qty=" + q);
                    if (got > 0) {
                        check(seen.add(got), ctx + ": duplicate sequence " + got);
                    }
                }
                model[sh].verifySlot(book, sh, sl, ctx);
                if ((i & 1023) == 0) {
                    model[sh].verify(book, sh, ctx);
                }
            }
            for (int s = 0; s < shards; s++) {
                model[s].verify(book, s, "round=" + round + " final");
            }
        }
    }

    static void testConcurrent(int threads, int slots, int opsPerThread, long seed) throws InterruptedException {
        SplittableRandom setup = new SplittableRandom(seed);
        int n = 4096;
        int maxLimit = 500;
        long[] levels = randomLevels(setup, n, 1_000_000L, 40);
        long[] limits = randomLimits(setup, n, maxLimit);
        RiskBook book = new RiskBook(levels, limits, threads, slots);
        ShardModel[] model = new ShardModel[threads];
        long[][] seqs = new long[threads][];
        AtomicReference<Throwable> err = new AtomicReference<>();
        CountDownLatch go = new CountDownLatch(1);
        List<Thread> ts = new ArrayList<>();
        for (int t = 0; t < threads; t++) {
            final int shard = t;
            final long tseed = setup.nextLong();
            model[t] = new ShardModel(levels, limits, slots);
            Thread th = new Thread(() -> {
                try {
                    go.await();
                    SplittableRandom rnd = new SplittableRandom(tseed);
                    ShardModel m = model[shard];
                    long[] mine = new long[opsPerThread];
                    int k = 0;
                    for (int i = 0; i < opsPerThread; i++) {
                        int sl = rnd.nextInt(slots);
                        if (rnd.nextInt(5) == 0) {
                            long got = book.cancel(shard, sl);
                            long want = m.cancel(sl);
                            check(got == want, "concurrent cancel shard=" + shard + " got=" + got + " want=" + want);
                        } else {
                            long p = randomPrice(rnd, levels);
                            long q = randomQty(rnd, maxLimit);
                            long got = book.submit(shard, sl, p, q);
                            m.submit(sl, p, q, got, "concurrent submit shard=" + shard + " op=" + i);
                            if (got > 0) {
                                mine[k++] = got;
                            }
                        }
                        if ((i & 255) == 0) {
                            m.verifySlot(book, shard, sl, "concurrent op=" + i);
                            check(book.accepted(shard) == m.accepted && book.exposure(shard) == m.exposure,
                                "concurrent live counters shard=" + shard + " op=" + i);
                        }
                    }
                    seqs[shard] = java.util.Arrays.copyOf(mine, k);
                } catch (Throwable ex) {
                    err.compareAndSet(null, ex);
                }
            }, "grader-" + t);
            ts.add(th);
            th.start();
        }
        go.countDown();
        for (Thread th : ts) {
            th.join();
        }
        if (err.get() != null) {
            throw new AssertionError("concurrent threads=" + threads + " failed", err.get());
        }
        HashSet<Long> all = new HashSet<>();
        for (int t = 0; t < threads; t++) {
            model[t].verify(book, t, "concurrent threads=" + threads + " final");
            for (long s : seqs[t]) {
                check(all.add(s), "concurrent duplicate sequence " + s + " across shards");
            }
        }
    }

    public static void main(String[] args) throws Exception {
        long seed = args.length > 0 ? Long.parseLong(args[0]) : 0x5eed_1234_abcdL;
        SplittableRandom rnd = new SplittableRandom(seed);
        testConstructor();
        testBounds();
        testLevelOf(rnd);
        testDifferential(rnd);
        testConcurrent(4, 64, 200_000, rnd.nextLong());
        testConcurrent(24, 512, 50_000, rnd.nextLong());
        testConcurrent(200, 16, 5_000, rnd.nextLong());
        System.out.println("GraderTest OK");
    }
}
