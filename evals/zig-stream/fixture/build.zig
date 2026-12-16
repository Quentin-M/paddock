const std = @import("std");

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{});

    const book_mod = b.addModule("book", .{
        .root_source_file = b.path("src/book.zig"),
        .target = target,
        .optimize = optimize,
    });

    const tests = b.addTest(.{
        .root_module = b.createModule(.{
            .root_source_file = b.path("src/book_test.zig"),
            .target = target,
            .optimize = optimize,
            .imports = &.{
                .{ .name = "book", .module = book_mod },
            },
        }),
    });

    const run_tests = b.addRunArtifact(tests);
    const test_step = b.step("test", "Run book tests");
    test_step.dependOn(&run_tests.step);
}
