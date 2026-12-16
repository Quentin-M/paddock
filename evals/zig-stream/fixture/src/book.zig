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

const Order = struct {
    next_free: ?*Order align(64) = null,
    id: u32 = 0,
    price: u32 = 0,
    qty: u32 = 0,
    symbol: u16 = 0,
    side: u8 = 0,
};

pub const Book = struct {
    gpa: std.mem.Allocator,
    capacity: u32,
    slots: []?*Order,
    pool: []Order,
    free_head: ?*Order,
    stats: []SymbolStats,
    live: u32 = 0,
    applied_records: u64 = 0,

    pub fn init(gpa: std.mem.Allocator, capacity: u32, symbols: u16) std.mem.Allocator.Error!Book {
        const slots = try gpa.alloc(?*Order, capacity);
        errdefer gpa.free(slots);
        const pool = try gpa.alloc(Order, capacity);
        errdefer gpa.free(pool);
        const stats = try gpa.alloc(SymbolStats, symbols);
        @memset(slots, null);
        @memset(stats, .{});
        var head: ?*Order = null;
        var i = pool.len;
        while (i > 0) {
            i -= 1;
            pool[i] = .{ .next_free = head };
            head = &pool[i];
        }
        return .{
            .gpa = gpa,
            .capacity = capacity,
            .slots = slots,
            .pool = pool,
            .free_head = head,
            .stats = stats,
        };
    }

    pub fn deinit(self: *Book) void {
        self.gpa.free(self.slots);
        self.gpa.free(self.pool);
        self.gpa.free(self.stats);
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
        const o = self.slots[id] orelse return null;
        return .{ .price = o.price, .qty = o.qty, .symbol = o.symbol, .side = @enumFromInt(o.side) };
    }

    pub fn symbol(self: *const Book, sym: u16) SymbolStats {
        return self.stats[sym];
    }

    pub fn apply(self: *Book, stream: []const u8) Error!void {
        const whole = stream.len - stream.len % record_len;
        var off: usize = 0;
        while (off + 4 * record_len <= whole) : (off += 4 * record_len) {
            inline for (0..4) |k| {
                try self.step(stream[off + k * record_len ..][0..record_len]);
            }
        }
        while (off < whole) : (off += record_len) {
            try self.step(stream[off..][0..record_len]);
        }
        if (whole != stream.len) return error.Truncated;
    }

    inline fn step(self: *Book, rec: *const [record_len]u8) Error!void {
        const side = rec[1];
        const sym = std.mem.readInt(u16, rec[2..4], .little);
        const id = std.mem.readInt(u32, rec[4..8], .little);
        const price = std.mem.readInt(u32, rec[8..12], .little);
        const qty = std.mem.readInt(u32, rec[12..16], .little);
        switch (rec[0]) {
            'A' => {
                if (side > 1) return error.BadSide;
                if (sym >= self.stats.len) return error.BadSymbol;
                if (id >= self.capacity) return error.BadOrder;
                if (qty == 0) return error.BadQty;
                if (self.slots[id] != null) return error.DuplicateOrder;
                const o = self.free_head.?;
                self.free_head = o.next_free;
                o.* = .{ .id = id, .price = price, .qty = qty, .symbol = sym, .side = side };
                self.slots[id] = o;
                self.live += 1;
                self.resting(sym, side).* += qty;
            },
            'X' => {
                const o = try self.lookup(id);
                if (qty == 0 or qty > o.qty) return error.BadQty;
                const s = &self.stats[o.symbol];
                s.volume +%= qty;
                s.notional +%= @as(u64, qty) * o.price;
                s.trades +%= 1;
                self.consume(o, qty);
            },
            'R' => {
                const o = try self.lookup(id);
                if (qty == 0 or qty > o.qty) return error.BadQty;
                self.consume(o, qty);
            },
            'D' => {
                const o = try self.lookup(id);
                self.consume(o, o.qty);
            },
            'T' => {
                if (sym >= self.stats.len) return error.BadSymbol;
                if (qty == 0) return error.BadQty;
                const s = &self.stats[sym];
                s.volume +%= qty;
                s.notional +%= @as(u64, qty) * price;
                s.trades +%= 1;
            },
            'H' => {},
            else => return error.BadKind,
        }
        self.applied_records += 1;
    }

    inline fn lookup(self: *Book, id: u32) Error!*Order {
        if (id >= self.capacity) return error.BadOrder;
        return self.slots[id] orelse error.UnknownOrder;
    }

    inline fn resting(self: *Book, sym: u16, side: u8) *u64 {
        const s = &self.stats[sym];
        return if (side == 0) &s.bid_qty else &s.ask_qty;
    }

    inline fn consume(self: *Book, o: *Order, qty: u32) void {
        self.resting(o.symbol, o.side).* -= qty;
        o.qty -= qty;
        if (o.qty == 0) {
            self.slots[o.id] = null;
            o.next_free = self.free_head;
            self.free_head = o;
            self.live -= 1;
        }
    }
};
