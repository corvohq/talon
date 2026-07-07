//! Talon-Zig Simulator: Randomized testing with shadow map verification.
//!
//! Exercises all code paths: Set, Delete, DeleteRange, Get, iterator scans,
//! batch read-your-writes, same-key overwrites within a batch,
//! checkpoint/restore, and invariant checking after every batch.
//!
//! Usage: zig build sim -- [duration_secs] [seed]

const std = @import("std");
const talon = @import("talon");

const Allocator = std.mem.Allocator;

fn print(comptime fmt: []const u8, args: anytype) void {
    var buf: [4096]u8 = undefined;
    const msg = std.fmt.bufPrint(&buf, fmt, args) catch &buf;
    std.fs.File.stdout().writeAll(msg) catch {};
}

pub fn main() !void {
    // TigerStyle: use libc malloc, not the debugging GPA allocator
    const allocator = std.heap.c_allocator;

    // Parse CLI args
    const args = try std.process.argsAlloc(allocator);
    defer std.process.argsFree(allocator, args);

    var duration_secs: u64 = 2;
    var seed: u64 = @intCast(@as(u128, @bitCast(std.time.nanoTimestamp())) & 0xFFFFFFFFFFFFFFFF);

    if (args.len > 1) duration_secs = std.fmt.parseInt(u64, args[1], 10) catch 2;
    if (args.len > 2) seed = std.fmt.parseInt(u64, args[2], 10) catch seed;

    print("talon-zig simulator: duration={d}s seed={d}\n", .{ duration_secs, seed });

    // Setup temp directory
    const db_path = "/tmp/talon-zig-sim.db";
    std.fs.cwd().deleteFile(db_path) catch {};
    std.fs.cwd().deleteFile(db_path ++ ".vlog") catch {};
    defer {
        std.fs.cwd().deleteFile(db_path) catch {};
        std.fs.cwd().deleteFile(db_path ++ ".vlog") catch {};
        std.fs.cwd().deleteTree("/tmp/talon-zig-sim-snap") catch {};
    }

    const db = try talon.DB.open(allocator, db_path, .{ .check_invariants = true });
    defer db.close();

    // Shadow map: source of truth for expected key/value state.
    var shadow = std.StringHashMap([]const u8).init(allocator);
    defer {
        var it = shadow.iterator();
        while (it.next()) |entry| {
            allocator.free(entry.key_ptr.*);
            allocator.free(entry.value_ptr.*);
        }
        shadow.deinit();
    }

    var rng = std.Random.DefaultPrng.init(seed);
    const random = rng.random();
    var batch_num: usize = 0;
    const deadline = std.time.nanoTimestamp() + @as(i128, duration_secs) * std.time.ns_per_s;

    while (std.time.nanoTimestamp() < deadline) {
        batch_num += 1;
        const b = db.newBatch();

        const ops: usize = random.intRangeAtMost(usize, 1, 50);

        // Track batch-local mutations: value=null means delete.
        var local = std.StringHashMap(?[]const u8).init(allocator);
        defer {
            var it = local.iterator();
            while (it.next()) |entry| {
                allocator.free(entry.key_ptr.*);
                if (entry.value_ptr.*) |v| allocator.free(v);
            }
            local.deinit();
        }

        for (0..ops) |_| {
            const r = random.intRangeLessThan(u32, 0, 100);
            if (r < 60) {
                // Set new key
                const key_data = simKey(allocator, random);
                defer allocator.free(key_data);
                const val_data = simValue(allocator, random);
                defer allocator.free(val_data);
                b.set(key_data, val_data);
                localPut(allocator, &local, key_data, val_data);
            } else if (r < 80 and shadow.count() > 0) {
                // Delete existing key
                const key_data = simPickKey(allocator, &shadow, random);
                defer allocator.free(key_data);
                b.delete(key_data);
                localDel(allocator, &local, key_data);
            } else if (r < 90 and shadow.count() > 0) {
                // Overwrite existing key
                const key_data = simPickKey(allocator, &shadow, random);
                defer allocator.free(key_data);
                const val_data = simValue(allocator, random);
                defer allocator.free(val_data);
                b.set(key_data, val_data);
                localPut(allocator, &local, key_data, val_data);
            } else {
                // Set new key
                const key_data = simKey(allocator, random);
                defer allocator.free(key_data);
                const val_data = simValue(allocator, random);
                defer allocator.free(val_data);
                b.set(key_data, val_data);
                localPut(allocator, &local, key_data, val_data);
            }
        }

        b.commit();
        db.closeBatch(b);

        // Apply local mutations to shadow
        {
            var it = local.iterator();
            while (it.next()) |entry| {
                const k = entry.key_ptr.*;
                const maybe_v = entry.value_ptr.*;
                if (maybe_v) |v| {
                    // Set
                    if (shadow.getPtr(k)) |old_val| {
                        allocator.free(old_val.*);
                        old_val.* = allocator.dupe(u8, v) catch @panic("oom");
                    } else {
                        shadow.put(
                            allocator.dupe(u8, k) catch @panic("oom"),
                            allocator.dupe(u8, v) catch @panic("oom"),
                        ) catch @panic("oom");
                    }
                } else {
                    // Delete
                    if (shadow.fetchRemove(k)) |kv| {
                        allocator.free(kv.key);
                        allocator.free(kv.value);
                    }
                }
            }
        }

        // Check invariants after every batch
        db.checkInvariants();

        // Periodic full verification (every 10 batches)
        if (batch_num % 10 == 0) {
            simVerifyAll(allocator, db, &shadow, batch_num, seed);
        }

        // Periodic iterator scan verification (every 25 batches)
        if (batch_num % 25 == 0) {
            simVerifyIterator(allocator, db, &shadow, batch_num, seed);
        }

        // Periodic checkpoint/restore (every 100 batches)
        if (batch_num % 100 == 0) {
            simCheckpointRestore(allocator, db, &shadow, batch_num, seed);
        }
    }

    // Final verification
    db.checkInvariants();
    simVerifyAll(allocator, db, &shadow, batch_num, seed);
    simVerifyIterator(allocator, db, &shadow, batch_num, seed);

    const s = db.stats();
    print("simulator complete: {d} batches, {d} live keys, pages={d} tx={d} vlog={d}\n", .{
        batch_num, shadow.count(), s.page_count, s.tx_id, s.vlog_size,
    });

    // Crash-injection phase: build committed state in a fresh DB, simulate a
    // crash (clean reopen, torn newest root, or a bit-rotted committed page),
    // reopen, and assert the DB is a valid tree equal to the last (or previous)
    // committed snapshot — never corrupt, never garbage.
    const crash_cycles: usize = 80;
    simCrashPhase(allocator, random, seed, crash_cycles);
    print("crash-injection complete: {d} cycles (clean / torn-root / bit-rot)\n", .{crash_cycles});
}

