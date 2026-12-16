const std = @import("std");
const book = @import("book.zig");

const testing = std.testing;
const R = book.record_len;

/// Straightforward model of the documented semantics.
const Model = struct {
    orders: []?book.OrderView,
    stats: []book.SymbolStats,
    live: u32 = 0,
    applied: u64 = 0,

    fn init(cap: u32, symbols: u16) !Model {
        const orders = try testing.allocator.alloc(?book.OrderView, cap);
        @memset(orders, null);
        const stats = try testing.allocator.alloc(book.SymbolStats, symbols);
        @memset(stats, .{});
        return .{ .orders = orders, .stats = stats };
    }

    fn deinit(m: *Model) void {
        testing.allocator.free(m.orders);
        testing.allocator.free(m.stats);
    }

    fn rest(m: *Model, o: book.OrderView) *u64 {
        return if (o.side == .bid) &m.stats[o.symbol].bid_qty else &m.stats[o.symbol].ask_qty;
    }

    fn take(m: *Model, id: u32, q: u32) void {
        const o = &m.orders[id].?;
        m.rest(o.*).* -= q;
        o.qty -= q;
        if (o.qty == 0) {
            m.orders[id] = null;
            m.live -= 1;
        }
    }

    fn one(m: *Model, r: []const u8) book.Error!void {
        const side = r[1];
        const sym = std.mem.readInt(u16, r[2..4], .little);
        const id = std.mem.readInt(u32, r[4..8], .little);
        const price = std.mem.readInt(u32, r[8..12], .little);
        const q = std.mem.readInt(u32, r[12..16], .little);
        switch (r[0]) {
            'A' => {
                if (side > 1) return error.BadSide;
                if (sym >= m.stats.len) return error.BadSymbol;
                if (id >= m.orders.len) return error.BadOrder;
                if (q == 0) return error.BadQty;
                if (m.orders[id] != null) return error.DuplicateOrder;
                const o: book.OrderView = .{ .price = price, .qty = q, .symbol = sym, .side = @enumFromInt(side) };
                m.orders[id] = o;
                m.live += 1;
                m.rest(o).* += q;
            },
            'X', 'R', 'D' => {
                if (id >= m.orders.len) return error.BadOrder;
                const o = m.orders[id] orelse return error.UnknownOrder;
                if (r[0] == 'D') return m.take(id, o.qty);
                if (q == 0 or q > o.qty) return error.BadQty;
                if (r[0] == 'X') {
                    const s = &m.stats[o.symbol];
                    s.volume +%= q;
                    s.notional +%= @as(u64, q) * o.price;
                    s.trades +%= 1;
                }
                m.take(id, q);
            },
            'T' => {
                if (sym >= m.stats.len) return error.BadSymbol;
                if (q == 0) return error.BadQty;
                const s = &m.stats[sym];
                s.volume +%= q;
                s.notional +%= @as(u64, q) * price;
                s.trades +%= 1;
            },
            'H' => {},
            else => return error.BadKind,
        }
    }

    fn apply(m: *Model, stream: []const u8) book.Error!void {
        var off: usize = 0;
        while (off + R <= stream.len) : (off += R) {
            try m.one(stream[off..][0..R]);
            m.applied += 1;
        }
        if (off != stream.len) return error.Truncated;
    }
};

fn expectSame(b: *const book.Book, m: *const Model, base_applied: u64) !void {
    try testing.expectEqual(base_applied + m.applied, b.applied());
    try testing.expectEqual(m.live, b.liveOrders());
    const cap: u32 = @intCast(m.orders.len);
    for (m.orders, 0..) |want, id| {
        const got = b.order(@intCast(id));
        if (want) |w| {
            const g = got orelse {
                std.debug.print("order {d}: want live, got null\n", .{id});
                return error.TestExpectedEqual;
            };
            try testing.expectEqual(w.price, g.price);
            try testing.expectEqual(w.qty, g.qty);
            try testing.expectEqual(w.symbol, g.symbol);
            try testing.expectEqual(w.side, g.side);
        } else if (got != null) {
            std.debug.print("order {d}: want null, got live\n", .{id});
            return error.TestExpectedEqual;
        }
    }
    try testing.expect(b.order(cap) == null);
    try testing.expect(b.order(cap +% 1) == null);
    try testing.expect(b.order(std.math.maxInt(u32)) == null);
    for (m.stats, 0..) |want, s| {
        const got = b.symbol(@intCast(s));
        try testing.expectEqual(want.bid_qty, got.bid_qty);
        try testing.expectEqual(want.ask_qty, got.ask_qty);
        try testing.expectEqual(want.volume, got.volume);
        try testing.expectEqual(want.notional, got.notional);
        try testing.expectEqual(want.trades, got.trades);
    }
}

