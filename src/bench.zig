//! Talon-Zig Benchmarks
//!
//! Measures Insert, BatchInsert100, Get, Scan, and ApplyPipeline operations.
//! Always compiled with ReleaseFast for consistent results.
//! Uses c_allocator (TigerStyle: no GPA on hot paths).
//!
//! Usage: zig build bench

const std = @import("std");
const talon = @import("talon");

const Allocator = std.mem.Allocator;
const Timer = std.time.Timer;

// TigerStyle: use libc malloc, not the debugging GPA allocator
const allocator = std.heap.c_allocator;

fn print(comptime fmt: []const u8, args: anytype) void {
    var buf: [4096]u8 = undefined;
    const msg = std.fmt.bufPrint(&buf, fmt, args) catch &buf;
    std.fs.File.stdout().writeAll(msg) catch {};
}

fn header(label: []const u8) void {
    print("\n{s}\n", .{label});
    print("{s:<30} {s:>12} {s:>12} {s:>12}\n", .{ "benchmark", "ops", "ns/op", "ops/sec" });
    print("{s}\n", .{"-" ** 70});
}

pub fn main() !void {
    print("talon-zig benchmarks (ReleaseFast)\n", .{});

    header("=== sync: false (no durability) ===");
    try benchInsert(50_000, false);
    try benchBatchInsert100(1_000, false);
    try benchGet(false);
    try benchScan(false);
    try benchApplyPipeline(500, false);

    header("=== sync: true (io_uring fdatasync) ===");
    try benchInsert(5_000, true);
    try benchBatchInsert100(200, true);
    try benchApplyPipeline(100, true);
}

fn benchInsert(n: usize, sync: bool) !void {
    const db_path = "/tmp/talon-zig-bench-insert.db";
    defer cleanup(db_path);
    cleanup(db_path);

    const db = try talon.DB.open(allocator, db_path, .{ .sync = sync });
    defer db.close();

    var key_buf: [32]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    var timer = try Timer.start();
    for (0..n) |i| {
        const key = std.fmt.bufPrint(&key_buf, "key-{d:0>10}", .{i}) catch unreachable;
        const val = std.fmt.bufPrint(&val_buf, "value-{d:0>10}", .{i}) catch unreachable;
        const b = db.newBatch();
        b.set(key, val);
        b.commit();
        db.closeBatch(b);
    }
    const elapsed = timer.read();
    printResult("Insert", n, elapsed);
}

fn benchBatchInsert100(batches: usize, sync: bool) !void {
    const per_batch: usize = 100;
    const total_ops = batches * per_batch;
    const db_path = "/tmp/talon-zig-bench-batch100.db";
    defer cleanup(db_path);
    cleanup(db_path);

    const db = try talon.DB.open(allocator, db_path, .{ .sync = sync });
    defer db.close();

    var key_buf: [32]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    var timer = try Timer.start();
    for (0..batches) |i| {
        const b = db.newBatch();
        for (0..per_batch) |j| {
            const nn = i * per_batch + j;
            const key = std.fmt.bufPrint(&key_buf, "key-{d:0>10}", .{nn}) catch unreachable;
            const val = std.fmt.bufPrint(&val_buf, "value-{d:0>10}", .{nn}) catch unreachable;
            b.set(key, val);
        }
        b.commit();
        db.closeBatch(b);
    }
    const elapsed = timer.read();
    printResult("BatchInsert100", total_ops, elapsed);
}

fn benchGet(sync: bool) !void {
    const population: usize = 100_000;
    const reads: usize = 500_000;
    const db_path = "/tmp/talon-zig-bench-get.db";
    defer cleanup(db_path);
    cleanup(db_path);

    const db = try talon.DB.open(allocator, db_path, .{ .sync = sync });
    defer db.close();

    var key_buf: [32]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    // Populate
    {
        const per_batch: usize = 1000;
        var i: usize = 0;
        while (i < population) {
            const b = db.newBatch();
            const end = @min(i + per_batch, population);
            while (i < end) : (i += 1) {
                const key = std.fmt.bufPrint(&key_buf, "key-{d:0>10}", .{i}) catch unreachable;
                const val = std.fmt.bufPrint(&val_buf, "value-{d:0>10}", .{i}) catch unreachable;
                b.set(key, val);
            }
            b.commit();
            db.closeBatch(b);
        }
    }

    // TigerStyle: fixed buffer on stack, zero heap allocation per read
    var read_buf: [4096]u8 = undefined;

    var timer = try Timer.start();
    for (0..reads) |i| {
        const key = std.fmt.bufPrint(&key_buf, "key-{d:0>10}", .{i % population}) catch unreachable;
        _ = db.getInto(key, &read_buf);
    }
    const elapsed = timer.read();
    printResult("Get", reads, elapsed);
}

