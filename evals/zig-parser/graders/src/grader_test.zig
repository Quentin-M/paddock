const std = @import("std");
const parser = @import("parser.zig");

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

fn encodeFrame(gpa: std.mem.Allocator, out: *std.ArrayList(u8), flags: u8, fields: []const parser.Field) !void {
    var payload: std.ArrayList(u8) = .empty;
    defer payload.deinit(gpa);
    try appendVarint(gpa, &payload, @intCast(fields.len));
    for (fields) |f| {
        try appendVarint(gpa, &payload, @intCast(f.key.len));
        try payload.appendSlice(gpa, f.key);
        try appendVarint(gpa, &payload, @intCast(f.value.len));
        try payload.appendSlice(gpa, f.value);
    }
    try out.appendSlice(gpa, "PK");
    try out.append(gpa, flags);
    try appendVarint(gpa, out, @intCast(payload.items.len));
    try out.appendSlice(gpa, payload.items);
}

test "zero-copy aliasing and multi-field frame" {
    const gpa = std.testing.allocator;
    var raw: std.ArrayList(u8) = .empty;
    defer raw.deinit(gpa);

    const expected = [_]parser.Field{
        .{ .key = "method", .value = "POST" },
        .{ .key = "empty_val", .value = "" },
        .{ .key = "bin-key_0!", .value = "\x00\xFF\x01\x7Fhello" },
        .{ .key = "z", .value = "value with spaces and \t\n tabs" },
    };
    try encodeFrame(gpa, &raw, 0x07, &expected);
    try raw.appendSlice(gpa, "EXTRA_NEXT_FRAME_BYTES");

    var buf: [8]parser.Field = undefined;
    const frame = try parser.parseFrame(raw.items, &buf);
    try std.testing.expectEqual(@as(u8, 0x07), frame.flags);
    try std.testing.expectEqual(@as(usize, raw.items.len - "EXTRA_NEXT_FRAME_BYTES".len), frame.consumed);
    try std.testing.expectEqual(expected.len, frame.fields.len);

    const base_start = @intFromPtr(raw.items.ptr);
    const base_end = base_start + raw.items.len;
    for (expected, frame.fields) |exp, got| {
        try std.testing.expectEqualStrings(exp.key, got.key);
        try std.testing.expectEqualStrings(exp.value, got.value);
        if (got.key.len > 0) {
            const p = @intFromPtr(got.key.ptr);
            try std.testing.expect(p >= base_start and p + got.key.len <= base_end);
        }
        if (got.value.len > 0) {
            const p = @intFromPtr(got.value.ptr);
            try std.testing.expect(p >= base_start and p + got.value.len <= base_end);
        }
    }
}

test "every truncation point fails cleanly with Truncated" {
    const gpa = std.testing.allocator;
    var raw: std.ArrayList(u8) = .empty;
    defer raw.deinit(gpa);

    var long_val: [300]u8 = undefined;
    @memset(&long_val, 'v');
    const fields = [_]parser.Field{
        .{ .key = "alpha", .value = &long_val },
        .{ .key = "beta", .value = "12345" },
    };
    try encodeFrame(gpa, &raw, 0x05, &fields);

    var out: [4]parser.Field = undefined;
    for (0..raw.items.len) |cut| {
        try std.testing.expectError(error.Truncated, parser.parseFrame(raw.items[0..cut], &out));
    }
}

test "bad magic and invalid flags" {
    var out: [4]parser.Field = undefined;
    try std.testing.expectError(error.BadMagic, parser.parseFrame(&[_]u8{ 'P', 'X', 0, 1, 0 }, &out));
    try std.testing.expectError(error.BadMagic, parser.parseFrame(&[_]u8{ 'Q', 'K', 0, 1, 0 }, &out));
    try std.testing.expectError(error.InvalidFlags, parser.parseFrame(&[_]u8{ 'P', 'K', 0x08, 1, 0 }, &out));
    try std.testing.expectError(error.InvalidFlags, parser.parseFrame(&[_]u8{ 'P', 'K', 0x80, 1, 0 }, &out));
    try std.testing.expectError(error.InvalidFlags, parser.parseFrame(&[_]u8{ 'P', 'K', 0xFF, 1, 0 }, &out));
}

test "bad varints: non-canonical, overflow, >5 bytes" {
    var out: [4]parser.Field = undefined;
    // Non-canonical 0 encoded as 0x80, 0x00
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x80, 0x00 }, &out));
    // Non-canonical 1 encoded as 0x81, 0x00
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x81, 0x00, 0x00 }, &out));
    // 5th byte overflow (> 0x0F)
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x80, 0x80, 0x80, 0x80, 0x10 }, &out));
    // 5th byte continuation bit set (6+ byte varint)
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x80, 0x80, 0x80, 0x80, 0x80 }, &out));
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x01 }, &out));
    // Non-canonical varint inside payload (field_count)
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x02, 0x80, 0x00 }, &out));
    // Non-canonical varint inside payload (key_len)
    try std.testing.expectError(error.BadVarint, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x05, 0x01, 0x81, 0x00, 'a', 0x00 }, &out));
    // Truncated varint mid-sequence
    try std.testing.expectError(error.Truncated, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 0x80, 0x80 }, &out));
}