fn put(out: []u8, kind: u8, side: u8, sym: u16, id: u32, price: u32, qty: u32) void {
    out[0] = kind;
    out[1] = side;
    std.mem.writeInt(u16, out[2..4], sym, .little);
    std.mem.writeInt(u32, out[4..8], id, .little);
    std.mem.writeInt(u32, out[8..12], price, .little);
    std.mem.writeInt(u32, out[12..16], qty, .little);
}

/// Valid-stream generator with its own shadow of live orders.
const Gen = struct {
    rng: std.Random.DefaultPrng,
    cap: u32,
    symbols: u16,
    perm: []u32,
    pos: []u32,
    rem: []u32,
    live: u32 = 0,

    fn init(seed: u64, cap: u32, symbols: u16) !Gen {
        const a = testing.allocator;
        const perm = try a.alloc(u32, cap);
        const pos = try a.alloc(u32, cap);
        const rem = try a.alloc(u32, cap);
        for (perm, pos, 0..) |*p, *q, i| {
            p.* = @intCast(i);
            q.* = @intCast(i);
        }
        @memset(rem, 0);
        return .{ .rng = .init(seed), .cap = cap, .symbols = symbols, .perm = perm, .pos = pos, .rem = rem };
    }

    fn deinit(g: *Gen) void {
        testing.allocator.free(g.perm);
        testing.allocator.free(g.pos);
        testing.allocator.free(g.rem);
    }

    fn swap(g: *Gen, a: u32, b: u32) void {
        const ia = g.perm[a];
        const ib = g.perm[b];
        g.perm[a] = ib;
        g.perm[b] = ia;
        g.pos[ib] = a;
        g.pos[ia] = b;
    }

    fn remove(g: *Gen, id: u32) void {
        g.swap(g.pos[id], g.live - 1);
        g.live -= 1;
        g.rem[id] = 0;
    }

    fn next(g: *Gen, out: []u8) void {
        const r = g.rng.random();
        const roll = r.uintLessThan(u32, 100);
        var kind: u8 = if (roll < 30) 'A' else if (roll < 50) 'X' else if (roll < 60) 'R' else if (roll < 80) 'D' else if (roll < 92) 'T' else 'H';
        if (kind == 'A' and g.live == g.cap) kind = 'D';
        if ((kind == 'X' or kind == 'R' or kind == 'D') and g.live == 0) kind = 'A';
        switch (kind) {
            'A' => {
                const k = g.live + r.uintLessThan(u32, g.cap - g.live);
                g.swap(k, g.live);
                const id = g.perm[g.live];
                g.live += 1;
                const qty = if (r.boolean()) 1 + r.uintLessThan(u32, 8) else 1 + r.int(u32) / 2;
                g.rem[id] = qty;
                const price = if (r.uintLessThan(u8, 8) == 0) std.math.maxInt(u32) else r.int(u32);
                put(out, 'A', r.uintLessThan(u8, 2), r.uintLessThan(u16, g.symbols), id, price, qty);
            },
            'X', 'R' => {
                const id = g.perm[r.uintLessThan(u32, g.live)];
                const left = g.rem[id];
                const qty = if (left == 1 or r.boolean()) left else 1 + r.uintLessThan(u32, left - 1);
                if (qty == left) g.remove(id) else g.rem[id] = left - qty;
                put(out, kind, r.int(u8), r.int(u16), id, r.int(u32), qty);
            },
            'D' => {
                const id = g.perm[r.uintLessThan(u32, g.live)];
                g.remove(id);
                put(out, 'D', r.int(u8), r.int(u16), id, r.int(u32), r.int(u32));
            },
            'T' => put(out, 'T', r.int(u8), r.uintLessThan(u16, g.symbols), r.int(u32), r.int(u32), 1 + r.int(u32) / 2),
            else => put(out, 'H', r.int(u8), r.int(u16), r.int(u32), r.int(u32), r.int(u32)),
        }
    }

    fn stream(g: *Gen, records: usize) ![]u8 {
        const s = try testing.allocator.alloc(u8, records * R);
        for (0..records) |i| g.next(s[i * R ..][0..R]);
        return s;
    }
};

