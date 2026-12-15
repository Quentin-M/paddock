package spsc;

public final class LongSpscRing {
    private final int capacity;

    public LongSpscRing(int capacity) {
        if (capacity < 2 || (capacity & (capacity - 1)) != 0) {
            throw new IllegalArgumentException("capacity must be a power of two >= 2");
        }
        this.capacity = capacity;
    }

    public int capacity() {
        return capacity;
    }

    public boolean offer(long value) {
        return false;
    }

    public long poll(long emptyValue) {
        return emptyValue;
    }

    public int size() {
        return 0;
    }

    public boolean isEmpty() {
        return true;
    }
}
