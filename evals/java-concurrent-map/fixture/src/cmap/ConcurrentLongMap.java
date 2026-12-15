package cmap;

public final class ConcurrentLongMap implements LongMap {
    public ConcurrentLongMap() {
    }

    @Override
    public long get(long k, long missing) {
        return missing;
    }

    @Override
    public void put(long k, long v) {
    }

    @Override
    public boolean remove(long k) {
        return false;
    }

    @Override
    public int size() {
        return 0;
    }
}
