const std = @import("std");

pub const max_payload_len: usize = 64 * 1024;
pub const max_fields: usize = 256;
pub const max_key_len: usize = 256;
pub const max_val_len: usize = 16 * 1024;

pub const Error = error{
    BadMagic,
    InvalidFlags,
    BadVarint,
    Truncated,
    Overlong,
    InvalidKey,
    TrailingBytes,
    BufferTooSmall,
};

pub const Field = struct {
    key: []const u8,
    value: []const u8,
};

pub const Frame = struct {
    flags: u8,
    fields: []const Field,
    consumed: usize,
};

pub const FrameSpan = struct {
    flags: u8,
    fields_start: usize,
    fields_len: usize,
    consumed: usize,
};

const VarintResult = struct {
    value: u32,
    len: usize,
};

fn decodeVarint(buf: []const u8) Error!VarintResult {
    var value: u32 = 0;
    var i: usize = 0;
    while (i < 5) : (i += 1) {
        if (i >= buf.len) return error.Truncated;
        const b = buf[i];
        if (i == 4 and b > 0x0F) return error.BadVarint;
        const shift: u5 = @intCast(i * 7);
        value |= @as(u32, b & 0x7F) << shift;
        if ((b & 0x80) == 0) {
            if (i > 0 and b == 0) return error.BadVarint;
            return .{ .value = value, .len = i + 1 };
        }
    }
    return error.BadVarint;
}

const Header = struct {
    flags: u8,
    payload: []const u8,
    consumed: usize,
    field_count: usize,
    payload_pos: usize,
};

fn parseHeader(input: []const u8) Error!Header {
    if (input.len < 2) return error.Truncated;
    if (input[0] != 'P' or input[1] != 'K') return error.BadMagic;
    if (input.len < 3) return error.Truncated;
    const flags = input[2];
    if ((flags & 0xF8) != 0) return error.InvalidFlags;

    const plen_res = try decodeVarint(input[3..]);
    const payload_len: usize = plen_res.value;
    if (payload_len > max_payload_len) return error.Overlong;
    const header_len = 3 + plen_res.len;
    if (input.len - header_len < payload_len) return error.Truncated;

    const payload = input[header_len .. header_len + payload_len];
    const fc_res = try decodeVarint(payload);
    const field_count: usize = fc_res.value;
    if (field_count > max_fields) return error.Overlong;

    return .{
        .flags = flags,
        .payload = payload,
        .consumed = header_len + payload_len,
        .field_count = field_count,
        .payload_pos = fc_res.len,
    };
}

fn parseFields(payload: []const u8, start_pos: usize, field_count: usize, out: []Field) Error!void {
    var pos = start_pos;
    for (0..field_count) |idx| {
        const klen_res = try decodeVarint(payload[pos..]);
        pos += klen_res.len;
        const key_len: usize = klen_res.value;
        if (key_len == 0) return error.InvalidKey;
        if (key_len > max_key_len) return error.Overlong;
        if (payload.len - pos < key_len) return error.Truncated;
        const key = payload[pos .. pos + key_len];
        for (key) |c| {
            if (c < 0x21 or c > 0x7E) return error.InvalidKey;
        }
        pos += key_len;

        const vlen_res = try decodeVarint(payload[pos..]);
        pos += vlen_res.len;
        const val_len: usize = vlen_res.value;
        if (val_len > max_val_len) return error.Overlong;
        if (payload.len - pos < val_len) return error.Truncated;
        const value = payload[pos .. pos + val_len];
        pos += val_len;

        out[idx] = .{ .key = key, .value = value };
    }
    if (pos != payload.len) return error.TrailingBytes;
}

pub fn parseFrame(input: []const u8, out_fields: []Field) Error!Frame {
    const hdr = try parseHeader(input);
    if (hdr.field_count > out_fields.len) return error.BufferTooSmall;
    try parseFields(hdr.payload, hdr.payload_pos, hdr.field_count, out_fields[0..hdr.field_count]);
    return .{
        .flags = hdr.flags,
        .fields = out_fields[0..hdr.field_count],
        .consumed = hdr.consumed,
    };
}

pub fn parseStream(
    allocator: std.mem.Allocator,
    input: []const u8,
    out_frames: *std.ArrayList(FrameSpan),
    out_fields: *std.ArrayList(Field),
) (Error || std.mem.Allocator.Error)!void {
    const orig_frames_len = out_frames.items.len;
    const orig_fields_len = out_fields.items.len;
    errdefer {
        out_frames.shrinkRetainingCapacity(orig_frames_len);
        out_fields.shrinkRetainingCapacity(orig_fields_len);
    }

    var offset: usize = 0;
    while (offset < input.len) {
        const hdr = try parseHeader(input[offset..]);
        try out_fields.ensureUnusedCapacity(allocator, hdr.field_count);
        try out_frames.ensureUnusedCapacity(allocator, 1);

        const fields_start = out_fields.items.len;
        const dst = out_fields.addManyAsSliceAssumeCapacity(hdr.field_count);
        try parseFields(hdr.payload, hdr.payload_pos, hdr.field_count, dst);
        out_frames.appendAssumeCapacity(.{
            .flags = hdr.flags,
            .fields_start = fields_start,
            .fields_len = hdr.field_count,
            .consumed = hdr.consumed,
        });
        offset += hdr.consumed;
    }
}
