package hotpath;

import java.util.Objects;
import java.util.concurrent.atomic.AtomicLong;

public final class RiskBook {
    private static final class Order {
        long price;
        long qty;
        long seq;
        int level;
        boolean live;
    }

    private static final int ACCEPTED = 0;
    private static final int REJECTED = 1;
    private static final int CANCELLED = 2;
    private static final int EXPOSURE = 3;
    private static final int STRIDE = 4;

    private final long[] levels;
    private final long[] limits;
    private final int shards;
    private final int slotsPerShard;
    private final Order[] orders;
    private final long[] counters;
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
        this.levels = levels.clone();
        this.limits = limits.clone();
        this.shards = shards;
        this.slotsPerShard = slotsPerShard;
        this.orders = new Order[shards * slotsPerShard];
        this.counters = new long[shards * STRIDE];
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
        int lo = 0;
        int hi = levels.length - 1;
        while (lo <= hi) {
            int mid = (lo + hi) >>> 1;
            long v = levels[mid];
            if (v < price) {
                lo = mid + 1;
            } else if (v > price) {
                hi = mid - 1;
            } else {
                return mid;
            }
        }
        return lo;
    }

    public long submit(int shard, int slot, long price, long qty) {
        int idx = index(shard, slot);
        int c = shard * STRIDE;
        int level = levelOf(price);
        if (qty <= 0 || level == levels.length || qty > limits[level]) {
            counters[c + REJECTED]++;
            return -1;
        }
        Order o = orders[idx];
        if (o == null) {
            o = new Order();
            orders[idx] = o;
        }
        if (o.live) {
            counters[c + EXPOSURE] -= o.qty;
        }
        o.price = price;
        o.qty = qty;
        o.level = level;
        o.live = true;
        o.seq = sequence.incrementAndGet();
        counters[c + ACCEPTED]++;
        counters[c + EXPOSURE] += qty;
        return o.seq;
    }

    public long cancel(int shard, int slot) {
        Order o = orders[index(shard, slot)];
        if (o == null || !o.live) {
            return 0;
        }
        int c = shard * STRIDE;
        o.live = false;
        counters[c + CANCELLED]++;
        counters[c + EXPOSURE] -= o.qty;
        return o.qty;
    }

    public long qty(int shard, int slot) {
        Order o = orders[index(shard, slot)];
        return o != null && o.live ? o.qty : 0;
    }

    public long price(int shard, int slot) {
        Order o = orders[index(shard, slot)];
        return o != null && o.live ? o.price : 0;
    }

    public int level(int shard, int slot) {
        Order o = orders[index(shard, slot)];
        return o != null && o.live ? o.level : -1;
    }

    public long sequence(int shard, int slot) {
        Order o = orders[index(shard, slot)];
        return o != null && o.live ? o.seq : 0;
    }

    public long accepted(int shard) {
        return counters[Objects.checkIndex(shard, shards) * STRIDE + ACCEPTED];
    }

    public long rejected(int shard) {
        return counters[Objects.checkIndex(shard, shards) * STRIDE + REJECTED];
    }

    public long cancelled(int shard) {
        return counters[Objects.checkIndex(shard, shards) * STRIDE + CANCELLED];
    }

    public long exposure(int shard) {
        return counters[Objects.checkIndex(shard, shards) * STRIDE + EXPOSURE];
    }

    private int index(int shard, int slot) {
        Objects.checkIndex(shard, shards);
        Objects.checkIndex(slot, slotsPerShard);
        return shard * slotsPerShard + slot;
    }
}
