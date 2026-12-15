package cmap;

public interface LongMap {
    long get(long k, long missing);
    void put(long k, long v);
    boolean remove(long k);
    int size();
}
