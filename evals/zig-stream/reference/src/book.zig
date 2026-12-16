const std = @import("std");

pub const record_len: usize = 16;

pub const Kind = enum(u8) {
    add = 'A',
    execute = 'X',
    reduce = 'R',
    delete = 'D',
    trade = 'T',
    heartbeat = 'H',
};

pub const Error = error{
    BadKind,
    BadSide,
    BadSymbol,
    BadOrder,
    BadQty,
    DuplicateOrder,
    UnknownOrder,
    Truncated,
};

pub const Side = enum(u1) { bid = 0, ask = 1 };

pub const OrderView = struct {
    price: u32,
    qty: u32,
    symbol: u16,
    side: Side,
};

pub const SymbolStats = struct {
    bid_qty: u64 = 0,
    ask_qty: u64 = 0,
    volume: u64 = 0,
    notional: u64 = 0,
    trades: u64 = 0,
};

const Slot = extern struct {
    price: u32 = 0,
    qty: u32 = 0,
    symbol: u16 = 0,
    side: u16 = 0,
    _pad: u32 = 0,
};

const Totals = extern struct {
    rest: [2]u64 = .{ 0, 0 },
    volume: u64 = 0,
    notional: u64 = 0,
    trades: u64 = 0,
};

/// Per-kind masks that turn every record into the same straight-line update.
const Op = struct {
    from_rec: u32 = 0,
    use_id: u32 = 0,
    sub: u32 = 0,
    keep: u32 = 0,
    set: u32 = 0,
    traded: u32 = 0,
    check: u32 = bad_kind,
};

const bad_kind: u32 = 1 << 0;
const chk_id: u32 = 1 << 1;
const chk_live: u32 = 1 << 2;
const chk_dead: u32 = 1 << 3;
const chk_sym: u32 = 1 << 4;
const chk_qpos: u32 = 1 << 5;
const chk_qle: u32 = 1 << 6;
const chk_side: u32 = 1 << 7;

const all: u32 = 0xFFFF_FFFF;

const ops = blk: {
    var t = [_]Op{.{}} ** 256;
    t['A'] = .{ .from_rec = all, .use_id = all, .set = all, .check = chk_id | chk_dead | chk_sym | chk_qpos | chk_side };
    t['X'] = .{ .use_id = all, .sub = all, .keep = all, .traded = all, .check = chk_id | chk_live | chk_qpos | chk_qle };
    t['R'] = .{ .use_id = all, .sub = all, .keep = all, .check = chk_id | chk_live | chk_qpos | chk_qle };
    t['D'] = .{ .use_id = all, .check = chk_id | chk_live };
    t['T'] = .{ .from_rec = all, .keep = all, .traded = all, .check = chk_sym | chk_qpos };
    t['H'] = .{ .keep = all, .check = 0 };
    break :blk t;
};

const lookahead: usize = 24;

pub const Book = struct {
    gpa: std.mem.Allocator,
    capacity: u32,
    slots: []Slot,
    totals: []Totals,
    live: u32 = 0,
    applied_records: u64 = 0,

    pub fn init(gpa: std.mem.Allocator, capacity: u32, symbols: u16) std.mem.Allocator.Error!Book {
        const slots = try gpa.alloc(Slot, @as(usize, capacity) + 1);
        errdefer gpa.free(slots);
        const totals = try gpa.alloc(Totals, symbols);
        @memset(slots, .{});
        @memset(totals, .{});
        return .{ .gpa = gpa, .capacity = capacity, .slots = slots, .totals = totals };
    }

    pub fn deinit(self: *Book) void {
        self.gpa.free(self.slots);
        self.gpa.free(self.totals);
        self.* = undefined;
    }

    pub fn applied(self: *const Book) u64 {
        return self.applied_records;
    }

    pub fn liveOrders(self: *const Book) u32 {
        return self.live;
    }

    pub fn order(self: *const Book, id: u32) ?OrderView {
        if (id >= self.capacity) return null;
        const s = self.slots[id];
        if (s.qty == 0) return null;
        return .{ .price = s.price, .qty = s.qty, .symbol = s.symbol, .side = @enumFromInt(s.side) };
    }

    pub fn symbol(self: *const Book, sym: u16) SymbolStats {
        const t = self.totals[sym];
        return .{ .bid_qty = t.rest[0], .ask_qty = t.rest[1], .volume = t.volume, .notional = t.notional, .trades = t.trades };
    }

    pub fn apply(self: *Book, stream: []const u8) Error!void {
        var c: Cursor = .{
            .slots = self.slots.ptr,
            .totals = self.totals.ptr,
            .cap = self.capacity,
            .symbols = @intCast(self.totals.len),
            .live = self.live,
        };
        defer {
            self.live = c.live;
            self.applied_records += c.done;
        }
        const n = stream.len / record_len;
        const pf_end = n -| lookahead;
        var i: usize = 0;
        while (i < pf_end) : (i += 1) {
            const ahead = std.mem.readInt(u32, stream[(i + lookahead) * record_len + 4 ..][0..4], .little);
            @prefetch(&c.slots[@min(ahead, c.cap)], .{ .rw = .write, .locality = 3 });
            try c.step(stream[i * record_len ..][0..record_len]);
        }
        while (i < n) : (i += 1) try c.step(stream[i * record_len ..][0..record_len]);
        if (stream.len % record_len != 0) return error.Truncated;
    }
};