fn benchScan(sync: bool) !void {
    const population: usize = 100_000;
    const scans: usize = 10_000;
    const db_path = "/tmp/talon-zig-bench-scan.db";
    defer cleanup(db_path);
    cleanup(db_path);

    const db = try talon.DB.open(allocator, db_path, .{ .sync = sync });
    defer db.close();

    var key_buf: [32]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    // Populate
    {
        const per_batch: usize = 1000;
        var i: usize = 0;
        while (i < population) {
            const b = db.newBatch();
            const end = @min(i + per_batch, population);
            while (i < end) : (i += 1) {
                const key = std.fmt.bufPrint(&key_buf, "key-{d:0>10}", .{i}) catch unreachable;
                const val = std.fmt.bufPrint(&val_buf, "value-{d:0>10}", .{i}) catch unreachable;
                b.set(key, val);
            }
            b.commit();
            db.closeBatch(b);
        }
    }

    var lower_buf: [32]u8 = undefined;
    var upper_buf: [32]u8 = undefined;

    var timer = try Timer.start();
    for (0..scans) |i| {
        const start = (i * 100) % 99_900;
        const lower = std.fmt.bufPrint(&lower_buf, "key-{d:0>10}", .{start}) catch unreachable;
        const upper = std.fmt.bufPrint(&upper_buf, "key-{d:0>10}", .{start + 100}) catch unreachable;

        const b = db.newBatch();
        var iter = b.newIterBounded(lower, upper);
        if (iter.first()) {
            while (iter.next()) {}
        }
        iter.close();
        db.closeBatch(b);
    }
    const elapsed = timer.read();
    printResult("Scan(100 keys)", scans, elapsed);
}

fn benchApplyPipeline(iterations: usize, sync: bool) !void {
    const db_path = "/tmp/talon-zig-bench-pipeline.db";
    defer cleanup(db_path);
    cleanup(db_path);

    const db = try talon.DB.open(allocator, db_path, .{ .sync = sync });
    defer db.close();

    var key_buf: [32]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    // Pre-populate with 10K keys
    {
        const b = db.newBatch();
        for (0..10_000) |i| {
            const key = std.fmt.bufPrint(&key_buf, "j|{d:0>10}", .{i}) catch unreachable;
            const val = std.fmt.bufPrint(&val_buf, "val-{d:0>10}", .{i}) catch unreachable;
            b.set(key, val);
        }
        b.commit();
        db.closeBatch(b);
    }

    const ops_per_batch: usize = 64;
    var lower_buf: [32]u8 = undefined;
    var upper_buf: [32]u8 = undefined;

    var timer = try Timer.start();
    for (0..iterations) |i| {
        const b = db.newBatch();
        for (0..ops_per_batch) |op| {
            const base = (i * ops_per_batch + op) * 5;

            // 5 sets
            for (0..5) |k| {
                const key = std.fmt.bufPrint(&key_buf, "j|{d:0>10}", .{10_000 + base + k}) catch unreachable;
                const val = std.fmt.bufPrint(&val_buf, "payload-{d:0>10}", .{base + k}) catch unreachable;
                b.set(key, val);
            }

            // 2 gets (zero-alloc via fixed buffer)
            {
                var get_buf: [4096]u8 = undefined;
                const key = std.fmt.bufPrint(&key_buf, "j|{d:0>10}", .{10_000 + base}) catch unreachable;
                _ = b.getInto(key, &get_buf);
            }
            {
                var get_buf: [4096]u8 = undefined;
                const key = std.fmt.bufPrint(&key_buf, "j|{d:0>10}", .{10_000 + base + 1}) catch unreachable;
                _ = b.getInto(key, &get_buf);
            }

            // 1 scan
            {
                const lower = std.fmt.bufPrint(&lower_buf, "j|{d:0>10}", .{base % 10_000}) catch unreachable;
                const upper = std.fmt.bufPrint(&upper_buf, "j|{d:0>10}", .{base % 10_000 + 10}) catch unreachable;
                var iter = b.newIterBounded(lower, upper);
                if (iter.first()) {
                    while (iter.next()) {}
                }
                iter.close();
            }
        }
        b.commit();
        db.closeBatch(b);
    }
    const elapsed = timer.read();
    printResult("ApplyPipeline(64 ops)", iterations, elapsed);
}

// --- Helpers ---

fn printResult(name: []const u8, ops: usize, elapsed_ns: u64) void {
    const ns_per_op = if (ops > 0) elapsed_ns / ops else 0;
    const ops_per_sec = if (elapsed_ns > 0) ops * std.time.ns_per_s / elapsed_ns else 0;
    print("{s:<30} {d:>12} {d:>12} {d:>12}\n", .{ name, ops, ns_per_op, ops_per_sec });
}

fn cleanup(db_path: []const u8) void {
    std.fs.cwd().deleteFile(db_path) catch {};
    // Delete .vlog companion
    var buf: [256]u8 = undefined;
    const vlog_path = std.fmt.bufPrint(&buf, "{s}.vlog", .{db_path}) catch return;
    std.fs.cwd().deleteFile(vlog_path) catch {};
}
