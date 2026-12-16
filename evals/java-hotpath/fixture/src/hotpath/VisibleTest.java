package hotpath;

public final class VisibleTest {
    private static void check(boolean cond, String msg) {
        if (!cond) {
            throw new AssertionError(msg);
        }
    }

    public static void main(String[] args) {
        long[] levels = {100, 200, 300};
        long[] limits = {10, 20, 30};
        RiskBook book = new RiskBook(levels, limits, 2, 4);
        check(book.levelCount() == 3, "levelCount");
        check(book.levelOf(50) == 0 && book.levelOf(100) == 0 && book.levelOf(101) == 1, "levelOf low");
        check(book.levelOf(300) == 2 && book.levelOf(301) == 3, "levelOf high");

        long s1 = book.submit(0, 1, 150, 20);
        check(s1 > 0, "accepted submit returns positive sequence");
        check(book.qty(0, 1) == 20 && book.price(0, 1) == 150 && book.level(0, 1) == 1, "order state");
        check(book.sequence(0, 1) == s1, "order sequence");
        check(book.submit(0, 2, 150, 21) == -1, "over limit rejected");
        check(book.submit(0, 2, 301, 1) == -1, "above top level rejected");
        check(book.submit(0, 2, 10, 0) == -1, "zero qty rejected");

        long s2 = book.submit(0, 1, 250, 5);
        check(s2 > s1, "replace gets a later sequence");
        check(book.exposure(0) == 5, "replace swaps exposure");
        check(book.cancel(0, 1) == 5 && book.cancel(0, 1) == 0, "cancel once");
        check(book.qty(0, 1) == 0 && book.level(0, 1) == -1 && book.sequence(0, 1) == 0, "cancelled slot empty");
        check(book.accepted(0) == 2 && book.rejected(0) == 3 && book.cancelled(0) == 1 && book.exposure(0) == 0, "counters");
        check(book.accepted(1) == 0, "other shard untouched");
        System.out.println("VisibleTest OK");
    }
}