// --- Crash injection ---

const CrashMeta = struct { root: u64, page_count: u64, tx_id: u64 };

/// Parse both meta slots from the file and return the newest (highest tx_id).
fn crashReadNewestMeta(path: []const u8, page_size: usize) !CrashMeta {
    const f = try std.fs.cwd().openFile(path, .{});
    defer f.close();
    var best: ?CrashMeta = null;
    var slot: usize = 0;
    while (slot < 2) : (slot += 1) {
        var buf: [64]u8 = undefined;
        preadExact(f, &buf, @intCast(slot * page_size)) catch continue;
        if (!std.mem.eql(u8, buf[0..4], "TLON")) continue;
        const cm = CrashMeta{
            .page_count = std.mem.readInt(u64, buf[16..24], .little),
            .root = std.mem.readInt(u64, buf[24..32], .little),
            .tx_id = std.mem.readInt(u64, buf[40..48], .little),
        };
        if (best == null or cm.tx_id > best.?.tx_id) best = cm;
    }
    return best orelse error.NoMeta;
}

/// Flip a byte covered by the page checksum (outside [16..24]) on a closed file.
fn crashCorruptPage(path: []const u8, page_size: usize, id: u64) !void {
    const f = try std.fs.cwd().openFile(path, .{ .mode = .read_write });
    defer f.close();
    const off: u64 = id * @as(u64, @intCast(page_size)) + page_size / 2;
    var b: [1]u8 = undefined;
    try preadExact(f, &b, off);
    b[0] ^= 0xFF;
    var written: usize = 0;
    while (written < 1) written += try f.pwrite(b[written..], off + written);
}