test "overlong payload, field_count, key_len, val_len and buffer too small" {
    const gpa = std.testing.allocator;
    var out: [4]parser.Field = undefined;

    // payload_len = max_payload_len + 1
    {
        var raw: std.ArrayList(u8) = .empty;
        defer raw.deinit(gpa);
        try raw.appendSlice(gpa, "PK\x00");
        try appendVarint(gpa, &raw, @intCast(parser.max_payload_len + 1));
        try std.testing.expectError(error.Overlong, parser.parseFrame(raw.items, &out));
    }

    // field_count = max_fields + 1 (must return Overlong, not BufferTooSmall)
    {
        var raw: std.ArrayList(u8) = .empty;
        defer raw.deinit(gpa);
        var payload: std.ArrayList(u8) = .empty;
        defer payload.deinit(gpa);
        try appendVarint(gpa, &payload, @intCast(parser.max_fields + 1));
        try raw.appendSlice(gpa, "PK\x00");
        try appendVarint(gpa, &raw, @intCast(payload.items.len));
        try raw.appendSlice(gpa, payload.items);
        try std.testing.expectError(error.Overlong, parser.parseFrame(raw.items, &out));
    }

    // BufferTooSmall when field_count <= max_fields but > out.len
    {
        var raw: std.ArrayList(u8) = .empty;
        defer raw.deinit(gpa);
        const f = [_]parser.Field{
            .{ .key = "a", .value = "1" },
            .{ .key = "b", .value = "2" },
            .{ .key = "c", .value = "3" },
        };
        try encodeFrame(gpa, &raw, 0, &f);
        var small: [2]parser.Field = undefined;
        try std.testing.expectError(error.BufferTooSmall, parser.parseFrame(raw.items, &small));
    }

    // key_len > max_key_len
    {
        var raw: std.ArrayList(u8) = .empty;
        defer raw.deinit(gpa);
        var payload: std.ArrayList(u8) = .empty;
        defer payload.deinit(gpa);
        try appendVarint(gpa, &payload, 1);
        try appendVarint(gpa, &payload, @intCast(parser.max_key_len + 1));
        try raw.appendSlice(gpa, "PK\x00");
        try appendVarint(gpa, &raw, @intCast(payload.items.len));
        try raw.appendSlice(gpa, payload.items);
        try std.testing.expectError(error.Overlong, parser.parseFrame(raw.items, &out));
    }

    // val_len > max_val_len
    {
        var raw: std.ArrayList(u8) = .empty;
        defer raw.deinit(gpa);
        var payload: std.ArrayList(u8) = .empty;
        defer payload.deinit(gpa);
        try appendVarint(gpa, &payload, 1);
        try appendVarint(gpa, &payload, 1);
        try payload.append(gpa, 'k');
        try appendVarint(gpa, &payload, @intCast(parser.max_val_len + 1));
        try raw.appendSlice(gpa, "PK\x00");
        try appendVarint(gpa, &raw, @intCast(payload.items.len));
        try raw.appendSlice(gpa, payload.items);
        try std.testing.expectError(error.Overlong, parser.parseFrame(raw.items, &out));
    }
}

test "invalid keys and trailing bytes" {
    var out: [4]parser.Field = undefined;
    // Empty key (key_len == 0)
    try std.testing.expectError(error.InvalidKey, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 3, 1, 0, 0 }, &out));
    // Space in key (0x20)
    try std.testing.expectError(error.InvalidKey, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 5, 1, 2, 'a', ' ', 0 }, &out));
    // DEL in key (0x7F)
    try std.testing.expectError(error.InvalidKey, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 4, 1, 1, 0x7F, 0 }, &out));
    // High bit byte in key (0x80)
    try std.testing.expectError(error.InvalidKey, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 4, 1, 1, 0x80, 0 }, &out));
    // Control char in key (0x0A)
    try std.testing.expectError(error.InvalidKey, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 4, 1, 1, '\n', 0 }, &out));
    // Trailing bytes inside payload
    try std.testing.expectError(error.TrailingBytes, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 2, 0, 0x42 }, &out));
    // Field extends past payload_len even when outer input has more bytes
    try std.testing.expectError(error.Truncated, parser.parseFrame(&[_]u8{ 'P', 'K', 0, 4, 1, 1, 'a', 5, '1', '2', '3', '4', '5' }, &out));
}

