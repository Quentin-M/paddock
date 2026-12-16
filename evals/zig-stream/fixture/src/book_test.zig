const std = @import("std");
const book = @import("book");

fn rec(kind: u8, side: u8, sym: u16, id: u32, price: u32, qty: u32) [book.record_len]u8 {
    var r: [book.record_len]u8 = undefined;
    r[0] = kind;
    r[1] = side;
    std.mem.writeInt(u16, r[2..4], sym, .little);
    std.mem.writeInt(u32, r[4..8], id, .little);
    std.mem.writeInt(u32, r[8..12], price, .little);
    std.mem.writeInt(u32, r[12..16], qty, .little);
    return r;
}

fn cat(comptime recs: []const [book.record_len]u8) [recs.len * book.record_len]u8 {
    var out: [recs.len * book.record_len]u8 = undefined;
    for (recs, 0..) |r, i| @memcpy(out[i * book.record_len ..][0..book.record_len], &r);
    return out;
}

test "add execute reduce delete trade" {
    var b = try book.Book.init(std.testing.allocator, 8, 4);
    defer b.deinit();
    const s = cat(&.{
        rec('A', 0, 1, 3, 100, 50),
        rec('A', 1, 1, 5, 101, 20),
        rec('X', 0, 0, 3, 0, 10),
        rec('R', 0, 0, 5, 0, 5),
        rec('H', 0, 0, 0, 0, 0),
        rec('T', 0, 2, 0, 7, 4),
        rec('D', 0, 0, 5, 0, 0),
    });
    try b.apply(&s);
    try std.testing.expectEqual(@as(u64, 7), b.applied());
    try std.testing.expectEqual(@as(u32, 1), b.liveOrders());
    const o = b.order(3).?;
    try std.testing.expectEqual(@as(u32, 40), o.qty);
    try std.testing.expectEqual(@as(u32, 100), o.price);
    try std.testing.expectEqual(book.Side.bid, o.side);
    try std.testing.expect(b.order(5) == null);
    const s1 = b.symbol(1);
    try std.testing.expectEqual(@as(u64, 40), s1.bid_qty);
    try std.testing.expectEqual(@as(u64, 0), s1.ask_qty);
    try std.testing.expectEqual(@as(u64, 10), s1.volume);
    try std.testing.expectEqual(@as(u64, 1000), s1.notional);
    try std.testing.expectEqual(@as(u64, 1), s1.trades);
    const s2 = b.symbol(2);
    try std.testing.expectEqual(@as(u64, 4), s2.volume);
    try std.testing.expectEqual(@as(u64, 28), s2.notional);
}

test "full execution removes order and frees id" {
    var b = try book.Book.init(std.testing.allocator, 2, 1);
    defer b.deinit();
    const s = cat(&.{
        rec('A', 1, 0, 1, 9, 3),
        rec('X', 0, 0, 1, 0, 3),
        rec('A', 0, 0, 1, 8, 2),
    });
    try b.apply(&s);
    try std.testing.expectEqual(@as(u32, 2), b.order(1).?.qty);
    try std.testing.expectEqual(@as(u64, 27), b.symbol(0).notional);
}

test "errors stop at the failing record" {
    var b = try book.Book.init(std.testing.allocator, 4, 2);
    defer b.deinit();
    const s = cat(&.{
        rec('A', 0, 0, 0, 10, 5),
        rec('X', 0, 0, 0, 0, 6),
        rec('A', 0, 0, 1, 10, 5),
    });
    try std.testing.expectError(error.BadQty, b.apply(&s));
    try std.testing.expectEqual(@as(u64, 1), b.applied());
    try std.testing.expectEqual(@as(u32, 5), b.order(0).?.qty);
    try std.testing.expect(b.order(1) == null);

    try std.testing.expectError(error.BadKind, b.apply(&rec('Z', 0, 0, 0, 0, 0)));
    try std.testing.expectError(error.BadSide, b.apply(&rec('A', 2, 0, 1, 1, 1)));
    try std.testing.expectError(error.BadSymbol, b.apply(&rec('A', 0, 2, 1, 1, 1)));
    try std.testing.expectError(error.BadOrder, b.apply(&rec('D', 0, 0, 4, 0, 0)));
    try std.testing.expectError(error.UnknownOrder, b.apply(&rec('R', 0, 0, 2, 0, 1)));
    try std.testing.expectError(error.DuplicateOrder, b.apply(&rec('A', 0, 0, 0, 1, 1)));
    try std.testing.expectError(error.BadQty, b.apply(&rec('T', 0, 1, 0, 1, 0)));
    try std.testing.expectEqual(@as(u64, 1), b.applied());
}

test "trailing partial record" {
    var b = try book.Book.init(std.testing.allocator, 4, 1);
    defer b.deinit();
    const r = rec('A', 0, 0, 2, 10, 5);
    const s = r ++ [_]u8{ 'H', 0, 0 };
    try std.testing.expectError(error.Truncated, b.apply(&s));
    try std.testing.expectEqual(@as(u64, 1), b.applied());
    try std.testing.expectEqual(@as(u64, 5), b.symbol(0).bid_qty);
}