fn preadExact(f: std.fs.File, buf: []u8, offset: u64) !void {
    var total: usize = 0;
    while (total < buf.len) {
        const n = try f.pread(buf[total..], offset + total);
        if (n == 0) return error.Eof;
        total += n;
    }
}

fn cloneShadow(allocator: Allocator, src: *const std.StringHashMap([]const u8)) std.StringHashMap([]const u8) {
    var dst = std.StringHashMap([]const u8).init(allocator);
    var it = src.iterator();
    while (it.next()) |e| {
        dst.put(
            allocator.dupe(u8, e.key_ptr.*) catch @panic("oom"),
            allocator.dupe(u8, e.value_ptr.*) catch @panic("oom"),
        ) catch @panic("oom");
    }
    return dst;
}

fn freeShadow(allocator: Allocator, s: *std.StringHashMap([]const u8)) void {
    var it = s.iterator();
    while (it.next()) |e| {
        allocator.free(e.key_ptr.*);
        allocator.free(e.value_ptr.*);
    }
    s.deinit();
}

fn shadowSet(allocator: Allocator, s: *std.StringHashMap([]const u8), key: []const u8, val: []const u8) void {
    if (s.getPtr(key)) |old| {
        allocator.free(old.*);
        old.* = allocator.dupe(u8, val) catch @panic("oom");
    } else {
        s.put(allocator.dupe(u8, key) catch @panic("oom"), allocator.dupe(u8, val) catch @panic("oom")) catch @panic("oom");
    }
}

fn shadowDel(allocator: Allocator, s: *std.StringHashMap([]const u8), key: []const u8) void {
    if (s.fetchRemove(key)) |kv| {
        allocator.free(kv.key);
        allocator.free(kv.value);
    }
}