/// Register-resident view of a Book for the duration of one apply call.
const Cursor = struct {
    slots: [*]Slot,
    totals: [*]Totals,
    cap: u32,
    symbols: u32,
    live: u32,
    done: u64 = 0,

    inline fn step(c: *Cursor, rec: *const [record_len]u8) Error!void {
        const op = ops[rec[0]];
        const side: u32 = rec[1];
        const sym: u32 = std.mem.readInt(u16, rec[2..4], .little);
        const id = std.mem.readInt(u32, rec[4..8], .little);
        const price = std.mem.readInt(u32, rec[8..12], .little);
        const q = std.mem.readInt(u32, rec[12..16], .little);
        const idx = c.cap ^ ((@min(id, c.cap) ^ c.cap) & op.use_id);
        const o = c.slots[idx];
        const live: u32 = @intFromBool(o.qty != 0);
        const fail = op.check & (bad_kind |
            (chk_id * @as(u32, @intFromBool(id >= c.cap))) |
            (chk_live * (live ^ 1)) |
            (chk_dead * live) |
            (chk_sym * @as(u32, @intFromBool(sym >= c.symbols))) |
            (chk_qpos * @as(u32, @intFromBool(q == 0))) |
            (chk_qle * @as(u32, @intFromBool(q > o.qty))) |
            (chk_side * @as(u32, @intFromBool(side > 1))));
        if (fail != 0) return c.diagnose(rec);

        const m = op.from_rec;
        const sym_e = (sym & m) | (o.symbol & ~m);
        const side_e = ((side & m) | (o.side & ~m)) & 1;
        const price_e = (price & m) | (o.price & ~m);
        const newq = ((o.qty -% (q & op.sub)) & op.keep) | (q & op.set);
        const tq: u64 = q & op.traded;
        const t = &c.totals[sym_e];
        t.rest[side_e] +%= @bitCast(@as(i64, newq) - @as(i64, o.qty));
        t.volume +%= tq;
        t.notional +%= tq * price_e;
        t.trades +%= op.traded & 1;
        c.slots[idx] = .{ .price = price_e, .qty = newq, .symbol = @intCast(sym_e), .side = @intCast(side_e) };
        c.live = c.live +% @intFromBool(newq != 0) -% live;
        c.done += 1;
    }

    fn diagnose(c: *const Cursor, rec: *const [record_len]u8) Error {
        @branchHint(.cold);
        const side = rec[1];
        const sym = std.mem.readInt(u16, rec[2..4], .little);
        const id = std.mem.readInt(u32, rec[4..8], .little);
        const q = std.mem.readInt(u32, rec[12..16], .little);
        switch (rec[0]) {
            'A' => {
                if (side > 1) return error.BadSide;
                if (sym >= c.symbols) return error.BadSymbol;
                if (id >= c.cap) return error.BadOrder;
                if (q == 0) return error.BadQty;
                return error.DuplicateOrder;
            },
            'X', 'R', 'D' => {
                if (id >= c.cap) return error.BadOrder;
                if (c.slots[id].qty == 0) return error.UnknownOrder;
                return error.BadQty;
            },
            'T' => {
                if (sym >= c.symbols) return error.BadSymbol;
                return error.BadQty;
            },
            else => return error.BadKind,
        }
    }
};