/// Records that are frequently invalid in every way the format allows.
fn fuzzRecord(r: std.Random, out: []u8, cap: u32, symbols: u16) void {
    const kinds = "AXRDTH";
    const kind = if (r.uintLessThan(u8, 10) != 0) kinds[r.uintLessThan(usize, kinds.len)] else r.int(u8);
    const side = if (r.uintLessThan(u8, 10) != 0) r.uintLessThan(u8, 2) else r.int(u8);
    const sym = if (r.uintLessThan(u8, 10) != 0) r.uintLessThan(u16, symbols) else switch (r.uintLessThan(u8, 3)) {
        0 => symbols,
        1 => std.math.maxInt(u16),
        else => r.int(u16),
    };
    const id = switch (r.uintLessThan(u8, 20)) {
        0 => cap,
        1 => std.math.maxInt(u32),
        2 => r.int(u32),
        else => r.uintLessThan(u32, cap),
    };
    const qty = switch (r.uintLessThan(u8, 20)) {
        0 => 0,
        1 => std.math.maxInt(u32),
        2 => r.int(u32),
        else => 1 + r.uintLessThan(u32, 8),
    };
    const price = if (r.boolean()) r.int(u32) else std.math.maxInt(u32);
    put(out, kind, side, sym, id, price, qty);
}

/// Applies stream through both, skipping each failing record, comparing after every call.
fn applySkipping(b: *book.Book, m: *Model, base: u64, stream: []const u8, check_every: usize) !void {
    var s = stream;
    var calls: usize = 0;
    while (true) {
        const before = m.applied;
        const want = m.apply(s);
        const got = b.apply(s);
        if (want) |_| {
            got catch |e| {
                std.debug.print("want success, got {s} (record {d} of call)\n", .{ @errorName(e), m.applied - before });
                return e;
            };
        } else |we| {
            if (got) |_| {
                std.debug.print("want {s} at record {d}, got success\n", .{ @errorName(we), m.applied - before });
                return error.TestExpectedError;
            } else |ge| {
                if (ge != we) std.debug.print("record {d}: want {s}, got {s}\n", .{ m.applied - before, @errorName(we), @errorName(ge) });
                try testing.expectEqual(we, ge);
            }
        }
        try testing.expectEqual(base + m.applied, b.applied());
        calls += 1;
        if (calls % check_every == 0) try expectSame(b, m, base);
        if (want) |_| break else |e| {
            if (e == error.Truncated) break;
            s = s[(@as(usize, @intCast(m.applied - before)) + 1) * R ..];
        }
    }
    try expectSame(b, m, base);
}

test "differential: valid streams in random record-aligned chunks" {
    const cases = [_]struct { cap: u32, symbols: u16, records: usize }{
        .{ .cap = 1, .symbols = 1, .records = 3000 },
        .{ .cap = 3, .symbols = 2, .records = 5000 },
        .{ .cap = 64, .symbols = 5, .records = 40_000 },
        .{ .cap = 1000, .symbols = 37, .records = 120_000 },
        .{ .cap = 1 << 14, .symbols = 1024, .records = 300_000 },
    };
    for (cases, 0..) |c, ci| {
        var g = try Gen.init(0xC0FFEE + ci, c.cap, c.symbols);
        defer g.deinit();
        const s = try g.stream(c.records);
        defer testing.allocator.free(s);
        var b = try book.Book.init(testing.allocator, c.cap, c.symbols);
        defer b.deinit();
        var m = try Model.init(c.cap, c.symbols);
        defer m.deinit();
        var rng = std.Random.DefaultPrng.init(ci);
        const r = rng.random();
        var off: usize = 0;
        var calls: usize = 0;
        while (off < s.len) {
            const want_records: usize = switch (r.uintLessThan(u8, 4)) {
                0 => r.uintLessThan(usize, 4),
                1 => r.uintLessThan(usize, 64),
                2 => r.uintLessThan(usize, 1024),
                else => r.uintLessThan(usize, 20_000),
            };
            const end = @min(s.len, off + want_records * R);
            try m.apply(s[off..end]);
            try b.apply(s[off..end]);
            off = end;
            calls += 1;
            if (calls % 16 == 0) try expectSame(&b, &m, 0);
        }
        try expectSame(&b, &m, 0);
    }
}