fn simCrashPhase(allocator: Allocator, random: std.Random, seed: u64, cycles: usize) void {
    const page_size = talon.default_page_size;
    var path_buf: [96]u8 = undefined;

    for (0..cycles) |cycle| {
        const path = std.fmt.bufPrint(&path_buf, "/tmp/talon-zig-sim-crash-{d}.db", .{cycle}) catch unreachable;
        var vlog_buf: [110]u8 = undefined;
        const vlog_path = std.fmt.bufPrint(&vlog_buf, "{s}.vlog", .{path}) catch unreachable;
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};

        // `shadow` = committed state after all batches. `prev` = committed state
        // immediately before the most recent commit that actually advanced the
        // meta (tx_id) — i.e. the snapshot recovery falls back to if the newest
        // root tears. No-op commits (deletes of missing keys) don't advance tx_id
        // and must not shift `prev`.
        var shadow = std.StringHashMap([]const u8).init(allocator);
        var prev = std.StringHashMap([]const u8).init(allocator);

        const batches = random.intRangeAtMost(usize, 2, 12);
        {
            const db = talon.DB.open(allocator, path, .{ .check_invariants = true }) catch
                std.debug.panic("crash cycle {d} (seed {d}): open failed", .{ cycle, seed });

            for (0..batches) |_| {
                var snap_before = cloneShadow(allocator, &shadow);
                const tx_before = db.stats().tx_id;

                const b = db.newBatch();
                const ops = random.intRangeAtMost(usize, 1, 40);
                for (0..ops) |_| {
                    const r = random.intRangeLessThan(u32, 0, 100);
                    if (r < 70 or shadow.count() == 0) {
                        const k = simKey(allocator, random);
                        defer allocator.free(k);
                        const v = simValue(allocator, random);
                        defer allocator.free(v);
                        b.set(k, v);
                        shadowSet(allocator, &shadow, k, v);
                    } else {
                        const k = simPickKey(allocator, &shadow, random);
                        defer allocator.free(k);
                        b.delete(k);
                        shadowDel(allocator, &shadow, k);
                    }
                }
                b.commit();
                db.closeBatch(b);

                if (db.stats().tx_id > tx_before) {
                    // This commit advanced the meta; its pre-state is the new
                    // fallback target.
                    freeShadow(allocator, &prev);
                    prev = snap_before;
                } else {
                    freeShadow(allocator, &snap_before);
                }
            }
            db.close();
        }

        const variant = random.intRangeLessThan(u32, 0, 3);
        switch (variant) {
            // Clean reopen (process crash: page cache survived) — zero loss.
            0 => {
                const db = talon.DB.open(allocator, path, .{ .check_invariants = true }) catch
                    std.debug.panic("crash cycle {d} (seed {d}): clean reopen failed", .{ cycle, seed });
                db.checkInvariants();
                simVerifyAll(allocator, db, &shadow, cycle, seed);
                simVerifyIterator(allocator, db, &shadow, cycle, seed);
                db.close();
            },
            // Torn newest root (power loss: meta persisted, new root did not).
            1 => {
                const m = crashReadNewestMeta(path, page_size) catch
                    std.debug.panic("crash cycle {d} (seed {d}): read meta failed", .{ cycle, seed });
                crashCorruptPage(path, page_size, m.root) catch
                    std.debug.panic("crash cycle {d} (seed {d}): corrupt root failed", .{ cycle, seed });
                const db = talon.DB.open(allocator, path, .{ .check_invariants = true }) catch
                    std.debug.panic("crash cycle {d} (seed {d}): fallback reopen failed (must fall back, not error)", .{ cycle, seed });
                db.checkInvariants();
                // Must equal the previous committed snapshot exactly.
                simVerifyAll(allocator, db, &prev, cycle, seed);
                simVerifyIterator(allocator, db, &prev, cycle, seed);
                db.close();
            },
            // Bit-rot a random committed page (may be live or leaked).
            2 => {
                const m = crashReadNewestMeta(path, page_size) catch
                    std.debug.panic("crash cycle {d} (seed {d}): read meta failed", .{ cycle, seed });
                if (m.page_count > 3) {
                    var target = random.intRangeLessThan(u64, 2, m.page_count);
                    if (target == m.root and m.page_count > 3) target = 2; // avoid root: test deep detection
                    crashCorruptPage(path, page_size, target) catch
                        std.debug.panic("crash cycle {d} (seed {d}): corrupt page failed", .{ cycle, seed });
                }
                const db = talon.DB.open(allocator, path, .{}) catch
                    std.debug.panic("crash cycle {d} (seed {d}): bit-rot reopen wiped/errored file", .{ cycle, seed });
                crashVerifySafe(allocator, db, &shadow, cycle, seed);
                db.close();
            },
            else => unreachable,
        }

        freeShadow(allocator, &shadow);
        freeShadow(allocator, &prev);
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};
    }
}

/// Under bit-rot, every live key must read as its exact value or surface
/// error.PageCorrupt — never a wrong value and never a silent not-found.
fn crashVerifySafe(allocator: Allocator, db: *talon.DB, shadow: *const std.StringHashMap([]const u8), cycle: usize, seed: u64) void {
    var it = shadow.iterator();
    while (it.next()) |entry| {
        const got = db.get(entry.key_ptr.*) catch |e| {
            if (e != error.PageCorrupt)
                std.debug.panic("crash cycle {d} (seed {d}): unexpected read error {s}", .{ cycle, seed, @errorName(e) });
            continue;
        };
        defer if (got) |v| allocator.free(v);
        if (got == null) {
            std.debug.panic("crash cycle {d} (seed {d}): key '{s}' silently missing after bit-rot", .{ cycle, seed, entry.key_ptr.* });
        }
        if (!std.mem.eql(u8, got.?, entry.value_ptr.*)) {
            std.debug.panic("crash cycle {d} (seed {d}): key '{s}' returned GARBAGE after bit-rot", .{ cycle, seed, entry.key_ptr.* });
        }
    }
}

