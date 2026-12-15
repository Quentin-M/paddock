package cmap;

import java.util.concurrent.atomic.LongAdder;
import java.util.concurrent.locks.StampedLock;

public final class ConcurrentLongMap implements LongMap {
    private static final int STRIPE_BITS = 8;
    private static final int STRIPE_COUNT = 1 << STRIPE_BITS;
    private static final int STRIPE_MASK = STRIPE_COUNT - 1;
    private static final int INITIAL_STRIPE_CAP = 16;

    private static final byte EMPTY = 0;
    private static final byte OCCUPIED = 1;
    private static final byte TOMBSTONE = 2;

    private final Stripe[] stripes;
    private final LongAdder sizeAdder = new LongAdder();

    public ConcurrentLongMap() {
        Stripe[] s = new Stripe[STRIPE_COUNT];
        for (int i = 0; i < STRIPE_COUNT; i++) {
            s[i] = new Stripe();
        }
        this.stripes = s;
    }

    private static long mix64(long z) {
        z = (z ^ (z >>> 30)) * 0xbf58476d1ce4e5b9L;
        z = (z ^ (z >>> 27)) * 0x94d049bb133111ebL;
        return z ^ (z >>> 31);
    }

    private Stripe stripeFor(long h) {
        return stripes[(int) ((h >>> (64 - STRIPE_BITS)) & STRIPE_MASK)];
    }

    @Override
    public long get(long k, long missing) {
        long h = mix64(k);
        return stripeFor(h).get(k, (int) h, missing);
    }

    @Override
    public void put(long k, long v) {
        long h = mix64(k);
        if (stripeFor(h).put(k, (int) h, v)) {
            sizeAdder.increment();
        }
    }

    @Override
    public boolean remove(long k) {
        long h = mix64(k);
        if (stripeFor(h).remove(k, (int) h)) {
            sizeAdder.decrement();
            return true;
        }
        return false;
    }

    @Override
    public int size() {
        long s = sizeAdder.sum();
        if (s < 0L) {
            return 0;
        }
        return s > Integer.MAX_VALUE ? Integer.MAX_VALUE : (int) s;
    }

    private static final class Table {
        final long[] keys;
        final long[] values;
        final byte[] states;
        final int mask;

        Table(int capacity) {
            this.keys = new long[capacity];
            this.values = new long[capacity];
            this.states = new byte[capacity];
            this.mask = capacity - 1;
        }
    }

    private static class StripePad0 {
        @SuppressWarnings("unused")
        long p0, p1, p2, p3, p4, p5, p6, p7, p8, p9, pa, pb, pc, pd, pe, pf;
    }

    private static class StripeCore extends StripePad0 {
        final StampedLock lock = new StampedLock();
        volatile Table table = new Table(INITIAL_STRIPE_CAP);
        int count;
        int used;
    }

    private static final class Stripe extends StripeCore {
        @SuppressWarnings("unused")
        long q0, q1, q2, q3, q4, q5, q6, q7, q8, q9, qa, qb, qc, qd, qe, qf;

        long get(long k, int slotHash, long missing) {
            long stamp = lock.tryOptimisticRead();
            if (stamp != 0L) {
                Table t = this.table;
                int mask = t.mask;
                byte[] states = t.states;
                long[] keys = t.keys;
                long[] values = t.values;
                int idx = slotHash & mask;
                long result = missing;
                boolean decided = false;
                for (int probes = 0; probes <= mask; probes++) {
                    byte st = states[idx];
                    if (st == EMPTY) {
                        decided = true;
                        break;
                    }
                    if (st == OCCUPIED && keys[idx] == k) {
                        result = values[idx];
                        decided = true;
                        break;
                    }
                    idx = (idx + 1) & mask;
                }
                if (decided && lock.validate(stamp)) {
                    return result;
                }
            }
            return getLocked(k, slotHash, missing);
        }

