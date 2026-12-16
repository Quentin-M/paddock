const std = @import("std");
const Io = std.Io;
const book = @import("book.zig");

const batch_records: usize = 4096;
const reps: usize = 3;

/// Generates valid feed streams against a shadow model of live orders.
const Gen = struct {
    rng: std.Random.DefaultPrng,
    cap: u32,
    symbols: u16,
    perm: []u32,
    pos: []u32,
    rem: []u32,
    live: u32 = 0,

    fn init(gpa: std.mem.Allocator, seed: u64, cap: u32, symbols: u16) !Gen {
        const perm = try gpa.alloc(u32, cap);
        const pos = try gpa.alloc(u32, cap);
        const rem = try gpa.alloc(u32, cap);
        for (perm, pos, 0..) |*p, *q, i| {
            p.* = @intCast(i);
            q.* = @intCast(i);
        }
        @memset(rem, 0);
        return .{ .rng = .init(seed), .cap = cap, .symbols = symbols, .perm = perm, .pos = pos, .rem = rem };
    }

    fn deinit(g: *Gen, gpa: std.mem.Allocator) void {
        gpa.free(g.perm);
        gpa.free(g.pos);
        gpa.free(g.rem);
    }

    fn swap(g: *Gen, a: u32, b: u32) void {
        const ia = g.perm[a];
        const ib = g.perm[b];
        g.perm[a] = ib;
        g.perm[b] = ia;
        g.pos[ib] = a;
        g.pos[ia] = b;
    }

    fn put(out: []u8, kind: u8, side: u8, sym: u16, id: u32, price: u32, qty: u32) void {
        out[0] = kind;
        out[1] = side;
        std.mem.writeInt(u16, out[2..4], sym, .little);
        std.mem.writeInt(u32, out[4..8], id, .little);
        std.mem.writeInt(u32, out[8..12], price, .little);
        std.mem.writeInt(u32, out[12..16], qty, .little);
    }

    fn add(g: *Gen, out: []u8) void {
        const r = g.rng.random();
        const k = g.live + r.uintLessThan(u32, g.cap - g.live);
        g.swap(k, g.live);
        const id = g.perm[g.live];
        g.live += 1;
        const qty = 1 + r.uintLessThan(u32, 1000);
        g.rem[id] = qty;
        put(out, 'A', r.uintLessThan(u8, 2), r.uintLessThan(u16, g.symbols), id, 1 + r.uintLessThan(u32, 1_000_000), qty);
    }

    fn remove(g: *Gen, id: u32) void {
        g.swap(g.pos[id], g.live - 1);
        g.live -= 1;
        g.rem[id] = 0;
    }

    fn pickLive(g: *Gen) u32 {
        return g.perm[g.rng.random().uintLessThan(u32, g.live)];
    }

    fn mixed(g: *Gen, out: []u8, lo: u32, hi: u32) void {
        const r = g.rng.random();
        const roll = r.uintLessThan(u32, 100);
        var kind: u8 = if (roll < 30) 'A' else if (roll < 50) 'X' else if (roll < 60) 'R' else if (roll < 80) 'D' else if (roll < 92) 'T' else 'H';
        const needs_live = kind == 'X' or kind == 'R' or kind == 'D';
        if (kind == 'A' and g.live >= hi) kind = 'D';
        if (needs_live and g.live <= lo) kind = 'A';
        switch (kind) {
            'A' => g.add(out),
            'X', 'R' => {
                const id = g.pickLive();
                const left = g.rem[id];
                const full_pct: u32 = if (kind == 'X') 50 else 30;
                const qty = if (left == 1 or r.uintLessThan(u32, 100) < full_pct) left else 1 + r.uintLessThan(u32, left - 1);
                if (qty == left) g.remove(id) else g.rem[id] = left - qty;
                put(out, kind, r.int(u8), r.int(u16), id, r.int(u32), qty);
            },
            'D' => {
                const id = g.pickLive();
                g.remove(id);
                put(out, 'D', r.int(u8), r.int(u16), id, r.int(u32), r.int(u32));
            },
            'T' => put(out, 'T', r.int(u8), r.uintLessThan(u16, g.symbols), r.int(u32), 1 + r.uintLessThan(u32, 1_000_000), 1 + r.uintLessThan(u32, 5000)),
            else => put(out, 'H', r.int(u8), r.int(u16), r.int(u32), r.int(u32), r.int(u32)),
        }
    }
};

