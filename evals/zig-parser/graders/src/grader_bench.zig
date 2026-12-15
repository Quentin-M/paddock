const std = @import("std");
const Io = std.Io;
const parser = @import("parser.zig");

const CountingAllocator = struct {
    child: std.mem.Allocator,
    allocs: u64 = 0,
    bytes: u64 = 0,

    fn allocator(self: *CountingAllocator) std.mem.Allocator {
        return .{
            .ptr = self,
            .vtable = &.{
                .alloc = alloc,
                .resize = resize,
                .remap = remap,
                .free = free,
            },
        };
    }

    fn alloc(ctx: *anyopaque, len: usize, alignment: std.mem.Alignment, ret_addr: usize) ?[*]u8 {
        const self: *CountingAllocator = @ptrCast(@alignCast(ctx));
        const res = self.child.rawAlloc(len, alignment, ret_addr);
        if (res != null) {
            self.allocs += 1;
            self.bytes += len;
        }
        return res;
    }

    fn resize(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ret_addr: usize) bool {
        const self: *CountingAllocator = @ptrCast(@alignCast(ctx));
        const ok = self.child.rawResize(memory, alignment, new_len, ret_addr);
        if (ok and new_len > memory.len) {
            self.allocs += 1;
            self.bytes += new_len - memory.len;
        }
        return ok;
    }

    fn remap(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ret_addr: usize) ?[*]u8 {
        const self: *CountingAllocator = @ptrCast(@alignCast(ctx));
        const res = self.child.rawRemap(memory, alignment, new_len, ret_addr);
        if (res != null and new_len > memory.len) {
            self.allocs += 1;
            self.bytes += new_len - memory.len;
        }
        return res;
    }

    fn free(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, ret_addr: usize) void {
        const self: *CountingAllocator = @ptrCast(@alignCast(ctx));
        self.child.rawFree(memory, alignment, ret_addr);
    }
};

fn appendVarint(gpa: std.mem.Allocator, list: *std.ArrayList(u8), v: u32) !void {
    var x = v;
    while (true) {
        var b: u8 = @intCast(x & 0x7F);
        x >>= 7;
        if (x != 0) b |= 0x80;
        try list.append(gpa, b);
        if (x == 0) break;
    }
}

fn buildSampleFrame(gpa: std.mem.Allocator) ![]u8 {
    var payload: std.ArrayList(u8) = .empty;
    defer payload.deinit(gpa);
    const fields = [_]parser.Field{
        .{ .key = "service", .value = "order-router" },
        .{ .key = "region", .value = "us-east-1" },
        .{ .key = "trace_id", .value = "4bf92f3577b34da6a3ce929d0e0e4736" },
        .{ .key = "symbol", .value = "XBTUSD" },
        .{ .key = "side", .value = "buy" },
        .{ .key = "price", .value = "98250.50" },
        .{ .key = "qty", .value = "12500" },
        .{ .key = "client", .value = "mm-alpha-07" },
    };
    try appendVarint(gpa, &payload, @intCast(fields.len));
    for (fields) |f| {
        try appendVarint(gpa, &payload, @intCast(f.key.len));
        try payload.appendSlice(gpa, f.key);
        try appendVarint(gpa, &payload, @intCast(f.value.len));
        try payload.appendSlice(gpa, f.value);
    }
    var out: std.ArrayList(u8) = .empty;
    try out.appendSlice(gpa, "PK");
    try out.append(gpa, 0x05);
    try appendVarint(gpa, &out, @intCast(payload.items.len));
    try out.appendSlice(gpa, payload.items);
    return out.toOwnedSlice(gpa);
}

pub fn main(init: std.process.Init) !void {
    const gpa = init.gpa;
    const io = init.io;

    const single_frame = try buildSampleFrame(gpa);
    defer gpa.free(single_frame);

    var stream_list: std.ArrayList(u8) = .empty;
    defer stream_list.deinit(gpa);
    for (0..4) |_| {
        try stream_list.appendSlice(gpa, single_frame);
    }
    const stream_data = stream_list.items;

    var stdout_buf: [1024]u8 = undefined;
    var stdout_fw: Io.File.Writer = .init(.stdout(), io, &stdout_buf);
    const stdout = &stdout_fw.interface;

    // BenchmarkParse: parseStream with reusable buffers and CountingAllocator
    {
        var frames: std.ArrayList(parser.FrameSpan) = .empty;
        defer frames.deinit(gpa);
        var fields: std.ArrayList(parser.Field) = .empty;
        defer fields.deinit(gpa);

        // Warmup & pre-size caller buffers
        for (0..10_000) |_| {
            frames.clearRetainingCapacity();
            fields.clearRetainingCapacity();
            try parser.parseStream(gpa, stream_data, &frames, &fields);
        }

        const iters: u64 = 300_000;
        var sink: usize = 0;

        for (0..3) |_| {
            var counter = CountingAllocator{ .child = gpa };
            const alloc = counter.allocator();

            const start = Io.Timestamp.now(io, .awake);
            for (0..iters) |_| {
                frames.clearRetainingCapacity();
                fields.clearRetainingCapacity();
                try parser.parseStream(alloc, stream_data, &frames, &fields);
                sink +%= frames.items.len +% fields.items.len;
            }
            const elapsed_ns: u64 = @intCast(@max(1, start.durationTo(Io.Timestamp.now(io, .awake)).toNanoseconds()));
            std.mem.doNotOptimizeAway(sink);

            const ns_per_op = @as(f64, @floatFromInt(elapsed_ns)) / @as(f64, @floatFromInt(iters));
            const b_per_op: f64 = if (counter.bytes == 0) 0 else @max(0.001, @as(f64, @floatFromInt(counter.bytes)) / @as(f64, @floatFromInt(iters)));
            const allocs_per_op: f64 = if (counter.allocs == 0) 0 else @max(0.001, @as(f64, @floatFromInt(counter.allocs)) / @as(f64, @floatFromInt(iters)));
            try stdout.print("BenchmarkParse {d} {d:.2} ns/op {d:.3} B/op {d:.3} allocs/op\n", .{
                iters,
                ns_per_op,
                b_per_op,
                allocs_per_op,
            });
        }
    }

    // BenchmarkParseFrame: single-frame parse into stack buffer
    {
        var out_fields: [16]parser.Field = undefined;
        for (0..20_000) |_| {
            const f = try parser.parseFrame(single_frame, &out_fields);
            std.mem.doNotOptimizeAway(f.fields.len);
        }

        const iters: u64 = 1_000_000;
        var sink: usize = 0;

        for (0..3) |_| {
            const start = Io.Timestamp.now(io, .awake);
            for (0..iters) |_| {
                const f = try parser.parseFrame(single_frame, &out_fields);
                sink +%= f.consumed +% f.fields.len;
            }
            const elapsed_ns: u64 = @intCast(@max(1, start.durationTo(Io.Timestamp.now(io, .awake)).toNanoseconds()));
            std.mem.doNotOptimizeAway(sink);

            const ns_per_op = @as(f64, @floatFromInt(elapsed_ns)) / @as(f64, @floatFromInt(iters));
            try stdout.print("BenchmarkParseFrame {d} {d:.2} ns/op 0 B/op 0 allocs/op\n", .{
                iters,
                ns_per_op,
            });
        }
    }

    try stdout.flush();
}