        private long getLocked(long k, int slotHash, long missing) {
            long stamp = lock.readLock();
            try {
                Table t = this.table;
                int mask = t.mask;
                byte[] states = t.states;
                long[] keys = t.keys;
                long[] values = t.values;
                int idx = slotHash & mask;
                for (int probes = 0; probes <= mask; probes++) {
                    byte st = states[idx];
                    if (st == EMPTY) {
                        return missing;
                    }
                    if (st == OCCUPIED && keys[idx] == k) {
                        return values[idx];
                    }
                    idx = (idx + 1) & mask;
                }
                return missing;
            } finally {
                lock.unlockRead(stamp);
            }
        }

        boolean put(long k, int slotHash, long v) {
            long stamp = lock.writeLock();
            try {
                Table t = this.table;
                if ((used + 1) * 10 >= t.keys.length * 7) {
                    int newCap = (count * 10 >= t.keys.length * 5) ? (t.keys.length << 1) : t.keys.length;
                    t = rehash(t, newCap);
                }
                int mask = t.mask;
                byte[] states = t.states;
                long[] keys = t.keys;
                long[] values = t.values;
                int idx = slotHash & mask;
                int firstTombstone = -1;
                for (int probes = 0; probes <= mask; probes++) {
                    byte st = states[idx];
                    if (st == EMPTY) {
                        int target = firstTombstone >= 0 ? firstTombstone : idx;
                        keys[target] = k;
                        values[target] = v;
                        states[target] = OCCUPIED;
                        count++;
                        if (firstTombstone < 0) {
                            used++;
                        }
                        return true;
                    }
                    if (st == OCCUPIED) {
                        if (keys[idx] == k) {
                            values[idx] = v;
                            return false;
                        }
                    } else if (firstTombstone < 0) {
                        firstTombstone = idx;
                    }
                    idx = (idx + 1) & mask;
                }
                // Table was full of tombstones; rehash and insert
                t = rehash(t, t.keys.length);
                insertFresh(t, k, slotHash, v);
                count++;
                used = count;
                return true;
            } finally {
                lock.unlockWrite(stamp);
            }
        }

        boolean remove(long k, int slotHash) {
            long stamp = lock.writeLock();
            try {
                Table t = this.table;
                int mask = t.mask;
                byte[] states = t.states;
                long[] keys = t.keys;
                int idx = slotHash & mask;
                for (int probes = 0; probes <= mask; probes++) {
                    byte st = states[idx];
                    if (st == EMPTY) {
                        return false;
                    }
                    if (st == OCCUPIED && keys[idx] == k) {
                        states[idx] = TOMBSTONE;
                        count--;
                        if ((used - count) > (t.keys.length >>> 1) && t.keys.length > INITIAL_STRIPE_CAP) {
                            int targetCap = INITIAL_STRIPE_CAP;
                            int needed = count * 2;
                            while (targetCap < needed && targetCap < t.keys.length) {
                                targetCap <<= 1;
                            }
                            rehash(t, targetCap);
                        }
                        return true;
                    }
                    idx = (idx + 1) & mask;
                }
                return false;
            } finally {
                lock.unlockWrite(stamp);
            }
        }

        private Table rehash(Table old, int newCap) {
            Table nt = new Table(newCap);
            byte[] oldStates = old.states;
            long[] oldKeys = old.keys;
            long[] oldValues = old.values;
            for (int i = 0; i < oldKeys.length; i++) {
                if (oldStates[i] == OCCUPIED) {
                    long k = oldKeys[i];
                    insertFresh(nt, k, (int) mix64(k), oldValues[i]);
                }
            }
            this.table = nt;
            this.used = this.count;
            return nt;
        }

        private static void insertFresh(Table t, long k, int slotHash, long v) {
            int mask = t.mask;
            byte[] states = t.states;
            long[] keys = t.keys;
            long[] values = t.values;
            int idx = slotHash & mask;
            while (states[idx] == OCCUPIED) {
                idx = (idx + 1) & mask;
            }
            keys[idx] = k;
            values[idx] = v;
            states[idx] = OCCUPIED;
        }
    }
}
