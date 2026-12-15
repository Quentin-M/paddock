package spsc;

import java.lang.invoke.MethodHandles;
import java.lang.invoke.VarHandle;

class RingPad0 {
    @SuppressWarnings("unused")
    long p00, p01, p02, p03, p04, p05, p06, p07, p08, p09, p0a, p0b, p0c, p0d, p0e, p0f;
}

class RingColdFields extends RingPad0 {
    final long[] buffer;
    final int mask;
    final int capacity;

    RingColdFields(int capacity) {
        if (capacity < 2 || (capacity & (capacity - 1)) != 0) {
            throw new IllegalArgumentException("capacity must be a power of two >= 2");
        }
        this.capacity = capacity;
        this.mask = capacity - 1;
        this.buffer = new long[capacity];
    }
}

class RingPad1 extends RingColdFields {
    @SuppressWarnings("unused")
    long p10, p11, p12, p13, p14, p15, p16, p17, p18, p19, p1a, p1b, p1c, p1d, p1e, p1f;

    RingPad1(int capacity) {
        super(capacity);
    }
}

class RingProducerFields extends RingPad1 {
    long tail;
    long headCache;

    RingProducerFields(int capacity) {
        super(capacity);
    }
}

class RingPad2 extends RingProducerFields {
    @SuppressWarnings("unused")
    long p20, p21, p22, p23, p24, p25, p26, p27, p28, p29, p2a, p2b, p2c, p2d, p2e, p2f;

    RingPad2(int capacity) {
        super(capacity);
    }
}

class RingConsumerFields extends RingPad2 {
    long head;
    long tailCache;

    RingConsumerFields(int capacity) {
        super(capacity);
    }
}

class RingPad3 extends RingConsumerFields {
    @SuppressWarnings("unused")
    long p30, p31, p32, p33, p34, p35, p36, p37, p38, p39, p3a, p3b, p3c, p3d, p3e, p3f;

    RingPad3(int capacity) {
        super(capacity);
    }
}

public final class LongSpscRing extends RingPad3 {
    private static final VarHandle TAIL;
    private static final VarHandle HEAD;

    static {
        try {
            MethodHandles.Lookup l = MethodHandles.lookup();
            TAIL = l.findVarHandle(RingProducerFields.class, "tail", long.class);
            HEAD = l.findVarHandle(RingConsumerFields.class, "head", long.class);
        } catch (ReflectiveOperationException e) {
            throw new ExceptionInInitializerError(e);
        }
    }

    public LongSpscRing(int capacity) {
        super(capacity);
    }

    public int capacity() {
        return capacity;
    }

    public boolean offer(long value) {
        long t = this.tail;
        long wrapPoint = t - capacity;
        if (this.headCache <= wrapPoint) {
            long h = (long) HEAD.getAcquire(this);
            this.headCache = h;
            if (h <= wrapPoint) {
                return false;
            }
        }
        buffer[(int) t & mask] = value;
        TAIL.setRelease(this, t + 1);
        return true;
    }

    public long poll(long emptyValue) {
        long h = this.head;
        if (h >= this.tailCache) {
            long t = (long) TAIL.getAcquire(this);
            this.tailCache = t;
            if (h >= t) {
                return emptyValue;
            }
        }
        long val = buffer[(int) h & mask];
        HEAD.setRelease(this, h + 1);
        return val;
    }

    public int size() {
        long after = (long) HEAD.getAcquire(this);
        while (true) {
            long before = after;
            long t = (long) TAIL.getAcquire(this);
            after = (long) HEAD.getAcquire(this);
            if (before == after) {
                long diff = t - after;
                if (diff < 0L) {
                    return 0;
                }
                return diff > capacity ? capacity : (int) diff;
            }
        }
    }

    public boolean isEmpty() {
        return (long) HEAD.getAcquire(this) == (long) TAIL.getAcquire(this);
    }
}