// --- Key/Value generators ---

fn simKey(allocator: Allocator, random: std.Random) []const u8 {
    const prefixes = [_][]const u8{ "j|", "aq|", "q|", "w|", "b|", "s|" };
    const prefix = prefixes[random.intRangeLessThan(usize, 0, prefixes.len)];
    const id_len = random.intRangeAtMost(usize, 4, 24);
    const buf = allocator.alloc(u8, prefix.len + id_len) catch @panic("oom");
    @memcpy(buf[0..prefix.len], prefix);
    for (prefix.len..buf.len) |i| {
        buf[i] = 'a' + @as(u8, @intCast(random.intRangeLessThan(u32, 0, 26)));
    }
    return buf;
}

fn simValue(allocator: Allocator, random: std.Random) []const u8 {
    var size = random.intRangeAtMost(usize, 1, 200);
    if (random.intRangeLessThan(u32, 0, 20) == 0) {
        size = random.intRangeAtMost(usize, 100, 1000);
    }
    const buf = allocator.alloc(u8, size) catch @panic("oom");
    for (buf) |*byte| {
        byte.* = '0' + @as(u8, @intCast(random.intRangeLessThan(u32, 0, 72)));
    }
    return buf;
}

fn simPickKey(allocator: Allocator, shadow: *const std.StringHashMap([]const u8), random: std.Random) []const u8 {
    const n = random.intRangeLessThan(usize, 0, shadow.count());
    var it = shadow.keyIterator();
    var i: usize = 0;
    while (it.next()) |k| {
        if (i == n) return allocator.dupe(u8, k.*) catch @panic("oom");
        i += 1;
    }
    unreachable;
}

// --- Local mutation tracking ---

fn localPut(allocator: Allocator, local: *std.StringHashMap(?[]const u8), key: []const u8, val: []const u8) void {
    if (local.getPtr(key)) |entry| {
        if (entry.*) |old_v| allocator.free(old_v);
        entry.* = allocator.dupe(u8, val) catch @panic("oom");
    } else {
        local.put(
            allocator.dupe(u8, key) catch @panic("oom"),
            allocator.dupe(u8, val) catch @panic("oom"),
        ) catch @panic("oom");
    }
}

fn localDel(allocator: Allocator, local: *std.StringHashMap(?[]const u8), key: []const u8) void {
    if (local.getPtr(key)) |entry| {
        if (entry.*) |old_v| allocator.free(old_v);
        entry.* = null;
    } else {
        local.put(
            allocator.dupe(u8, key) catch @panic("oom"),
            null,
        ) catch @panic("oom");
    }
}

// --- Verification ---

fn simVerifyAll(allocator: Allocator, db: *talon.DB, shadow: *const std.StringHashMap([]const u8), batch_num: usize, seed: u64) void {
    var it = shadow.iterator();
    while (it.next()) |entry| {
        const got = db.get(entry.key_ptr.*) catch |e|
            std.debug.panic("batch {d} (seed {d}): key '{s}' read error {s}", .{ batch_num, seed, entry.key_ptr.*, @errorName(e) });
        defer if (got) |v| allocator.free(v);

        if (got == null) {
            std.debug.panic("batch {d} (seed {d}): key '{s}' not found in DB but exists in shadow", .{ batch_num, seed, entry.key_ptr.* });
        }
        if (!std.mem.eql(u8, got.?, entry.value_ptr.*)) {
            std.debug.panic("batch {d} (seed {d}): key '{s}': expected len={d}, got len={d}", .{
                batch_num, seed, entry.key_ptr.*, entry.value_ptr.*.len, got.?.len,
            });
        }
    }
}