const Workload = struct {
    cap: u32,
    symbols: u16,
    prefill: []u8,
    stream: []u8,

    fn build(gpa: std.mem.Allocator, seed: u64, cap: u32, symbols: u16, records: usize) !Workload {
        var g = try Gen.init(gpa, seed, cap, symbols);
        defer g.deinit(gpa);
        const target = cap / 2;
        const prefill = try gpa.alloc(u8, @as(usize, target) * book.record_len);
        for (0..target) |i| g.add(prefill[i * book.record_len ..][0..book.record_len]);
        const stream = try gpa.alloc(u8, records * book.record_len);
        const lo = cap / 2 - cap / 16;
        const hi = cap / 2 + cap / 16;
        for (0..records) |i| g.mixed(stream[i * book.record_len ..][0..book.record_len], lo, hi);
        return .{ .cap = cap, .symbols = symbols, .prefill = prefill, .stream = stream };
    }

    fn deinit(w: *Workload, gpa: std.mem.Allocator) void {
        gpa.free(w.prefill);
        gpa.free(w.stream);
    }
};

fn run(io: Io, out: *Io.Writer, name: []const u8, w: *const Workload, lat: []u64) !void {
    const records = w.stream.len / book.record_len;
    const batches = records / batch_records;
    for (0..reps) |_| {
        var b = try book.Book.init(std.heap.page_allocator, w.cap, w.symbols);
        defer b.deinit();
        try b.apply(w.prefill);
        var total: u64 = 0;
        for (0..batches) |i| {
            const chunk = w.stream[i * batch_records * book.record_len ..][0 .. batch_records * book.record_len];
            const t0 = Io.Timestamp.now(io, .awake);
            try b.apply(chunk);
            const dt: u64 = @intCast(@max(1, t0.durationTo(Io.Timestamp.now(io, .awake)).toNanoseconds()));
            lat[i] = dt;
            total += dt;
        }
        if (b.applied() != w.prefill.len / book.record_len + records) return error.WrongAppliedCount;
        var check: u64 = b.liveOrders();
        for (0..w.symbols) |s| {
            const st = b.symbol(@intCast(s));
            check +%= st.bid_qty +% st.ask_qty *% 3 +% st.volume *% 5 +% st.notional *% 7 +% st.trades *% 11;
        }
        std.mem.doNotOptimizeAway(check);
        std.mem.sort(u64, lat[0..batches], {}, std.sort.asc(u64));
        const p99 = lat[(batches * 99) / 100];
        const ns_per_op = @as(f64, @floatFromInt(total)) / @as(f64, @floatFromInt(records));
        try out.print("{s} {d} {d:.3} ns/op {d:.0} ops/s {d} p99_batch_ns\n", .{ name, records, ns_per_op, 1e9 / ns_per_op, p99 });
        try out.flush();
    }
}

pub fn main(init: std.process.Init) !void {
    const gpa = std.heap.page_allocator;
    const io = init.io;
    var buf: [1024]u8 = undefined;
    var fw: Io.File.Writer = .init(.stdout(), io, &buf);
    const out = &fw.interface;

    const records: usize = 4 * 1024 * 1024;
    const lat = try gpa.alloc(u64, records / batch_records);
    defer gpa.free(lat);

    {
        var w = try Workload.build(gpa, 0x5eed_0001, 1 << 20, 1024, records);
        defer w.deinit(gpa);
        try run(io, out, "BenchmarkStreamLarge", &w, lat);
    }
    {
        var w = try Workload.build(gpa, 0x5eed_0002, 1 << 14, 256, records);
        defer w.deinit(gpa);
        try run(io, out, "BenchmarkStreamSmall", &w, lat);
    }
}
