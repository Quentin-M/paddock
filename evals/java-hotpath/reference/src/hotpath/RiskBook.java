package hotpath;

import java.util.Objects;
import java.util.concurrent.atomic.AtomicLong;

public final class RiskBook {
    // Per-order arena: price, qty, seq, level+1 (0 = empty). 32 bytes per order, no headers or pointers.
    private static final int PRICE = 0;
    private static final int QTY = 1;
    private static final int SEQ = 2;
    private static final int LEVEL = 3;
    private static final int ORDER_STRIDE = 4;

    // Per-shard state, one 128-byte line per shard plus a leading pad line.
    private static final int ACCEPTED = 0;
    private static final int REJECTED = 1;
    private static final int CANCELLED = 2;
    private static final int EXPOSURE = 3;
    private static final int SEQ_NEXT = 4;
    private static final int SEQ_END = 5;
    private static final int SHARD_STRIDE = 16;
    private static final long SEQ_BATCH = 4096;

    private final long[] levels;
    private final long[] eytzinger;
    private final int[] eytzingerRank;
    private final long[] limits;
    private final int shards;
    private final int slotsPerShard;
    private final long[] arena;
    private final long[] state;
    private final AtomicLong sequence = new AtomicLong();

    public RiskBook(long[] levels, long[] limits, int shards, int slotsPerShard) {
        if (levels == null || limits == null || levels.length == 0 || levels.length != limits.length) {
            throw new IllegalArgumentException("levels and limits must be non-empty and the same length");
        }
        if (shards < 1 || slotsPerShard < 1 || (long) shards * slotsPerShard > (1L << 26)) {
            throw new IllegalArgumentException("bad shards/slotsPerShard");
        }
        for (int i = 0; i < levels.length; i++) {
            if (i > 0 && levels[i] <= levels[i - 1]) {
                throw new IllegalArgumentException("levels must be strictly increasing");
            }
            if (limits[i] < 0) {
                throw new IllegalArgumentException("limits must be non-negative");
            }
        }
        int n = levels.length;
        this.levels = levels.clone();
        this.limits = new long[n + 1];
        System.arraycopy(limits, 0, this.limits, 0, n);
        this.limits[n] = -1;
        this.eytzinger = new long[n + 1];
        this.eytzingerRank = new int[n + 1];
        eytzinger[0] = Long.MIN_VALUE;
        eytzingerRank[0] = n;
        build(1, 0);
        this.shards = shards;
        this.slotsPerShard = slotsPerShard;
        this.arena = new long[shards * slotsPerShard * ORDER_STRIDE];
        this.state = new long[(shards + 2) * SHARD_STRIDE];
    }

    private int build(int k, int i) {
        if (k < eytzinger.length) {
            i = build(2 * k, i);
            eytzinger[k] = levels[i];
            eytzingerRank[k] = i;
            i = build(2 * k + 1, i + 1);
        }
        return i;
    }

    public int shards() {
        return shards;
    }

    public int slotsPerShard() {
        return slotsPerShard;
    }

    public int levelCount() {
        return levels.length;
    }

    public int levelOf(long price) {
        long[] e = eytzinger;
        int n = e.length;
        int k = 1;
        while (k < n) {
            k = 2 * k + (e[k] < price ? 1 : 0);
        }
        k >>>= Integer.numberOfTrailingZeros(~k) + 1;
        return eytzingerRank[k];
    }

    public long submit(int shard, int slot, long price, long qty) {
        int o = index(shard, slot);
        int s = (shard + 1) * SHARD_STRIDE;
        long[] st = state;
        int level = levelOf(price);
        if (qty <= 0 || qty > limits[level]) {
            st[s + REJECTED]++;
            return -1;
        }
        long[] a = arena;
        long seq = st[s + SEQ_NEXT];
        if (seq == st[s + SEQ_END]) {
            seq = sequence.getAndAdd(SEQ_BATCH) + 1;
            st[s + SEQ_END] = seq + SEQ_BATCH;
        }
        st[s + SEQ_NEXT] = seq + 1;
        long exposure = st[s + EXPOSURE] + qty;
        if (a[o + LEVEL] != 0) {
            exposure -= a[o + QTY];
        }
        a[o + PRICE] = price;
        a[o + QTY] = qty;
        a[o + SEQ] = seq;
        a[o + LEVEL] = level + 1;
        st[s + EXPOSURE] = exposure;
        st[s + ACCEPTED]++;
        return seq;
    }

    public long cancel(int shard, int slot) {
        int o = index(shard, slot);
        long[] a = arena;
        if (a[o + LEVEL] == 0) {
            return 0;
        }
        int s = (shard + 1) * SHARD_STRIDE;
        long qty = a[o + QTY];
        a[o + LEVEL] = 0;
        state[s + CANCELLED]++;
        state[s + EXPOSURE] -= qty;
        return qty;
    }

    public long qty(int shard, int slot) {
        int o = index(shard, slot);
        return arena[o + LEVEL] != 0 ? arena[o + QTY] : 0;
    }

    public long price(int shard, int slot) {
        int o = index(shard, slot);
        return arena[o + LEVEL] != 0 ? arena[o + PRICE] : 0;
    }

    public int level(int shard, int slot) {
        int o = index(shard, slot);
        return (int) arena[o + LEVEL] - 1;
    }

    public long sequence(int shard, int slot) {
        int o = index(shard, slot);
        return arena[o + LEVEL] != 0 ? arena[o + SEQ] : 0;
    }

    public long accepted(int shard) {
        return state[(Objects.checkIndex(shard, shards) + 1) * SHARD_STRIDE + ACCEPTED];
    }

    public long rejected(int shard) {
        return state[(Objects.checkIndex(shard, shards) + 1) * SHARD_STRIDE + REJECTED];
    }

    public long cancelled(int shard) {
        return state[(Objects.checkIndex(shard, shards) + 1) * SHARD_STRIDE + CANCELLED];
    }

    public long exposure(int shard) {
        return state[(Objects.checkIndex(shard, shards) + 1) * SHARD_STRIDE + EXPOSURE];
    }

    private int index(int shard, int slot) {
        Objects.checkIndex(shard, shards);
        Objects.checkIndex(slot, slotsPerShard);
        return (shard * slotsPerShard + slot) * ORDER_STRIDE;
    }
}