test "differential: fuzzed streams, continuing past every error" {
    const cases = [_]struct { cap: u32, symbols: u16, records: usize }{
        .{ .cap = 1, .symbols = 1, .records = 4000 },
        .{ .cap = 4, .symbols = 3, .records = 20_000 },
        .{ .cap = 16, .symbols = 4, .records = 40_000 },
        .{ .cap = 300, .symbols = 9, .records = 40_000 },
    };
    for (cases, 0..) |c, ci| {
        var rng = std.Random.DefaultPrng.init(0xF022 + ci);
        const r = rng.random();
        const s = try testing.allocator.alloc(u8, c.records * R + r.uintLessThan(usize, R));
        defer testing.allocator.free(s);
        for (0..c.records) |i| fuzzRecord(r, s[i * R ..][0..R], c.cap, c.symbols);
        r.bytes(s[c.records * R ..]);
        var b = try book.Book.init(testing.allocator, c.cap, c.symbols);
        defer b.deinit();
        var m = try Model.init(c.cap, c.symbols);
        defer m.deinit();
        try applySkipping(&b, &m, 0, s, 64);
    }
}

test "differential: single corrupt record deep inside long valid runs" {
    var rng = std.Random.DefaultPrng.init(0xBADC0DE);
    const r = rng.random();
    const cap: u32 = 2048;
    const symbols: u16 = 64;
    var g = try Gen.init(77, cap, symbols);
    defer g.deinit();
    var b = try book.Book.init(testing.allocator, cap, symbols);
    defer b.deinit();
    var m = try Model.init(cap, symbols);
    defer m.deinit();
    for (0..60) |_| {
        const n = 200 + r.uintLessThan(usize, 6000);
        const s = try g.stream(n);
        defer testing.allocator.free(s);
        const k = r.uintLessThan(usize, n);
        const rec = s[k * R ..][0..R];
        switch (r.uintLessThan(u8, 9)) {
            0 => rec[0] = "aZ\x00\xff"[r.uintLessThan(usize, 4)],
            1 => {
                rec[0] = 'A';
                rec[1] = 2 + r.uintLessThan(u8, 250);
            },
            2 => {
                rec[0] = 'T';
                std.mem.writeInt(u16, rec[2..4], symbols + r.uintLessThan(u16, 100), .little);
            },
            3 => std.mem.writeInt(u32, rec[4..8], cap + r.uintLessThan(u32, 3), .little),
            4 => {
                rec[0] = "XRT"[r.uintLessThan(usize, 3)];
                std.mem.writeInt(u32, rec[12..16], 0, .little);
            },
            5 => {
                rec[0] = 'X';
                std.mem.writeInt(u32, rec[12..16], std.math.maxInt(u32), .little);
            },
            6 => {
                rec[0] = 'A';
                rec[1] &= 1;
                std.mem.writeInt(u16, rec[2..4], 0, .little);
                std.mem.writeInt(u32, rec[12..16], 1, .little);
            },
            7 => rec[0] = "XRD"[r.uintLessThan(usize, 3)],
            else => {},
        }
        // Generator shadow is now stale; resync it from the model after the run.
        try applySkipping(&b, &m, 0, s, 1 << 30);
        g.live = 0;
        for (g.perm, 0..) |*p, i| p.* = @intCast(i);
        for (g.pos, 0..) |*p, i| p.* = @intCast(i);
        @memset(g.rem, 0);
        for (m.orders, 0..) |o, id| if (o) |v| {
            g.swap(g.pos[id], g.live);
            g.live += 1;
            g.rem[id] = v.qty;
        };
    }
}

test "truncated tails after long valid prefixes" {
    var g = try Gen.init(5, 512, 8);
    defer g.deinit();
    var b = try book.Book.init(testing.allocator, 512, 8);
    defer b.deinit();
    var m = try Model.init(512, 8);
    defer m.deinit();
    var rng = std.Random.DefaultPrng.init(6);
    const r = rng.random();
    for (0..40) |i| {
        const n = r.uintLessThan(usize, 700);
        const s = try g.stream(n);
        defer testing.allocator.free(s);
        const extra = 1 + r.uintLessThan(usize, R - 1);
        const t = try testing.allocator.alloc(u8, s.len + extra);
        defer testing.allocator.free(t);
        @memcpy(t[0..s.len], s);
        r.bytes(t[s.len..]);
        if (i % 2 == 0) {
            try testing.expectError(error.Truncated, m.apply(t));
            try testing.expectError(error.Truncated, b.apply(t));
        } else {
            try m.apply(s);
            try b.apply(s);
            try testing.expectError(error.Truncated, b.apply(t[s.len..]));
        }
        try expectSame(&b, &m, 0);
    }
    try b.apply(&.{});
    try expectSame(&b, &m, 0);
}

