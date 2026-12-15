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

pub fn parseFrame(input: []const u8, out_fields: []Field) Error!Frame {
    _ = input;
    _ = out_fields;
    return error.Truncated;
}

pub fn parseStream(
    allocator: std.mem.Allocator,
    input: []const u8,
    out_frames: *std.ArrayList(FrameSpan),
    out_fields: *std.ArrayList(Field),
) (Error || std.mem.Allocator.Error)!void {
    _ = allocator;
    _ = input;
    _ = out_frames;
    _ = out_fields;
    return error.Truncated;
}