test "max boundaries succeed" {
    const gpa = std.testing.allocator;
    var raw: std.ArrayList(u8) = .empty;
    defer raw.deinit(gpa);

    var max_key: [parser.max_key_len]u8 = undefined;
    @memset(&max_key, 'K');
    var max_val: [parser.max_val_len]u8 = undefined;
    @memset(&max_val, 0xAB);

    const f = [_]parser.Field{.{ .key = &max_key, .value = &max_val }};
    try encodeFrame(gpa, &raw, 0x07, &f);

    var out: [1]parser.Field = undefined;
    const frame = try parser.parseFrame(raw.items, &out);
    try std.testing.expectEqual(@as(usize, 1), frame.fields.len);
    try std.testing.expectEqualSlices(u8, &max_key, frame.fields[0].key);
    try std.testing.expectEqualSlices(u8, &max_val, frame.fields[0].value);
}

test "parseStream empty, multi-frame, rollback on error, OOM safety" {
    const gpa = std.testing.allocator;
    var frames: std.ArrayList(parser.FrameSpan) = .empty;
    defer frames.deinit(gpa);
    var fields: std.ArrayList(parser.Field) = .empty;
    defer fields.deinit(gpa);

    // Empty input
    try parser.parseStream(gpa, "", &frames, &fields);
    try std.testing.expectEqual(@as(usize, 0), frames.items.len);
    try std.testing.expectEqual(@as(usize, 0), fields.items.len);

    // Build 12-frame valid stream
    var stream: std.ArrayList(u8) = .empty;
    defer stream.deinit(gpa);
    const f1 = [_]parser.Field{ .{ .key = "k1", .value = "v1" }, .{ .key = "k2", .value = "v2" } };
    const f2 = [_]parser.Field{.{ .key = "only", .value = "" }};
    for (0..6) |i| {
        try encodeFrame(gpa, &stream, @intCast(i & 7), &f1);
        try encodeFrame(gpa, &stream, @intCast((i + 1) & 7), &f2);
    }

    try parser.parseStream(gpa, stream.items, &frames, &fields);
    try std.testing.expectEqual(@as(usize, 12), frames.items.len);
    try std.testing.expectEqual(@as(usize, 18), fields.items.len);

    // Verify rollback preserves pre-existing entries on mid-stream error
    var bad_stream: std.ArrayList(u8) = .empty;
    defer bad_stream.deinit(gpa);
    try bad_stream.appendSlice(gpa, stream.items);
    try bad_stream.appendSlice(gpa, "PK\x00\x02\x00\xFF"); // TrailingBytes on last frame

    try std.testing.expectError(error.TrailingBytes, parser.parseStream(gpa, bad_stream.items, &frames, &fields));
    try std.testing.expectEqual(@as(usize, 12), frames.items.len);
    try std.testing.expectEqual(@as(usize, 18), fields.items.len);

    // OOM check with std.testing.checkAllAllocationFailures
    const OomCtx = struct {
        fn run(alloc: std.mem.Allocator, data: []const u8) !void {
            var fr: std.ArrayList(parser.FrameSpan) = .empty;
            defer fr.deinit(alloc);
            var fl: std.ArrayList(parser.Field) = .empty;
            defer fl.deinit(alloc);
            try parser.parseStream(alloc, data, &fr, &fl);
            try std.testing.expectEqual(@as(usize, 12), fr.items.len);
            try std.testing.expectEqual(@as(usize, 18), fl.items.len);
        }
    };
    try std.testing.checkAllAllocationFailures(gpa, OomCtx.run, .{stream.items});
}

test "deterministic malformed corpus never panics or leaks" {
    const gpa = std.testing.allocator;
    var prng = std.Random.DefaultPrng.init(0x5EED_CAFE_1234_5678);
    const rand = prng.random();

    var frames: std.ArrayList(parser.FrameSpan) = .empty;
    defer frames.deinit(gpa);
    var fields: std.ArrayList(parser.Field) = .empty;
    defer fields.deinit(gpa);

    var buf: [256]u8 = undefined;
    var out: [16]parser.Field = undefined;

    for (0..2000) |iter| {
        const len = rand.uintLessThan(usize, buf.len);
        rand.bytes(buf[0..len]);
        if (iter % 2 == 0 and len >= 2) {
            buf[0] = 'P';
            buf[1] = 'K';
            if (len >= 3) buf[2] &= 0x07;
        }
        _ = parser.parseFrame(buf[0..len], &out) catch {};
        frames.clearRetainingCapacity();
        fields.clearRetainingCapacity();
        parser.parseStream(gpa, buf[0..len], &frames, &fields) catch {};
    }
}
