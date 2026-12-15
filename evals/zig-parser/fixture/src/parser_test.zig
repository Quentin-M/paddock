const std = @import("std");
const parser = @import("parser");

test "parse single frame" {
    const input = [_]u8{
        'P', 'K',
        0x03,
        0x0D, // payload_len = 13
        0x01, // field_count = 1
        0x04, 'h', 'o', 's', 't',
        0x06, 'l', 'o', 'c', 'a', 'l', '0',
    };
    var fields: [4]parser.Field = undefined;
    const frame = try parser.parseFrame(&input, &fields);
    try std.testing.expectEqual(@as(u8, 0x03), frame.flags);
    try std.testing.expectEqual(@as(usize, input.len), frame.consumed);
    try std.testing.expectEqual(@as(usize, 1), frame.fields.len);
    try std.testing.expectEqualStrings("host", frame.fields[0].key);
    try std.testing.expectEqualStrings("local0", frame.fields[0].value);
}

test "parse stream of two frames" {
    const input = [_]u8{
        'P', 'K', 0x01, 0x01, 0x00,
        'P', 'K', 0x02, 0x05, 0x01, 0x01, 'a', 0x01, 'b',
    };
    const gpa = std.testing.allocator;
    var frames: std.ArrayList(parser.FrameSpan) = .empty;
    defer frames.deinit(gpa);
    var fields: std.ArrayList(parser.Field) = .empty;
    defer fields.deinit(gpa);

    try parser.parseStream(gpa, &input, &frames, &fields);
    try std.testing.expectEqual(@as(usize, 2), frames.items.len);
    try std.testing.expectEqual(@as(u8, 0x01), frames.items[0].flags);
    try std.testing.expectEqual(@as(usize, 0), frames.items[0].fields_len);
    try std.testing.expectEqual(@as(u8, 0x02), frames.items[1].flags);
    try std.testing.expectEqual(@as(usize, 1), frames.items[1].fields_len);
    const f1 = fields.items[frames.items[1].fields_start..][0..frames.items[1].fields_len];
    try std.testing.expectEqualStrings("a", f1[0].key);
    try std.testing.expectEqualStrings("b", f1[0].value);
}

test "bad magic rejected" {
    const input = [_]u8{ 'X', 'Y', 0x00, 0x01, 0x00 };
    var fields: [2]parser.Field = undefined;
    try std.testing.expectError(error.BadMagic, parser.parseFrame(&input, &fields));
}