test "error precedence within a record" {
    var b = try book.Book.init(testing.allocator, 4, 2);
    defer b.deinit();
    var r: [R]u8 = undefined;
    put(&r, 'A', 1, 1, 2, 5, 9);
    try b.apply(&r);
    const Case = struct { kind: u8, side: u8, sym: u16, id: u32, qty: u32, err: book.Error };
    const cases = [_]Case{
        .{ .kind = 'a', .side = 9, .sym = 9, .id = 9, .qty = 0, .err = error.BadKind },
        .{ .kind = 'A', .side = 2, .sym = 2, .id = 4, .qty = 0, .err = error.BadSide },
        .{ .kind = 'A', .side = 1, .sym = 2, .id = 4, .qty = 0, .err = error.BadSymbol },
        .{ .kind = 'A', .side = 0, .sym = 1, .id = 4, .qty = 0, .err = error.BadOrder },
        .{ .kind = 'A', .side = 0, .sym = 1, .id = 2, .qty = 0, .err = error.BadQty },
        .{ .kind = 'A', .side = 0, .sym = 1, .id = 2, .qty = 1, .err = error.DuplicateOrder },
        .{ .kind = 'X', .side = 7, .sym = 99, .id = 4, .qty = 0, .err = error.BadOrder },
        .{ .kind = 'X', .side = 7, .sym = 99, .id = 3, .qty = 0, .err = error.UnknownOrder },
        .{ .kind = 'X', .side = 7, .sym = 99, .id = 2, .qty = 0, .err = error.BadQty },
        .{ .kind = 'X', .side = 7, .sym = 99, .id = 2, .qty = 10, .err = error.BadQty },
        .{ .kind = 'R', .side = 7, .sym = 99, .id = 0, .qty = 1, .err = error.UnknownOrder },
        .{ .kind = 'R', .side = 7, .sym = 99, .id = 2, .qty = 10, .err = error.BadQty },
        .{ .kind = 'D', .side = 7, .sym = 99, .id = 0xFFFF_FFFF, .qty = 0, .err = error.BadOrder },
        .{ .kind = 'D', .side = 7, .sym = 99, .id = 1, .qty = 0, .err = error.UnknownOrder },
        .{ .kind = 'T', .side = 7, .sym = 2, .id = 99, .qty = 0, .err = error.BadSymbol },
        .{ .kind = 'T', .side = 7, .sym = 0, .id = 99, .qty = 0, .err = error.BadQty },
    };
    for (cases) |c| {
        put(&r, c.kind, c.side, c.sym, c.id, 3, c.qty);
        try testing.expectError(c.err, b.apply(&r));
    }
    try testing.expectEqual(@as(u64, 1), b.applied());
    try testing.expectEqual(@as(u32, 9), b.order(2).?.qty);
    try testing.expectEqual(@as(u64, 9), b.symbol(1).ask_qty);
    try testing.expectEqual(@as(u64, 0), b.symbol(0).trades);
    put(&r, 'H', 0xFF, 0xFFFF, 0xFFFF_FFFF, 1, 0);
    try b.apply(&r);
    put(&r, 'D', 0xFF, 0xFFFF, 2, 0xFFFF_FFFF, 0xFFFF_FFFF);
    try b.apply(&r);
    try testing.expectEqual(@as(u64, 3), b.applied());
    try testing.expectEqual(@as(u32, 0), b.liveOrders());
    try testing.expectEqual(@as(u64, 0), b.symbol(1).ask_qty);
}

test "wrapping totals and extreme values" {
    var b = try book.Book.init(testing.allocator, 2, 1);
    defer b.deinit();
    var m = try Model.init(2, 1);
    defer m.deinit();
    const max = std.math.maxInt(u32);
    const n = 40_000;
    const s = try testing.allocator.alloc(u8, n * R);
    defer testing.allocator.free(s);
    for (0..n) |i| {
        const rec = s[i * R ..][0..R];
        switch (i % 4) {
            0 => put(rec, 'A', @intCast(i / 4 % 2), 0, 1, max, max),
            1 => put(rec, 'X', 0, 0, 1, 0, max - 1),
            2 => put(rec, 'T', 1, 0, 0, max, max),
            else => put(rec, 'X', 0, 0, 1, 0, 1),
        }
    }
    try m.apply(s);
    try b.apply(s);
    try expectSame(&b, &m, 0);
}