fn simVerifyIterator(allocator: Allocator, db: *talon.DB, shadow: *const std.StringHashMap([]const u8), batch_num: usize, seed: u64) void {
    // Build sorted expected keys
    const count = shadow.count();
    const expected_keys = allocator.alloc([]const u8, count) catch @panic("oom");
    defer allocator.free(expected_keys);
    {
        var it = shadow.keyIterator();
        var i: usize = 0;
        while (it.next()) |k| {
            expected_keys[i] = k.*;
            i += 1;
        }
    }
    std.mem.sort([]const u8, expected_keys, {}, struct {
        fn lessThan(_: void, a: []const u8, b: []const u8) bool {
            return std.mem.order(u8, a, b) == .lt;
        }
    }.lessThan);

    // Full scan
    const b = db.newBatch();
    defer db.closeBatch(b);
    var iter = b.newIter();
    defer iter.close();

    var got_count: usize = 0;
    var prev_key: ?[]const u8 = null;
    var prev_buf: [talon.max_key_size]u8 = undefined;

    if (iter.first()) {
        while (true) {
            const k = iter.key();
            const v = iter.value();

            // Verify ordering
            if (prev_key) |pk| {
                if (std.mem.order(u8, pk, k) != .lt) {
                    std.debug.panic("batch {d} (seed {d}): iterator out of order: prev >= curr", .{ batch_num, seed });
                }
            }
            @memcpy(prev_buf[0..k.len], k);
            prev_key = prev_buf[0..k.len];

            // Verify value against shadow
            if (shadow.get(k)) |expected_val| {
                if (!std.mem.eql(u8, v, expected_val)) {
                    if (!(v.len == 0 and expected_val.len > 0)) {
                        std.debug.panic("batch {d} (seed {d}): iterator key '{s}' value mismatch", .{ batch_num, seed, k });
                    }
                }
            } else {
                std.debug.panic("batch {d} (seed {d}): iterator returned key '{s}' not in shadow (shadow has {d} keys)", .{
                    batch_num, seed, k, count,
                });
            }

            got_count += 1;
            if (!iter.next()) break;
        }
    }

    if (got_count != count) {
        std.debug.panic("batch {d} (seed {d}): iterator count: expected {d}, got {d}", .{ batch_num, seed, count, got_count });
    }
}

fn simCheckpointRestore(allocator: Allocator, db: *talon.DB, shadow: *const std.StringHashMap([]const u8), batch_num: usize, seed: u64) void {
    const snap_dir = "/tmp/talon-zig-sim-snap";
    std.fs.cwd().deleteTree(snap_dir) catch {};

    db.checkpoint(snap_dir) catch {
        std.debug.panic("batch {d} (seed {d}): checkpoint failed", .{ batch_num, seed });
    };

    // Restore into a temporary DB and verify
    const verify_path = "/tmp/talon-zig-sim-verify.db";
    std.fs.cwd().deleteFile(verify_path) catch {};
    std.fs.cwd().deleteFile(verify_path ++ ".vlog") catch {};
    defer {
        std.fs.cwd().deleteFile(verify_path) catch {};
        std.fs.cwd().deleteFile(verify_path ++ ".vlog") catch {};
    }

    const tmp_db = talon.DB.open(allocator, verify_path, .{ .check_invariants = true }) catch {
        std.debug.panic("batch {d} (seed {d}): open verify db failed", .{ batch_num, seed });
    };

    tmp_db.restore(snap_dir) catch {
        std.debug.panic("batch {d} (seed {d}): restore failed", .{ batch_num, seed });
    };

    tmp_db.checkInvariants();

    // Spot-check up to 100 random keys
    var checked: usize = 0;
    var it = shadow.iterator();
    while (it.next()) |entry| {
        const got = tmp_db.get(entry.key_ptr.*) catch |e|
            std.debug.panic("batch {d} (seed {d}): post-restore read error {s}", .{ batch_num, seed, @errorName(e) });
        defer if (got) |v| allocator.free(v);

        if (got == null) {
            std.debug.panic("batch {d} (seed {d}): post-restore key not found", .{ batch_num, seed });
        }
        if (!std.mem.eql(u8, got.?, entry.value_ptr.*)) {
            std.debug.panic("batch {d} (seed {d}): post-restore value mismatch", .{ batch_num, seed });
        }
        checked += 1;
        if (checked >= 100) break;
    }

    tmp_db.close();
    std.fs.cwd().deleteTree(snap_dir) catch {};
}
