//! Talon-Zig: A purpose-built B+ tree storage engine.
//!
//! Zero-alloc read path through mmap. Single writer + concurrent readers via RwLock.
//! No WAL, no LSM compaction, no MVCC, no bloom filters.
//! Optional io_uring-backed sync for single-node durability.
//!
//! TigerStyle: assertions verify invariants at every mutation boundary.

const std = @import("std");
const builtin = @import("builtin");
const linux = std.os.linux;
const Allocator = std.mem.Allocator;
/// TigerStyle: assertions are production safety nets, not debug-only hints.
/// Always panics on failure — never compiles to unreachable in ReleaseFast.
inline fn assert(ok: bool) void {
    if (!ok) {
        @branchHint(.cold);
        @panic("talon: assertion failure");
    }
}

fn ManagedArrayList(comptime T: type) type {
    return std.array_list.AlignedManaged(T, null);
}

// ============================================================================
// Constants
// ============================================================================

/// Page header layout:
///   [0..2]   flags
///   [2..4]   count
///   [4..8]   cell_data_used
///   [8..16]  next
///   [16..24] checksum (crc64 over the page with this field zeroed)
/// Cell data begins at page_header_size. Growing this constant propagates to all
/// offset math; the checksum lives in the last 8 header bytes.
pub const page_header_size: usize = 24;
const page_checksum_off: usize = 16;

const page_type_internal: u16 = 0x02;
const page_type_leaf: u16 = 0x03;

const val_len_vlog: u16 = 0xFFFE;
const vlog_ptr_size: usize = 12;
const invalid_page_id: u64 = 0;

pub const max_key_size: usize = 512;
pub const max_batch_size: usize = 1 << 20;
const max_tree_depth: usize = 8;
const max_vlog_entry: usize = 256 * 1024;

const meta_magic = "TLON";
const meta_version: u32 = 1;
const meta_size: usize = 64;

const vlog_magic = "TVLG";
const vlog_version: u32 = 1;
const vlog_header_size: usize = 16;

pub const default_page_size: usize = 4096;
pub const default_inline_threshold: usize = 1024;
pub const default_grow_bytes: u64 = 64 * 1024 * 1024;

// ============================================================================
// Options
// ============================================================================

pub const Options = struct {
    page_size: usize = default_page_size,
    inline_threshold: usize = default_inline_threshold,
    grow_bytes: u64 = default_grow_bytes,
    check_invariants: bool = false,
    /// Enable fdatasync on commit for crash safety without replication.
    /// Not needed when a replication protocol (e.g. primary-backup) provides durability.
    sync: bool = false,
};

// ============================================================================
// CRC64-ECMA (comptime lookup table)
// ============================================================================

const crc64_ecma_poly: u64 = 0xC96C5795D7870F42;

const crc64_table: [256]u64 = blk: {
    @setEvalBranchQuota(10_000);
    var table: [256]u64 = undefined;
    for (0..256) |i| {
        var crc: u64 = i;
        for (0..8) |_| {
            if (crc & 1 != 0) {
                crc = (crc >> 1) ^ crc64_ecma_poly;
            } else {
                crc >>= 1;
            }
        }
        table[i] = crc;
    }
    break :blk table;
};

fn crc64Cont(crc_in: u64, data: []const u8) u64 {
    var crc: u64 = crc_in;
    for (data) |b| {
        const idx: u8 = @truncate(crc ^ b);
        crc = crc64_table[idx] ^ (crc >> 8);
    }
    return crc;
}

fn crc64(data: []const u8) u64 {
    return crc64Cont(0, data);
}

// ============================================================================
// Page checksums
// ============================================================================
//
// Every page write stamps a crc64 over the whole page with the checksum field
// (bytes [16..24]) treated as zero. Reads recompute and compare; a mismatch is
// a boundary error (error.PageCorrupt), never a panic and never garbage.

/// Compute the page checksum without mutating `buf`: crc64 over the page bytes
/// with the 8-byte checksum field logically zeroed.
fn pageChecksum(buf: []const u8, page_size: usize) u64 {
    assert(buf.len >= page_size);
    const zeros = [_]u8{0} ** 8;
    var crc = crc64Cont(0, buf[0..page_checksum_off]);
    crc = crc64Cont(crc, &zeros);
    crc = crc64Cont(crc, buf[page_checksum_off + 8 .. page_size]);
    return crc;
}

/// Stamp the checksum into a mutable page buffer, in place, before writing.
fn setPageChecksum(buf: []u8, page_size: usize) void {
    assert(buf.len >= page_size);
    @memset(buf[page_checksum_off..][0..8], 0);
    const crc = crc64(buf[0..page_size]);
    std.mem.writeInt(u64, buf[page_checksum_off..][0..8], crc, .little);
}

/// Verify a page's stored checksum against a recomputation.
fn pageChecksumValid(buf: []const u8, page_size: usize) bool {
    if (buf.len < page_size) return false;
    const stored = std.mem.readInt(u64, buf[page_checksum_off..][0..8], .little);
    return stored == pageChecksum(buf, page_size);
}

// ============================================================================
// Meta Page
// ============================================================================

const Meta = struct {
    page_size: u32,
    page_count: u64,
    root: u64,
    freelist: u64,
    tx_id: u64,
    vlog_size: u64,
};

fn encodeMetaInto(buf: []u8, m: *const Meta) void {
    assert(buf.len >= meta_size);
    @memcpy(buf[0..4], meta_magic);
    std.mem.writeInt(u32, buf[4..8], meta_version, .little);
    std.mem.writeInt(u32, buf[8..12], m.page_size, .little);
    std.mem.writeInt(u32, buf[12..16], 0, .little);
    std.mem.writeInt(u64, buf[16..24], m.page_count, .little);
    std.mem.writeInt(u64, buf[24..32], m.root, .little);
    std.mem.writeInt(u64, buf[32..40], m.freelist, .little);
    std.mem.writeInt(u64, buf[40..48], m.tx_id, .little);
    std.mem.writeInt(u64, buf[48..56], m.vlog_size, .little);
    const checksum = crc64(buf[0..56]);
    std.mem.writeInt(u64, buf[56..64], checksum, .little);
}

fn decodeMeta(buf: []const u8) ?Meta {
    if (buf.len < meta_size) return null;
    if (!std.mem.eql(u8, buf[0..4], meta_magic)) return null;
    if (std.mem.readInt(u32, buf[4..8], .little) != meta_version) return null;
    const stored = std.mem.readInt(u64, buf[56..64], .little);
    const computed = crc64(buf[0..56]);
    if (stored != computed) return null;
    return Meta{
        .page_size = std.mem.readInt(u32, buf[8..12], .little),
        .page_count = std.mem.readInt(u64, buf[16..24], .little),
        .root = std.mem.readInt(u64, buf[24..32], .little),
        .freelist = std.mem.readInt(u64, buf[32..40], .little),
        .tx_id = std.mem.readInt(u64, buf[40..48], .little),
        .vlog_size = std.mem.readInt(u64, buf[48..56], .little),
    };
}

// ============================================================================
// Leaf Cell Encoding
// ============================================================================

pub const LeafCell = struct {
    key: []const u8,
    value: []const u8 = &.{},
    is_vlog: bool = false,
    vlog_off: u64 = 0,
    vlog_len: u32 = 0,
};

fn leafCellSize(key_len: usize, val_len: usize, is_vlog: bool) usize {
    return 2 + 2 + key_len + if (is_vlog) vlog_ptr_size else val_len;
}

fn encodeLeafCell(dst: []u8, cell: LeafCell) usize {
    std.mem.writeInt(u16, dst[0..2], @intCast(cell.key.len), .little);
    const off: usize = 4 + cell.key.len;
    if (cell.is_vlog) {
        std.mem.writeInt(u16, dst[2..4], val_len_vlog, .little);
        @memcpy(dst[4..][0..cell.key.len], cell.key);
        std.mem.writeInt(u64, dst[off..][0..8], cell.vlog_off, .little);
        std.mem.writeInt(u32, dst[off + 8..][0..4], cell.vlog_len, .little);
        return off + vlog_ptr_size;
    }
    std.mem.writeInt(u16, dst[2..4], @intCast(cell.value.len), .little);
    @memcpy(dst[4..][0..cell.key.len], cell.key);
    if (cell.value.len > 0) @memcpy(dst[off..][0..cell.value.len], cell.value);
    return off + cell.value.len;
}

fn decodeLeafCell(src: []const u8) struct { cell: LeafCell, bytes: usize } {
    // TigerStyle: assert minimum header present
    assert(src.len >= 4);
    const key_len: usize = std.mem.readInt(u16, src[0..2], .little);
    const val_len_raw = std.mem.readInt(u16, src[2..4], .little);
    assert(src.len >= 4 + key_len);
    const key = src[4..][0..key_len];
    const off = 4 + key_len;

    if (val_len_raw == val_len_vlog) {
        assert(src.len >= off + vlog_ptr_size);
        return .{
            .cell = .{
                .key = key,
                .is_vlog = true,
                .vlog_off = std.mem.readInt(u64, src[off..][0..8], .little),
                .vlog_len = std.mem.readInt(u32, src[off + 8..][0..4], .little),
            },
            .bytes = off + vlog_ptr_size,
        };
    }
    const vl: usize = val_len_raw;
    assert(src.len >= off + vl);
    return .{
        .cell = .{ .key = key, .value = src[off..][0..vl] },
        .bytes = off + vl,
    };
}

// ============================================================================
// Internal Cell Encoding
// ============================================================================

const InternalCell = struct {
    child: u64,
    key: ?[]const u8,
};

fn internalCellSize(key_len: usize) usize {
    return 8 + 2 + key_len;
}

fn encodeInternalCell(dst: []u8, child: u64, key: ?[]const u8) usize {
    std.mem.writeInt(u64, dst[0..8], child, .little);
    const k = key orelse &[_]u8{};
    std.mem.writeInt(u16, dst[8..10], @intCast(k.len), .little);
    if (k.len > 0) @memcpy(dst[10..][0..k.len], k);
    return 10 + k.len;
}

fn decodeInternalCell(src: []const u8) struct { cell: InternalCell, bytes: usize } {
    assert(src.len >= 10);
    const child = std.mem.readInt(u64, src[0..8], .little);
    const key_len: usize = std.mem.readInt(u16, src[8..10], .little);
    assert(src.len >= 10 + key_len);
    return .{
        .cell = .{
            .child = child,
            .key = if (key_len > 0) src[10..][0..key_len] else null,
        },
        .bytes = 10 + key_len,
    };
}

// ============================================================================
// Page Encoding
// ============================================================================

fn encodePageInto(dst: []u8, page_size: usize, flags: u16, count: u16, next: u64, cell_data: []const u8, slots: []const u16) void {
    const slot_bytes = @as(usize, count) * 2;
    // TigerStyle: verify page fits
    assert(cell_data.len + slot_bytes <= page_size - page_header_size);
    assert(dst.len >= page_size);

    std.mem.writeInt(u16, dst[0..2], flags, .little);
    std.mem.writeInt(u16, dst[2..4], count, .little);
    std.mem.writeInt(u32, dst[4..8], @intCast(cell_data.len), .little); // cell_data_used for O(1) append
    std.mem.writeInt(u64, dst[8..16], next, .little);

    if (cell_data.len > 0) @memcpy(dst[page_header_size..][0..cell_data.len], cell_data);
    const gap_start = page_header_size + cell_data.len;
    const slot_start = page_size - slot_bytes;
    if (slot_start > gap_start) @memset(dst[gap_start..slot_start], 0);

    for (slots, 0..) |slot, i| {
        std.mem.writeInt(u16, dst[slot_start + i * 2 ..][0..2], slot, .little);
    }
}

/// Decoded page used on write path. Owns its cell_data and slots.
const Page = struct {
    id: u64,
    flags: u16,
    count: u16,
    next: u64,
    cell_data: []u8,
    slots: []u16,
    allocator: Allocator,

    fn isLeaf(self: *const Page) bool {
        return self.flags == page_type_leaf;
    }

    fn isInternal(self: *const Page) bool {
        return self.flags == page_type_internal;
    }

    fn deinit(self: *Page) void {
        if (self.cell_data.len > 0) self.allocator.free(self.cell_data);
        if (self.slots.len > 0) self.allocator.free(self.slots);
    }
};

fn decodePage(allocator: Allocator, id: u64, buf: []const u8, page_size: usize) !Page {
    assert(buf.len >= page_header_size);
    // TigerStyle: a corrupt page from disk is a boundary → error, not garbage.
    if (!pageChecksumValid(buf, page_size)) return error.PageCorrupt;
    const count: usize = std.mem.readInt(u16, buf[2..4], .little);
    const slot_bytes = count * 2;
    const slot_start = page_size - slot_bytes;

    // TigerStyle: cell region must not overlap slot directory
    assert(slot_start >= page_header_size);

    const cell_len = slot_start - page_header_size;
    const cell_data = try allocator.alloc(u8, cell_len);
    @memcpy(cell_data, buf[page_header_size..slot_start]);

    const slots = try allocator.alloc(u16, count);
    for (0..count) |i| {
        slots[i] = std.mem.readInt(u16, buf[slot_start + i * 2 ..][0..2], .little);
    }

    return Page{
        .id = id,
        .flags = std.mem.readInt(u16, buf[0..2], .little),
        .count = @intCast(count),
        .next = std.mem.readInt(u64, buf[8..16], .little),
        .cell_data = cell_data,
        .slots = slots,
        .allocator = allocator,
    };
}

// ============================================================================
// Value Log
// ============================================================================

const ValueLog = struct {
    file: std.fs.File,
    path: []const u8,
    size: i64,
    allocator: Allocator,

    fn open(allocator: Allocator, path: []const u8) !ValueLog {
        const file = std.fs.cwd().createFile(path, .{
            .read = true,
            .truncate = false,
        }) catch |err| {
            return err;
        };
        errdefer file.close();

        const stat = try file.stat();
        var vl = ValueLog{
            .file = file,
            .path = try allocator.dupe(u8, path),
            .size = @intCast(stat.size),
            .allocator = allocator,
        };

        if (vl.size == 0) {
            var hdr: [vlog_header_size]u8 = undefined;
            @memcpy(hdr[0..4], vlog_magic);
            std.mem.writeInt(u32, hdr[4..8], vlog_version, .little);
            @memset(hdr[8..16], 0);
            try pwriteAll(vl.file, &hdr, 0);
            vl.size = vlog_header_size;
        } else {
            var hdr: [vlog_header_size]u8 = undefined;
            try preadAll(vl.file, &hdr, 0);
            // TigerStyle: validate magic and version
            assert(std.mem.eql(u8, hdr[0..4], vlog_magic));
            assert(std.mem.readInt(u32, hdr[4..8], .little) == vlog_version);
        }

        return vl;
    }

    fn append(self: *ValueLog, data: []const u8) struct { offset: u64, length: u32 } {
        // TigerStyle: enforce limits
        assert(data.len > 0);
        assert(data.len <= max_vlog_entry);

        const entry_size = 4 + data.len;
        var entry_buf: [4 + max_vlog_entry]u8 = undefined;
        std.mem.writeInt(u32, entry_buf[0..4], @intCast(data.len), .little);
        @memcpy(entry_buf[4..][0..data.len], data);

        const write_offset: u64 = @intCast(self.size);
        pwriteAll(self.file, entry_buf[0..entry_size], write_offset) catch
            @panic("talon: vlog append failed");
        self.size += @intCast(entry_size);

        return .{ .offset = write_offset, .length = @intCast(data.len) };
    }

    fn read(self: *const ValueLog, allocator: Allocator, offset: u64, length: u32) []u8 {
        // TigerStyle: bounds check
        assert(@as(i64, @intCast(offset + 4 + length)) <= self.size);

        const entry_size = 4 + @as(usize, length);
        const buf = allocator.alloc(u8, entry_size) catch @panic("talon: vlog read alloc failed");
        preadAll(self.file, buf, offset) catch @panic("talon: vlog read failed");

        const stored_len = std.mem.readInt(u32, buf[0..4], .little);
        // TigerStyle: validate stored length matches expected
        assert(stored_len == length);

        // Return just the data portion. Caller owns the full buffer, data aliases it.
        // We shift the data to the start to return a clean slice and free the header.
        std.mem.copyForwards(u8, buf[0..length], buf[4..][0..length]);
        const result = allocator.realloc(buf, length) catch buf[0..length];
        return result;
    }

    /// Zero-alloc read: copies value into caller-provided buffer.
    fn readInto(self: *const ValueLog, buf: []u8, offset: u64, length: u32) []const u8 {
        assert(buf.len >= length);
        assert(@as(i64, @intCast(offset + 4 + length)) <= self.size);

        // Read 4-byte length header to verify
        var hdr: [4]u8 = undefined;
        preadAll(self.file, &hdr, offset) catch @panic("talon: vlog readInto failed");
        const stored_len = std.mem.readInt(u32, hdr[0..4], .little);
        assert(stored_len == length);

        // Read data directly into caller's buffer
        preadAll(self.file, buf[0..length], offset + 4) catch @panic("talon: vlog readInto failed");
        return buf[0..length];
    }

    fn copyTo(self: *ValueLog, dst_path: []const u8) !void {
        try self.file.sync();

        const src = try std.fs.cwd().openFile(self.path, .{});
        defer src.close();

        const tmp_path = try std.fmt.allocPrint(self.allocator, "{s}.tmp", .{dst_path});
        defer self.allocator.free(tmp_path);

        const out = try std.fs.cwd().createFile(tmp_path, .{ .read = true });
        errdefer {
            out.close();
            std.fs.cwd().deleteFile(tmp_path) catch {};
        }

        try copyFileN(out, src, @intCast(self.size));
        out.close();
        try std.fs.cwd().rename(tmp_path, dst_path);
    }

    fn restoreFrom(self: *ValueLog, src_path: []const u8) !void {
        self.file.close();

        const src = try std.fs.cwd().openFile(src_path, .{});
        const src_stat = try src.stat();
        const src_size: i64 = @intCast(src_stat.size);

        const tmp_path = try std.fmt.allocPrint(self.allocator, "{s}.tmp", .{self.path});
        defer self.allocator.free(tmp_path);

        const out = try std.fs.cwd().createFile(tmp_path, .{ .read = true });
        try copyFileN(out, src, @intCast(src_size));
        out.close();
        src.close();

        try std.fs.cwd().rename(tmp_path, self.path);

        self.file = try std.fs.cwd().openFile(self.path, .{ .mode = .read_write });
        self.size = src_size;
    }

    fn close(self: *ValueLog) void {
        self.file.close();
        self.allocator.free(self.path);
    }
};

// ============================================================================
// DB File (page I/O + mmap)
// ============================================================================

const DbFile = struct {
    file: std.fs.File,
    path: []const u8,
    page_size: usize,
    grow_bytes: u64,
    file_size: i64,
    meta: Meta,
    mmap_data: ?[]align(std.heap.page_size_min) u8 = null,
    meta_write_buf: []u8, // Pre-allocated, reused every commit (TigerStyle)
    allocator: Allocator,

    fn open(allocator: Allocator, path: []const u8, page_size: usize, grow_bytes: u64) !DbFile {
        const file = try std.fs.cwd().createFile(path, .{
            .read = true,
            .truncate = false,
        });
        errdefer file.close();

        const stat = try file.stat();
        const meta_buf = try allocator.alloc(u8, page_size);
        var df = DbFile{
            .file = file,
            .path = try allocator.dupe(u8, path),
            .page_size = page_size,
            .grow_bytes = grow_bytes,
            .file_size = @intCast(stat.size),
            .meta = undefined,
            .meta_write_buf = meta_buf,
            .allocator = allocator,
        };

        // Recovery: a genuinely empty file is a fresh DB; any non-empty file must
        // yield a valid, root-verifiable meta or we refuse to touch it. We NEVER
        // re-initialize (wipe) an existing-but-unreadable file — that would be
        // silent data loss. Corruption is a boundary error, not a reset.
        if (df.file_size == 0) {
            try df.initNew();
        } else {
            df.meta = recoverMeta(&df) catch |err| {
                allocator.free(df.path);
                allocator.free(df.meta_write_buf);
                return err;
            };
        }

        df.mmapFile() catch {}; // mmap is optional, fallback to pread
        return df;
    }

    fn initNew(self: *DbFile) !void {
        const ps = self.page_size;
        const min_size: i64 = @intCast(ps * 3);
        if (self.file_size < min_size) {
            try self.grow(min_size);
        }

        // Write empty root leaf at page 2 (checksummed via writePage).
        const page_buf = try self.allocator.alloc(u8, ps);
        defer self.allocator.free(page_buf);
        @memset(page_buf, 0);
        const empty_slots = [_]u16{};
        encodePageInto(page_buf, ps, page_type_leaf, 0, 0, &.{}, &empty_slots);
        self.writePage(2, page_buf);

        // Write initial meta to both pages
        const m = Meta{
            .page_size = @intCast(ps),
            .page_count = 3,
            .root = 2,
            .freelist = invalid_page_id,
            .tx_id = 1,
            .vlog_size = 0,
        };
        self.meta = m;
        const meta_buf = try self.allocator.alloc(u8, ps);
        defer self.allocator.free(meta_buf);
        @memset(meta_buf, 0);
        encodeMetaInto(meta_buf, &m);
        try pwriteAll(self.file, meta_buf, 0);
        try pwriteAll(self.file, meta_buf, @intCast(ps));
    }

    fn mmapFile(self: *DbFile) !void {
        if (self.file_size <= 0) return;
        const len: usize = @intCast(self.file_size);
        const ptr = try std.posix.mmap(
            null,
            len,
            @as(u32, std.posix.PROT.READ),
            .{ .TYPE = .SHARED },
            self.file.handle,
            0,
        );
        self.mmap_data = ptr;
    }

    fn munmapFile(self: *DbFile) void {
        if (self.mmap_data) |data| {
            std.posix.munmap(data);
            self.mmap_data = null;
        }
    }

    fn remapFile(self: *DbFile) void {
        self.munmapFile();
        self.mmapFile() catch {};
    }

    /// Zero-alloc page read via mmap. Returns null if mmap unavailable.
    fn readPageRaw(self: *const DbFile, id: u64) ?[]const u8 {
        const data = self.mmap_data orelse return null;
        const offset = id * self.page_size;
        const end = offset + self.page_size;
        if (end > data.len) return null;
        return data[offset..end];
    }

    /// Allocating page read (copies from mmap or pread).
    fn readPage(self: *const DbFile, allocator: Allocator, id: u64) ![]u8 {
        const buf = try allocator.alloc(u8, self.page_size);
        if (self.mmap_data) |data| {
            const offset = id * self.page_size;
            const end = offset + self.page_size;
            if (end <= data.len) {
                @memcpy(buf, data[offset..end]);
                return buf;
            }
        }
        const offset: u64 = id * @as(u64, @intCast(self.page_size));
        preadAll(self.file, buf, offset) catch {
            allocator.free(buf);
            return error.ReadFailed;
        };
        return buf;
    }

    /// Write a full page, stamping its checksum in place first. `buf` must be a
    /// mutable, page-sized scratch buffer owned by the caller (the checksum field
    /// is overwritten). This is the single chokepoint for page writes, so every
    /// page reaching disk is checksummed.
    fn writePage(self: *DbFile, id: u64, buf: []u8) void {
        assert(buf.len >= self.page_size);
        setPageChecksum(buf, self.page_size);
        const offset: u64 = id * @as(u64, @intCast(self.page_size));
        const needed: i64 = @intCast(offset + self.page_size);
        if (needed > self.file_size) {
            self.grow(needed) catch @panic("talon: file grow failed");
        }
        pwriteAll(self.file, buf[0..self.page_size], offset) catch @panic("talon: page write failed");
    }

    fn writeMetaPage(self: *DbFile, slot: usize, m: *const Meta) void {
        assert(slot <= 1);
        // TigerStyle: only write 64 bytes (meta_size), not the full page.
        // Pre-allocated buffer, zero allocation per commit.
        @memset(self.meta_write_buf[0..meta_size], 0);
        encodeMetaInto(self.meta_write_buf, m);
        const offset: u64 = @intCast(slot * self.page_size);
        pwriteAll(self.file, self.meta_write_buf[0..meta_size], offset) catch @panic("talon: meta write failed");
    }


    fn allocPage(self: *DbFile) u64 {
        const id = self.meta.page_count;
        self.meta.page_count += 1;
        const needed: i64 = @intCast(self.meta.page_count * self.page_size);
        if (needed > self.file_size) {
            self.grow(needed) catch {
                // TigerStyle: allocation failure is fatal
                @panic("talon: file grow for alloc failed");
            };
        }
        return id;
    }

    fn grow(self: *DbFile, min_size: i64) !void {
        var new_size = self.file_size;
        if (new_size < min_size) {
            const deficit: u64 = @intCast(min_size - new_size);
            const gb: u64 = self.grow_bytes;
            const chunks = (deficit + gb - 1) / gb;
            new_size += @intCast(chunks * gb);
        }
        try self.file.setEndPos(@intCast(new_size));
        self.file_size = new_size;
        if (self.mmap_data != null) self.remapFile();
    }

    fn copyTo(self: *DbFile, dst_path: []const u8) !void {
        try self.file.sync();
        const src = try std.fs.cwd().openFile(self.path, .{});
        defer src.close();

        const tmp_path = try std.fmt.allocPrint(self.allocator, "{s}.tmp", .{dst_path});
        defer self.allocator.free(tmp_path);

        const out = try std.fs.cwd().createFile(tmp_path, .{ .read = true });
        errdefer {
            out.close();
            std.fs.cwd().deleteFile(tmp_path) catch {};
        }

        const active_size: u64 = self.meta.page_count * @as(u64, @intCast(self.page_size));
        try copyFileN(out, src, active_size);
        out.close();
        try std.fs.cwd().rename(tmp_path, dst_path);
    }

    fn restoreFrom(self: *DbFile, src_path: []const u8) !void {
        self.munmapFile();
        self.file.close();

        const src = try std.fs.cwd().openFile(src_path, .{});
        const src_stat = try src.stat();
        const src_size: u64 = src_stat.size;

        const tmp_path = try std.fmt.allocPrint(self.allocator, "{s}.tmp", .{self.path});
        defer self.allocator.free(tmp_path);

        const out = try std.fs.cwd().createFile(tmp_path, .{ .read = true });
        try copyFileN(out, src, src_size);
        out.close();
        src.close();

        try std.fs.cwd().rename(tmp_path, self.path);

        self.file = try std.fs.cwd().openFile(self.path, .{ .mode = .read_write });
        const stat = try self.file.stat();
        self.file_size = @intCast(stat.size);

        if (readMetaPages(self)) |m| {
            self.meta = m;
        } else {
            @panic("talon: restored file has no valid meta page");
        }
        self.mmapFile() catch {};
    }

    fn close(self: *DbFile) void {
        self.munmapFile();
        self.file.close();
        self.allocator.free(self.meta_write_buf);
        self.allocator.free(self.path);
    }
};

/// Decode a single meta slot (0 or 1). Returns null if absent/corrupt.
fn readMetaSlot(df: *const DbFile, slot: usize) ?Meta {
    assert(slot <= 1);
    var buf: [meta_size]u8 = undefined;
    const offset: u64 = @intCast(slot * df.page_size);
    preadAll(df.file, &buf, offset) catch return null;
    return decodeMeta(&buf);
}

/// Verify that the meta's root page exists in the file and passes its checksum.
fn rootPageValid(df: *const DbFile, m: Meta) bool {
    const ps = df.page_size;
    // Pages 0 and 1 are the meta slots; a real root lives at page >= 2.
    if (m.root < 2) return false;
    const end: u64 = (m.root + 1) * @as(u64, @intCast(ps));
    if (@as(i64, @intCast(end)) > df.file_size) return false;
    const buf = df.allocator.alloc(u8, ps) catch return false;
    defer df.allocator.free(buf);
    const offset: u64 = m.root * @as(u64, @intCast(ps));
    preadAll(df.file, buf, offset) catch return false;
    return pageChecksumValid(buf, ps);
}

/// Recover the committed meta for an existing (non-empty) file. Picks the higher
/// tx_id whose root page passes its checksum; if the newest root is torn, falls
/// back to the previous committed snapshot (whose pages copy-on-write left
/// intact). Returns error.Corrupt rather than ever re-initializing the file.
fn recoverMeta(df: *const DbFile) !Meta {
    if (df.file_size < @as(i64, @intCast(df.page_size * 2))) return error.Corrupt;

    const m0 = readMetaSlot(df, 0);
    const m1 = readMetaSlot(df, 1);

    var best: ?Meta = null;
    var other: ?Meta = null;
    if (m0) |a| {
        if (m1) |b| {
            if (b.tx_id > a.tx_id) {
                best = b;
                other = a;
            } else {
                best = a;
                other = b;
            }
        } else {
            best = a;
        }
    } else if (m1) |b| {
        best = b;
    }

    if (best) |bm| {
        if (rootPageValid(df, bm)) return bm;
        // Newest meta's root is unreadable — fall back to the previous snapshot.
        if (other) |om| {
            if (rootPageValid(df, om)) return om;
        }
    }
    return error.Corrupt;
}

fn readMetaPages(df: *const DbFile) ?Meta {
    var buf0: [4096]u8 = undefined;
    var buf1: [4096]u8 = undefined;
    const ps = df.page_size;
    // Use stack buffers for small pages, heap for large
    if (ps <= 4096) {
        preadAll(df.file, buf0[0..ps], 0) catch return null;
        preadAll(df.file, buf1[0..ps], @intCast(ps)) catch return null;
        const m0 = decodeMeta(buf0[0..ps]);
        const m1 = decodeMeta(buf1[0..ps]);
        if (m0 == null and m1 == null) return null;
        if (m0 == null) return m1;
        if (m1 == null) return m0;
        return if (m1.?.tx_id > m0.?.tx_id) m1 else m0;
    }
    // Large page size: use allocator
    const b0 = df.allocator.alloc(u8, ps) catch return null;
    defer df.allocator.free(b0);
    const b1 = df.allocator.alloc(u8, ps) catch return null;
    defer df.allocator.free(b1);
    preadAll(df.file, b0, 0) catch return null;
    preadAll(df.file, b1, @intCast(ps)) catch return null;
    const m0 = decodeMeta(b0);
    const m1 = decodeMeta(b1);
    if (m0 == null and m1 == null) return null;
    if (m0 == null) return m1;
    if (m1 == null) return m0;
    return if (m1.?.tx_id > m0.?.tx_id) m1 else m0;
}

// ============================================================================
// B+ Tree
// ============================================================================

const BTree = struct {
    file: *DbFile,
    page_size: usize,
    root: u64,
    encode_buf: ?[]u8 = null,
    allocator: Allocator,
    /// page_count at the start of the current commit's tree work. Any page with
    /// id >= this was allocated this txn and may be written in place; a page
    /// below this belongs to the committed snapshot and must be copied on write.
    txn_start_page_count: u64 = 0,

    fn init(file: *DbFile, page_size: usize, allocator: Allocator) BTree {
        assert(file.meta.root != 0);
        return .{
            .file = file,
            .page_size = page_size,
            .root = file.meta.root,
            .allocator = allocator,
        };
    }

    /// Begin a commit's tree work: snapshot the page-count boundary that divides
    /// committed pages (copy-on-write) from this-txn pages (mutable in place).
    fn beginTxn(self: *BTree) void {
        self.txn_start_page_count = self.file.meta.page_count;
        self.root = self.file.meta.root;
    }

    /// True if `id` was allocated during the current txn (safe to write in place).
    fn isThisTxn(self: *const BTree, id: u64) bool {
        return id >= self.txn_start_page_count;
    }

    /// Return the physical id to write a modified page to. A committed page is
    /// cloned to a fresh append-only page (leaving the original intact for the
    /// previous snapshot); a this-txn page is written in place.
    fn cowTarget(self: *BTree, old_id: u64) u64 {
        if (self.isThisTxn(old_id)) return old_id;
        return self.file.allocPage();
    }

    fn deinit(self: *BTree) void {
        if (self.encode_buf) |buf| self.allocator.free(buf);
    }

    // --- Zero-alloc get via mmap ---

    fn get(self: *const BTree, key: []const u8, vl: *const ValueLog, alloc: Allocator) !?[]u8 {
        var pgid = self.root;
        var depth: usize = 0;
        while (true) {
            // TigerStyle: bound the descent; a cycle/over-deep tree is corruption.
            if (depth > max_tree_depth) return error.PageCorrupt;
            depth += 1;
            const raw = self.file.readPageRaw(pgid) orelse
                return self.getSlow(key, vl, pgid, alloc);
            if (!pageChecksumValid(raw, self.page_size)) return error.PageCorrupt;

            const flags = std.mem.readInt(u16, raw[0..2], .little);
            const count: usize = std.mem.readInt(u16, raw[2..4], .little);
            const cell_data = raw[page_header_size..];

            if (flags == page_type_internal) {
                pgid = searchInternalRaw(cell_data, count, key, self.page_size);
                continue;
            }
            // TigerStyle: must be leaf
            assert(flags == page_type_leaf);
            return searchLeafRaw(cell_data, count, key, vl, alloc, self.page_size);
        }
    }

    fn getSlow(self: *const BTree, key: []const u8, vl: *const ValueLog, start_pgid: u64, alloc: Allocator) !?[]u8 {
        var pgid = start_pgid;
        var depth: usize = 0;
        while (true) {
            if (depth > max_tree_depth) return error.PageCorrupt;
            depth += 1;
            const buf = self.file.readPage(alloc, pgid) catch return error.PageCorrupt;
            defer alloc.free(buf);
            if (!pageChecksumValid(buf, self.page_size)) return error.PageCorrupt;
            const flags = std.mem.readInt(u16, buf[0..2], .little);
            const count: usize = std.mem.readInt(u16, buf[2..4], .little);
            const cell_data = buf[page_header_size..];

            if (flags == page_type_internal) {
                pgid = searchInternalRaw(cell_data, count, key, self.page_size);
                continue;
            }
            return searchLeafRaw(cell_data, count, key, vl, alloc, self.page_size);
        }
    }

    /// Zero-alloc get: copies value into caller's fixed buffer. No heap allocation.
    /// Returns a subslice of `out` containing the value, or null if not found.
    /// Falls back to null if mmap is unavailable (use get() with allocator instead).
    fn getInto(self: *const BTree, key: []const u8, vl: *const ValueLog, out: []u8) !?[]const u8 {
        var pgid = self.root;
        var depth: usize = 0;
        while (true) {
            if (depth > max_tree_depth) return error.PageCorrupt;
            depth += 1;
            const raw = self.file.readPageRaw(pgid) orelse return null;
            if (!pageChecksumValid(raw, self.page_size)) return error.PageCorrupt;

            const flags = std.mem.readInt(u16, raw[0..2], .little);
            const count: usize = std.mem.readInt(u16, raw[2..4], .little);
            const cell_data = raw[page_header_size..];

            if (flags == page_type_internal) {
                pgid = searchInternalRaw(cell_data, count, key, self.page_size);
                continue;
            }
            assert(flags == page_type_leaf);
            return searchLeafRawInto(cell_data, count, key, vl, out, self.page_size);
        }
    }

    // --- Insert ---

    fn insert(self: *BTree, key: []const u8, value: []const u8, is_vlog: bool, vlog_off: u64, vlog_len: u32, arena: Allocator) void {
        assert(key.len > 0);
        assert(key.len <= max_key_size);

        var raw_path: [max_tree_depth]RawPathEntry = undefined;
        var depth: usize = 0;
        var pgid = self.root;
        var used_mmap = true;

        // Walk tree via mmap, recording page IDs
        while (true) {
            const raw = self.file.readPageRaw(pgid) orelse {
                used_mmap = false;
                break;
            };
            const flags = std.mem.readInt(u16, raw[0..2], .little);
            const count: usize = std.mem.readInt(u16, raw[2..4], .little);
            const cell_data = raw[page_header_size..];

            if (flags == page_type_leaf) {
                raw_path[depth] = .{ .id = pgid, .index = 0 };
                depth += 1;
                break;
            }
            const result = searchInternalRawIdx(cell_data, count, key, self.page_size);
            raw_path[depth] = .{ .id = pgid, .index = result.index };
            depth += 1;
            pgid = result.child;
        }

        if (!used_mmap) {
            self.insertSlow(key, value, is_vlog, vlog_off, vlog_len, arena, raw_path[0..depth], depth, pgid);
            return;
        }
        assert(depth > 0 and depth <= max_tree_depth);

        var ids: [max_tree_depth]u64 = undefined;
        var idxs: [max_tree_depth]usize = undefined;
        for (0..depth) |i| {
            ids[i] = raw_path[i].id;
            idxs[i] = raw_path[i].index;
        }
        const leaf_id = ids[depth - 1];

        // Fast path: a new key that fits in a this-txn leaf can be written in
        // place with no decode/encode. A committed leaf must be copied on write,
        // so it falls through to the path-copying commit below.
        if (self.isThisTxn(leaf_id)) {
            if (self.tryInsertRaw(leaf_id, key, value, is_vlog, vlog_off, vlog_len)) return;
        }

        // Full decode/encode path (updates, committed-leaf COW, splits).
        var leaf = self.readPageDecoded(arena, leaf_id);
        self.insertIntoLeaf(arena, &leaf, key, value, is_vlog, vlog_off, vlog_len);
        self.commitCow(arena, ids[0..depth], idxs[0..depth], depth, leaf);
    }

    /// In-place raw insert: operates directly on page bytes, no decode/encode.
    /// Returns true if handled (new key, fits in page). Returns false for
    /// updates (key exists) or splits (page full) — caller falls back.
    fn tryInsertRaw(self: *BTree, pgid: u64, key: []const u8, value: []const u8, is_vlog: bool, vlog_off: u64, vlog_len: u32) bool {
        const ps = self.page_size;
        const raw = self.file.readPageRaw(pgid) orelse return false;

        // Ensure encode buffer exists
        if (self.encode_buf == null) {
            self.encode_buf = self.allocator.alloc(u8, ps) catch return false;
        }
        const buf = self.encode_buf.?;
        @memcpy(buf[0..ps], raw);

        const count: usize = std.mem.readInt(u16, buf[2..4], .little);

        // Read cell_data_used from header (stored in reserved field)
        var cell_used: usize = std.mem.readInt(u32, buf[4..8], .little);
        if (cell_used == 0 and count > 0) {
            // Compute from slot scan (first write after format change)
            cell_used = computeCellDataUsed(buf, count, ps);
        }

        // Binary search slot directory for insertion point
        const old_slot_start = ps - count * 2;
        var lo: usize = 0;
        var hi: usize = count;
        while (lo < hi) {
            const mid = (lo + hi) / 2;
            const o: usize = std.mem.readInt(u16, buf[old_slot_start + mid * 2 ..][0..2], .little);
            const kl: usize = std.mem.readInt(u16, buf[page_header_size + o ..][0..2], .little);
            const k = buf[page_header_size + o + 4 ..][0..kl];
            if (std.mem.order(u8, k, key) == .lt) {
                lo = mid + 1;
            } else {
                hi = mid;
            }
        }

        // If key already exists, fall back to full decode path (handles update)
        if (lo < count) {
            const o: usize = std.mem.readInt(u16, buf[old_slot_start + lo * 2 ..][0..2], .little);
            const kl: usize = std.mem.readInt(u16, buf[page_header_size + o ..][0..2], .little);
            if (kl == key.len and std.mem.eql(u8, buf[page_header_size + o + 4 ..][0..kl], key)) {
                return false;
            }
        }

        // Compute new cell size
        const val_data = if (is_vlog) &[_]u8{} else value;
        const new_cell_size = leafCellSize(key.len, val_data.len, is_vlog);
        const new_count = count + 1;
        const capacity = ps - page_header_size;

        // Check if it fits: cell_data + new_cell + new_slot_directory
        if (cell_used + new_cell_size + new_count * 2 > capacity) {
            return false; // needs split
        }

        // Encode new cell at end of cell data
        const cell_offset = page_header_size + cell_used;
        _ = encodeLeafCell(buf[cell_offset..], .{
            .key = key,
            .value = val_data,
            .is_vlog = is_vlog,
            .vlog_off = vlog_off,
            .vlog_len = vlog_len,
        });

        // Build new slot directory with inserted entry
        const new_slot_start = ps - new_count * 2;
        var slot_tmp: [1024]u16 = undefined;
        assert(new_count <= 1024);

        for (0..lo) |i| {
            slot_tmp[i] = std.mem.readInt(u16, buf[old_slot_start + i * 2 ..][0..2], .little);
        }
        slot_tmp[lo] = @intCast(cell_used); // new cell's offset relative to page_header
        for (lo..count) |i| {
            slot_tmp[i + 1] = std.mem.readInt(u16, buf[old_slot_start + i * 2 ..][0..2], .little);
        }

        // Write new slot directory
        for (0..new_count) |i| {
            std.mem.writeInt(u16, buf[new_slot_start + i * 2 ..][0..2], slot_tmp[i], .little);
        }

        // Zero the gap
        const new_cell_end = cell_offset + new_cell_size;
        if (new_slot_start > new_cell_end) {
            @memset(buf[new_cell_end..new_slot_start], 0);
        }

        // Update header
        std.mem.writeInt(u16, buf[2..4], @intCast(new_count), .little);
        std.mem.writeInt(u32, buf[4..8], @intCast(cell_used + new_cell_size), .little);

        // Write page
        self.file.writePage(pgid, buf);
        return true;
    }

    fn insertSlow(self: *BTree, key: []const u8, value: []const u8, is_vlog: bool, vlog_off: u64, vlog_len: u32, arena: Allocator, partial_path: []const RawPathEntry, partial_depth: usize, start_pgid: u64) void {
        var ids: [max_tree_depth]u64 = undefined;
        var idxs: [max_tree_depth]usize = undefined;
        var depth: usize = 0;
        for (0..partial_depth) |i| {
            ids[depth] = partial_path[i].id;
            idxs[depth] = partial_path[i].index;
            depth += 1;
        }

        var pgid = start_pgid;
        var leaf: Page = undefined;
        while (true) {
            var p = self.readPageDecoded(arena, pgid);
            if (p.isLeaf()) {
                ids[depth] = pgid;
                idxs[depth] = 0;
                depth += 1;
                leaf = p;
                break;
            }
            const cells = parseInternalCells(arena, &p);
            const idx = binarySearchInternal(cells, key);
            ids[depth] = pgid;
            idxs[depth] = idx;
            depth += 1;
            pgid = cells[idx].child;
        }

        self.insertIntoLeaf(arena, &leaf, key, value, is_vlog, vlog_off, vlog_len);
        self.commitCow(arena, ids[0..depth], idxs[0..depth], depth, leaf);
    }

    fn remove(self: *BTree, key: []const u8, arena: Allocator) bool {
        var ids: [max_tree_depth]u64 = undefined;
        var idxs: [max_tree_depth]usize = undefined;
        var depth: usize = 0;
        var pgid = self.root;

        var leaf: Page = undefined;
        while (true) {
            var p = self.readPageDecoded(arena, pgid);
            if (p.isLeaf()) {
                ids[depth] = pgid;
                idxs[depth] = 0;
                depth += 1;
                leaf = p;
                break;
            }
            const cells = parseInternalCells(arena, &p);
            const idx = binarySearchInternal(cells, key);
            ids[depth] = pgid;
            idxs[depth] = idx;
            depth += 1;
            pgid = cells[idx].child;
        }

        const removed = removeFromLeaf(arena, &leaf, key);
        if (removed) {
            self.commitCow(arena, ids[0..depth], idxs[0..depth], depth, leaf);
        }
        return removed;
    }

    fn deleteRange(self: *BTree, start: []const u8, end: []const u8, arena: Allocator) void {
        // Collect keys to delete, then remove them
        var keys = ManagedArrayList([]const u8).init(arena);
        var iter = self.newIterator(start, end);
        if (iter.first()) {
            while (true) {
                const k = arena.dupe(u8, iter.key()) catch @panic("talon: alloc failed");
                keys.append(k) catch @panic("talon: alloc failed");
                if (!iter.next()) break;
            }
        }
        for (keys.items) |k| {
            _ = self.remove(k, arena);
        }
    }

    // --- Bulk Insert ---

    fn bulkInsert(self: *BTree, mutations: []const Mutation, arena: Allocator) void {
        if (mutations.len == 0) return;

        var idx: usize = 0;
        while (idx < mutations.len) {
            // Walk tree for mutations[idx], recording the descent path (page ids
            // + chosen child slots) so commitCow can path-copy up to the root.
            var ids: [max_tree_depth]u64 = undefined;
            var idxs: [max_tree_depth]usize = undefined;
            var depth: usize = 0;
            var pgid = self.root;
            var leaf_upper: ?[]const u8 = null;
            var used_mmap = true;

            while (true) {
                const raw = self.file.readPageRaw(pgid) orelse {
                    used_mmap = false;
                    break;
                };
                const flags = std.mem.readInt(u16, raw[0..2], .little);
                const count: usize = std.mem.readInt(u16, raw[2..4], .little);
                const cell_data = raw[page_header_size..];

                if (flags == page_type_leaf) {
                    ids[depth] = pgid;
                    idxs[depth] = 0;
                    depth += 1;
                    break;
                }
                const result = searchInternalRawIdx(cell_data, count, mutations[idx].key, self.page_size);
                ids[depth] = pgid;
                idxs[depth] = result.index;
                depth += 1;

                // Upper bound from ancestor
                if (rawInternalCellKey(cell_data, count, result.index, self.page_size)) |k| {
                    leaf_upper = k;
                }
                pgid = result.child;
            }

            if (!used_mmap) {
                // Restart the descent through decoded pages (mmap unavailable).
                leaf_upper = null;
                depth = 0;
                pgid = self.root;
                while (true) {
                    var p = self.readPageDecoded(arena, pgid);
                    if (p.isLeaf()) {
                        ids[depth] = pgid;
                        idxs[depth] = 0;
                        depth += 1;
                        break;
                    }
                    const cells_i = parseInternalCells(arena, &p);
                    const pidx = binarySearchInternal(cells_i, mutations[idx].key);
                    if (cells_i[pidx].key) |k| leaf_upper = k;
                    ids[depth] = pgid;
                    idxs[depth] = pidx;
                    depth += 1;
                    pgid = cells_i[pidx].child;
                }
            }

            var leaf = self.readPageDecoded(arena, ids[depth - 1]);
            var cells = parseLeafCells(arena, &leaf);

            // Budget tracking for split safety
            const capacity = self.page_size - page_header_size;
            var used_bytes: usize = 0;
            var max_cell: usize = 0;
            for (cells.items) |c| {
                const s = leafCellSize(c.key.len, c.value.len, c.is_vlog) + 2;
                used_bytes += s;
                if (s > max_cell) max_cell = s;
            }

            var modified = false;
            while (idx < mutations.len) {
                const mk = mutations[idx].key;
                if (leaf_upper) |upper| {
                    if (std.mem.order(u8, mk, upper) != .lt) break;
                }

                const m = &mutations[idx];
                const insert_idx = leafSearchIdx(cells.items, mk);

                if (m.value == null and !m.is_vlog) {
                    // Delete
                    if (insert_idx < cells.items.len and std.mem.eql(u8, cells.items[insert_idx].key, mk)) {
                        const old = cells.items[insert_idx];
                        used_bytes -= leafCellSize(old.key.len, old.value.len, old.is_vlog) + 2;
                        _ = cells.orderedRemove(insert_idx);
                        modified = true;
                    }
                } else {
                    // Insert or update
                    const new_cell = LeafCell{
                        .key = m.key,
                        .value = m.value orelse &.{},
                        .is_vlog = m.is_vlog,
                        .vlog_off = m.vlog_off,
                        .vlog_len = m.vlog_len,
                    };
                    const new_cell_size = leafCellSize(m.key.len, if (m.value) |v| v.len else 0, m.is_vlog) + 2;
                    if (new_cell_size > max_cell) max_cell = new_cell_size;
                    const budget = 2 * capacity -| max_cell;

                    if (insert_idx < cells.items.len and std.mem.eql(u8, cells.items[insert_idx].key, mk)) {
                        // Update
                        const old = cells.items[insert_idx];
                        used_bytes -= leafCellSize(old.key.len, old.value.len, old.is_vlog) + 2;
                        used_bytes += new_cell_size;
                        cells.items[insert_idx] = new_cell;
                        if (used_bytes > budget) {
                            modified = true;
                            idx += 1;
                            break;
                        }
                    } else {
                        // New insert - check budget
                        if (used_bytes + new_cell_size > budget) break;
                        used_bytes += new_cell_size;
                        cells.insert(insert_idx, new_cell) catch @panic("talon: alloc failed");
                    }
                    modified = true;
                }
                idx += 1;
            }

            if (!modified) continue;

            // Encode cells back into the leaf and commit with copy-on-write,
            // path-copying up to the root (and splitting as needed).
            encodeLeafCellsIntoPage(arena, &leaf, cells.items);
            self.commitCow(arena, ids[0..depth], idxs[0..depth], depth, leaf);
        }
    }

    // --- Copy-on-write commit of a modified page up to the root ---

    const SplitResult = struct { sep_key: []const u8, right_id: u64 };
    const CowSplit = struct { left_id: u64, sep_key: []const u8, right_id: u64 };

    /// Commit a decoded, already-modified page into the tree with copy-on-write,
    /// propagating structural changes to the root.
    ///
    /// `ids[0..depth]` are the page ids visited root→leaf; `idxs[i]` is the child
    /// slot chosen in ids[i] to reach ids[i+1]. `node` is the modified page at
    /// level `depth-1` (its id == ids[depth-1]). Committed pages on the path are
    /// cloned (leaving the previous snapshot intact); this-txn pages are updated
    /// in place. On return, self.root reflects any new root.
    fn commitCow(self: *BTree, arena: Allocator, ids: []const u64, idxs: []const usize, depth: usize, node: Page) void {
        assert(depth >= 1 and depth <= max_tree_depth);
        const capacity = self.page_size - page_header_size;

        var cur_page: Page = node;
        var cur_level: usize = depth - 1;

        while (true) {
            const old_id = ids[cur_level];
            var left_id: u64 = undefined;
            var split: ?SplitResult = null;

            if (self.pageUsed(&cur_page) <= capacity) {
                left_id = self.cowWriteNode(&cur_page, old_id);
            } else {
                const r = if (cur_page.isLeaf())
                    self.cowSplitLeaf(arena, &cur_page, old_id)
                else
                    self.cowSplitInternal(arena, &cur_page, old_id);
                left_id = r.left_id;
                split = .{ .sep_key = r.sep_key, .right_id = r.right_id };
            }

            if (cur_level == 0) {
                // Reached the root: grow the tree on split, else adopt the
                // (possibly cloned) root id.
                if (split) |s| {
                    self.newRoot(arena, left_id, s.sep_key, s.right_id);
                } else {
                    self.root = left_id;
                }
                return;
            }

            // If the child neither moved nor split, the parent is unaffected.
            if (left_id == old_id and split == null) return;

            const parent_level = cur_level - 1;
            var parent = self.readPageDecoded(arena, ids[parent_level]);
            self.applyChildUpdate(arena, &parent, idxs[parent_level], left_id, split);
            cur_page = parent;
            cur_level = parent_level;
        }
    }

    /// Write a modified page with copy-on-write; returns the id it was written to
    /// (a clone if the page belonged to the committed snapshot).
    fn cowWriteNode(self: *BTree, p: *Page, old_id: u64) u64 {
        const target = self.cowTarget(old_id);
        p.id = target;
        self.writePageEncoded(p);
        return target;
    }

    /// Apply a child-pointer update (and optional split insertion) to a decoded
    /// internal parent, then re-encode it in memory (not yet written).
    fn applyChildUpdate(self: *BTree, arena: Allocator, parent: *Page, idx: usize, left_id: u64, split: ?SplitResult) void {
        _ = self;
        assert(parent.isInternal());
        const cells = parseInternalCells(arena, parent);
        assert(idx < cells.len);
        if (split) |s| {
            // The child at idx split: repoint it to the left half with the new
            // separator, and insert the right half immediately after, inheriting
            // the child's old upper bound.
            const old_key = cells[idx].key;
            var list = ManagedArrayList(InternalCell).initCapacity(arena, cells.len + 1) catch
                @panic("talon: alloc failed");
            list.appendSlice(cells) catch @panic("talon: alloc failed");
            list.items[idx] = .{ .child = left_id, .key = s.sep_key };
            list.insert(idx + 1, .{ .child = s.right_id, .key = old_key }) catch
                @panic("talon: alloc failed");
            encodeInternalCellsIntoPage(arena, parent, list.items);
        } else {
            cells[idx].child = left_id;
            encodeInternalCellsIntoPage(arena, parent, cells);
        }
    }

    fn cowSplitLeaf(self: *BTree, arena: Allocator, p: *Page, old_id: u64) CowSplit {
        const cells = parseLeafCells(arena, p);
        // TigerStyle: need at least 2 cells to split
        assert(cells.items.len >= 2);

        const capacity = self.page_size - page_header_size;
        var total_bytes: usize = 0;
        for (cells.items) |c| {
            total_bytes += leafCellSize(c.key.len, c.value.len, c.is_vlog) + 2;
        }

        // Find byte-balanced split point
        var left_bytes: usize = 0;
        var mid: usize = 1;
        var best_dist: usize = total_bytes;
        for (0..cells.items.len - 1) |ci| {
            left_bytes += leafCellSize(cells.items[ci].key.len, cells.items[ci].value.len, cells.items[ci].is_vlog) + 2;
            const right_bytes = total_bytes - left_bytes;
            if (left_bytes > capacity or right_bytes > capacity) continue;
            const half = total_bytes / 2;
            const dist = if (left_bytes > half) left_bytes - half else half - left_bytes;
            if (dist < best_dist) {
                best_dist = dist;
                mid = ci + 1;
            }
        }

        const left_cells = cells.items[0..mid];
        const right_cells = cells.items[mid..];

        // Right half is always a fresh append-only page.
        const right_id = self.file.allocPage();
        var right_page = Page{
            .id = right_id,
            .flags = page_type_leaf,
            .count = @intCast(right_cells.len),
            .next = 0,
            .cell_data = &.{},
            .slots = &.{},
            .allocator = arena,
        };
        encodeLeafCellsIntoPage(arena, &right_page, right_cells);
        self.writePageEncoded(&right_page);

        // Left half is written with copy-on-write.
        const left_id = self.cowTarget(old_id);
        p.id = left_id;
        p.count = @intCast(left_cells.len);
        p.next = right_id;
        encodeLeafCellsIntoPage(arena, p, left_cells);
        self.writePageEncoded(p);

        const sep = arena.dupe(u8, right_cells[0].key) catch @panic("talon: alloc failed");
        return .{ .left_id = left_id, .sep_key = sep, .right_id = right_id };
    }

    fn cowSplitInternal(self: *BTree, arena: Allocator, p: *Page, old_id: u64) CowSplit {
        const cells = parseInternalCells(arena, p);
        // TigerStyle: need at least 3 cells
        assert(cells.len >= 3);

        const capacity = self.page_size - page_header_size;
        const rightmost_size = internalCellSize(0) + 2;

        var mid: usize = 1;
        var best_dist: usize = capacity * 2;
        for (1..cells.len - 1) |m| {
            var lb: usize = rightmost_size;
            for (0..m) |ci| {
                lb += internalCellSize(if (cells[ci].key) |k| k.len else 0) + 2;
            }
            var rb: usize = 0;
            for (m + 1..cells.len) |ci| {
                rb += internalCellSize(if (cells[ci].key) |k| k.len else 0) + 2;
            }
            if (lb > capacity or rb > capacity) continue;
            const half = (lb + rb) / 2;
            const dist = if (lb > half) lb - half else half - lb;
            if (dist < best_dist) {
                best_dist = dist;
                mid = m;
            }
        }

        const promoted_key = arena.dupe(u8, cells[mid].key.?) catch @panic("talon: alloc failed");

        // Build left cells: cells[0..mid] + rightmost pointing to cells[mid].child
        const left_count = mid + 1;
        const left_cells = arena.alloc(InternalCell, left_count) catch @panic("talon: alloc failed");
        for (0..mid) |ci| left_cells[ci] = cells[ci];
        left_cells[mid] = .{ .child = cells[mid].child, .key = null };

        const right_cells = cells[mid + 1 ..];

        const right_id = self.file.allocPage();
        var right_page = Page{
            .id = right_id,
            .flags = page_type_internal,
            .count = @intCast(right_cells.len),
            .next = 0,
            .cell_data = &.{},
            .slots = &.{},
            .allocator = arena,
        };
        encodeInternalCellsIntoPage(arena, &right_page, right_cells);
        self.writePageEncoded(&right_page);

        const left_id = self.cowTarget(old_id);
        p.id = left_id;
        p.count = @intCast(left_count);
        encodeInternalCellsIntoPage(arena, p, left_cells);
        self.writePageEncoded(p);

        return .{ .left_id = left_id, .sep_key = promoted_key, .right_id = right_id };
    }

    fn newRoot(self: *BTree, arena: Allocator, left_id: u64, sep_key: []const u8, right_id: u64) void {
        const root_id = self.file.allocPage();
        const cells = [_]InternalCell{
            .{ .child = left_id, .key = sep_key },
            .{ .child = right_id, .key = null },
        };
        var root_page = Page{
            .id = root_id,
            .flags = page_type_internal,
            .count = 2,
            .next = 0,
            .cell_data = &.{},
            .slots = &.{},
            .allocator = arena,
        };
        encodeInternalCellsIntoPage(arena, &root_page, &cells);
        self.writePageEncoded(&root_page);
        self.root = root_id;
    }

    // --- Helpers ---

    fn readPageDecoded(self: *BTree, arena: Allocator, id: u64) Page {
        const buf = self.file.readPage(arena, id) catch @panic("talon: read page failed");
        defer arena.free(buf);
        return decodePage(arena, id, buf, self.page_size) catch @panic("talon: decode page failed");
    }

    fn writePageEncoded(self: *BTree, p: *const Page) void {
        // Reuse encode buffer
        if (self.encode_buf == null) {
            self.encode_buf = self.allocator.alloc(u8, self.page_size) catch @panic("talon: alloc encode buf");
        }
        const buf = self.encode_buf.?;
        // No full-page memset needed: encodePageInto writes header, cell_data,
        // slots, and zeros only the gap between cell_data and slots.
        encodePageInto(buf, self.page_size, p.flags, p.count, p.next, p.cell_data, p.slots);
        self.file.writePage(p.id, buf);
    }

    fn pageUsed(self: *const BTree, p: *const Page) usize {
        _ = self;
        return p.cell_data.len + @as(usize, p.count) * 2;
    }

    fn insertIntoLeaf(self: *BTree, arena: Allocator, p: *Page, key: []const u8, value: []const u8, is_vlog: bool, vlog_off: u64, vlog_len: u32) void {
        _ = self;
        var cells = parseLeafCells(arena, p);
        const idx = leafSearchIdx(cells.items, key);
        const new_cell = LeafCell{
            .key = key,
            .value = value,
            .is_vlog = is_vlog,
            .vlog_off = vlog_off,
            .vlog_len = vlog_len,
        };

        if (idx < cells.items.len and std.mem.eql(u8, cells.items[idx].key, key)) {
            cells.items[idx] = new_cell;
        } else {
            cells.insert(idx, new_cell) catch @panic("talon: alloc failed");
            p.count += 1;
        }
        encodeLeafCellsIntoPage(arena, p, cells.items);
    }

    // --- Tree Iterator ---

    fn newIterator(self: *const BTree, lower: ?[]const u8, upper: ?[]const u8) TreeIterator {
        return TreeIterator{
            .tree = self,
            .lower = lower,
            .upper = upper,
        };
    }
};

const RawPathEntry = struct { id: u64, index: usize };

// ============================================================================
// Raw page search (zero-alloc)
// ============================================================================

fn searchInternalRaw(cell_data: []const u8, count: usize, key: []const u8, page_size: usize) u64 {
    const result = searchInternalRawIdx(cell_data, count, key, page_size);
    return result.child;
}

fn searchInternalRawIdx(cell_data: []const u8, count: usize, key: []const u8, page_size: usize) struct { index: usize, child: u64 } {
    _ = page_size;
    const slot_base = cell_data.len - count * 2;

    var lo: usize = 0;
    var hi: usize = if (count > 0) count - 1 else 0;
    while (lo < hi) {
        const mid_idx = (lo + hi) / 2;
        const o: usize = std.mem.readInt(u16, cell_data[slot_base + mid_idx * 2 ..][0..2], .little);
        const kl: usize = std.mem.readInt(u16, cell_data[o + 8 ..][0..2], .little);
        if (kl == 0) {
            hi = mid_idx;
            continue;
        }
        const k = cell_data[o + 10 ..][0..kl];
        if (std.mem.order(u8, key, k) == .lt) {
            hi = mid_idx;
        } else {
            lo = mid_idx + 1;
        }
    }

    const o: usize = std.mem.readInt(u16, cell_data[slot_base + lo * 2 ..][0..2], .little);
    const child = std.mem.readInt(u64, cell_data[o..][0..8], .little);
    return .{ .index = lo, .child = child };
}

/// Read the child page id at slot `idx` of a raw internal page.
fn rawInternalChildAt(raw: []const u8, count: usize, idx: usize, page_size: usize) u64 {
    _ = page_size;
    const cell_data = raw[page_header_size..];
    const slot_base = cell_data.len - count * 2;
    const o: usize = std.mem.readInt(u16, cell_data[slot_base + idx * 2 ..][0..2], .little);
    return std.mem.readInt(u64, cell_data[o..][0..8], .little);
}

fn rawInternalCellKey(cell_data: []const u8, count: usize, idx: usize, page_size: usize) ?[]const u8 {
    _ = page_size;
    const slot_base = cell_data.len - count * 2;
    const o: usize = std.mem.readInt(u16, cell_data[slot_base + idx * 2 ..][0..2], .little);
    const kl: usize = std.mem.readInt(u16, cell_data[o + 8 ..][0..2], .little);
    if (kl == 0) return null;
    return cell_data[o + 10 ..][0..kl];
}

/// Compute cell data used by scanning slot directory. For pages written before
/// the cell_data_used header field was added (backwards compatibility).
fn computeCellDataUsed(buf: []const u8, count: usize, page_size: usize) usize {
    if (count == 0) return 0;
    const slot_start = page_size - count * 2;
    var max_end: usize = 0;
    for (0..count) |i| {
        const o: usize = std.mem.readInt(u16, buf[slot_start + i * 2 ..][0..2], .little);
        const abs = page_header_size + o;
        const kl: usize = std.mem.readInt(u16, buf[abs ..][0..2], .little);
        const vl_raw: usize = std.mem.readInt(u16, buf[abs + 2 ..][0..2], .little);
        const cell_size = 4 + kl + if (vl_raw == val_len_vlog) vlog_ptr_size else vl_raw;
        const end = o + cell_size;
        if (end > max_end) max_end = end;
    }
    return max_end;
}

fn searchLeafRaw(cell_data: []const u8, count: usize, key: []const u8, vl: *const ValueLog, alloc: Allocator, page_size: usize) ?[]u8 {
    _ = page_size;
    if (count == 0) return null;
    const slot_base = cell_data.len - count * 2;

    // Binary search
    var lo: usize = 0;
    var hi: usize = count;
    while (lo < hi) {
        const mid_idx = (lo + hi) / 2;
        const o: usize = std.mem.readInt(u16, cell_data[slot_base + mid_idx * 2 ..][0..2], .little);
        const kl: usize = std.mem.readInt(u16, cell_data[o..][0..2], .little);
        const k = cell_data[o + 4 ..][0..kl];
        if (std.mem.order(u8, k, key) == .lt) {
            lo = mid_idx + 1;
        } else {
            hi = mid_idx;
        }
    }
    if (lo >= count) return null;

    const o: usize = std.mem.readInt(u16, cell_data[slot_base + lo * 2 ..][0..2], .little);
    const kl: usize = std.mem.readInt(u16, cell_data[o..][0..2], .little);
    const k = cell_data[o + 4 ..][0..kl];
    if (!std.mem.eql(u8, k, key)) return null;

    const vl_raw = std.mem.readInt(u16, cell_data[o + 2 ..][0..2], .little);
    const val_off = o + 4 + kl;
    if (vl_raw == val_len_vlog) {
        const voff = std.mem.readInt(u64, cell_data[val_off..][0..8], .little);
        const vlen = std.mem.readInt(u32, cell_data[val_off + 8 ..][0..4], .little);
        return vl.read(alloc, voff, vlen);
    }
    const vl2: usize = vl_raw;
    const val = alloc.alloc(u8, vl2) catch return null;
    @memcpy(val, cell_data[val_off..][0..vl2]);
    return val;
}

/// Zero-alloc leaf search: copies value into caller's buffer instead of allocating.
fn searchLeafRawInto(cell_data: []const u8, count: usize, key: []const u8, vl: *const ValueLog, out: []u8, page_size: usize) ?[]const u8 {
    _ = page_size;
    if (count == 0) return null;
    const slot_base = cell_data.len - count * 2;

    var lo: usize = 0;
    var hi: usize = count;
    while (lo < hi) {
        const mid_idx = (lo + hi) / 2;
        const o: usize = std.mem.readInt(u16, cell_data[slot_base + mid_idx * 2 ..][0..2], .little);
        const kl: usize = std.mem.readInt(u16, cell_data[o..][0..2], .little);
        const k = cell_data[o + 4 ..][0..kl];
        if (std.mem.order(u8, k, key) == .lt) {
            lo = mid_idx + 1;
        } else {
            hi = mid_idx;
        }
    }
    if (lo >= count) return null;

    const o: usize = std.mem.readInt(u16, cell_data[slot_base + lo * 2 ..][0..2], .little);
    const kl: usize = std.mem.readInt(u16, cell_data[o..][0..2], .little);
    const k = cell_data[o + 4 ..][0..kl];
    if (!std.mem.eql(u8, k, key)) return null;

    const vl_raw = std.mem.readInt(u16, cell_data[o + 2 ..][0..2], .little);
    const val_off = o + 4 + kl;
    if (vl_raw == val_len_vlog) {
        const voff = std.mem.readInt(u64, cell_data[val_off..][0..8], .little);
        const vlen = std.mem.readInt(u32, cell_data[val_off + 8 ..][0..4], .little);
        return vl.readInto(out, voff, vlen);
    }
    const vl2: usize = vl_raw;
    assert(out.len >= vl2);
    @memcpy(out[0..vl2], cell_data[val_off..][0..vl2]);
    return out[0..vl2];
}

// ============================================================================
// Decoded page helpers
// ============================================================================

fn parseLeafCells(arena: Allocator, p: *const Page) ManagedArrayList(LeafCell) {
    var cells = ManagedArrayList(LeafCell).initCapacity(arena, @as(usize, p.count) + 1) catch
        @panic("talon: alloc failed");
    // Use slot directory for ordering — cells may not be physically sequential
    // after in-place raw inserts (tryInsertRaw appends at end of cell data).
    for (0..@as(usize, p.count)) |i| {
        const off: usize = p.slots[i];
        const result = decodeLeafCell(p.cell_data[off..]);
        cells.append(result.cell) catch @panic("talon: alloc failed");
    }
    return cells;
}

fn parseInternalCells(allocator: Allocator, p: *const Page) []InternalCell {
    const count: usize = p.count;
    const buf = allocator.alloc(InternalCell, count) catch @panic("talon: alloc failed");
    var off: usize = 0;
    for (0..count) |i| {
        const result = decodeInternalCell(p.cell_data[off..]);
        buf[i] = result.cell;
        off += result.bytes;
    }
    return buf;
}

fn leafSearchIdx(cells: []const LeafCell, key: []const u8) usize {
    var lo: usize = 0;
    var hi: usize = cells.len;
    while (lo < hi) {
        const mid = (lo + hi) / 2;
        if (std.mem.order(u8, cells[mid].key, key) == .lt) {
            lo = mid + 1;
        } else {
            hi = mid;
        }
    }
    return lo;
}

fn binarySearchInternal(cells: []const InternalCell, key: []const u8) usize {
    var lo: usize = 0;
    var hi: usize = if (cells.len > 0) cells.len - 1 else 0;
    while (lo < hi) {
        const mid = (lo + hi) / 2;
        const cell_key = cells[mid].key orelse {
            hi = mid;
            continue;
        };
        if (std.mem.order(u8, key, cell_key) == .lt) {
            hi = mid;
        } else {
            lo = mid + 1;
        }
    }
    return lo;
}

fn removeFromLeaf(arena: Allocator, p: *Page, key: []const u8) bool {
    var cells = parseLeafCells(arena, p);
    const idx = leafSearchIdx(cells.items, key);
    if (idx >= cells.items.len or !std.mem.eql(u8, cells.items[idx].key, key)) return false;
    _ = cells.orderedRemove(idx);
    p.count -= 1;
    encodeLeafCellsIntoPage(arena, p, cells.items);
    return true;
}

fn encodeLeafCellsIntoPage(arena: Allocator, p: *Page, cells: []const LeafCell) void {
    var max_size: usize = 0;
    for (cells) |c| max_size += leafCellSize(c.key.len, c.value.len, c.is_vlog);

    const buf = arena.alloc(u8, max_size) catch @panic("talon: alloc failed");
    const slots = arena.alloc(u16, cells.len) catch @panic("talon: alloc failed");
    var off: usize = 0;
    for (cells, 0..) |c, i| {
        slots[i] = @intCast(off);
        off += encodeLeafCell(buf[off..], c);
    }
    p.cell_data = buf[0..off];
    p.slots = slots;
    p.count = @intCast(cells.len);
}

fn encodeInternalCellsIntoPage(arena: Allocator, p: *Page, cells: []const InternalCell) void {
    var max_size: usize = 0;
    for (cells) |c| max_size += internalCellSize(if (c.key) |k| k.len else 0);

    const buf = arena.alloc(u8, max_size) catch @panic("talon: alloc failed");
    const slots = arena.alloc(u16, cells.len) catch @panic("talon: alloc failed");
    var off: usize = 0;
    for (cells, 0..) |c, i| {
        slots[i] = @intCast(off);
        off += encodeInternalCell(buf[off..], c.child, c.key);
    }
    p.cell_data = buf[0..off];
    p.slots = slots;
    p.count = @intCast(cells.len);
}

// ============================================================================
// Tree Iterator
// ============================================================================

pub const TreeIterator = struct {
    tree: *const BTree,
    lower: ?[]const u8,
    upper: ?[]const u8,

    // Path stack: the chain of internal nodes from root to the current leaf.
    // Leaf-to-leaf traversal walks this stack (ascend until a sibling exists,
    // then descend leftmost) rather than following leaf `next` pointers, which
    // copy-on-write cannot keep consistent across a commit.
    stack: [max_tree_depth]Frame = undefined,
    depth: usize = 0,

    // mmap zero-copy leaf state
    cell_data: ?[]const u8 = null,
    cell_off: usize = 0,
    page_in_bounds: bool = false,

    idx: usize = 0,
    count: usize = 0,
    valid: bool = false,
    corrupt: bool = false,

    const Frame = struct { id: u64, child_idx: usize, count: usize };

    /// True if iteration stopped because a page failed its checksum.
    pub fn corrupted(self: *const TreeIterator) bool {
        return self.corrupt;
    }

    pub fn first(self: *TreeIterator) bool {
        self.depth = 0;
        var pgid = self.tree.root;
        while (true) {
            const raw = self.readVerified(pgid) orelse return false;
            const flags = std.mem.readInt(u16, raw[0..2], .little);
            const count: usize = std.mem.readInt(u16, raw[2..4], .little);

            if (flags == page_type_leaf) {
                self.initRawLeaf(raw, count);
                self.seekTo(self.lower);
                return self.advance();
            }
            // TigerStyle: internal node must have children.
            assert(flags == page_type_internal);
            const cell_data = raw[page_header_size..];
            const result = searchInternalRawIdx(cell_data, count, self.lower orelse &.{}, self.tree.page_size);
            assert(self.depth < max_tree_depth);
            self.stack[self.depth] = .{ .id = pgid, .child_idx = result.index, .count = count };
            self.depth += 1;
            pgid = result.child;
        }
    }

    pub fn next(self: *TreeIterator) bool {
        self.idx += 1;
        if (self.idx < self.count) {
            // Look up offset from slot directory (cells may not be physically sorted)
            const cd = self.cell_data.?;
            const slot_base = cd.len - self.count * 2;
            self.cell_off = std.mem.readInt(u16, cd[slot_base + self.idx * 2 ..][0..2], .little);
        }
        return self.advance();
    }

    /// Read a page raw and verify its checksum. Returns null (and records the
    /// condition) on mmap-unavailable or corruption — never garbage.
    fn readVerified(self: *TreeIterator, pgid: u64) ?[]const u8 {
        const raw = self.tree.file.readPageRaw(pgid) orelse return null;
        if (!pageChecksumValid(raw, self.tree.page_size)) {
            self.corrupt = true;
            return null;
        }
        return raw;
    }

    /// Advance to the next leaf via the path stack: ascend until a frame has an
    /// unvisited sibling child, then descend leftmost to a leaf. Returns false
    /// when the tree is exhausted (or a page is corrupt).
    fn nextLeaf(self: *TreeIterator) bool {
        while (self.depth > 0) {
            const f = &self.stack[self.depth - 1];
            f.child_idx += 1;
            if (f.child_idx < f.count) {
                const raw = self.readVerified(f.id) orelse return false;
                const child = rawInternalChildAt(raw, f.count, f.child_idx, self.tree.page_size);
                return self.descendLeftmost(child);
            }
            self.depth -= 1;
        }
        return false;
    }

    /// Descend from `start` to the leftmost leaf beneath it, pushing internal
    /// frames (child_idx = 0) as it goes. Sets up leaf state on arrival.
    fn descendLeftmost(self: *TreeIterator, start: u64) bool {
        var pgid = start;
        while (true) {
            const raw = self.readVerified(pgid) orelse return false;
            const flags = std.mem.readInt(u16, raw[0..2], .little);
            const count: usize = std.mem.readInt(u16, raw[2..4], .little);
            if (flags == page_type_leaf) {
                self.initRawLeaf(raw, count);
                return true;
            }
            assert(flags == page_type_internal);
            assert(self.depth < max_tree_depth);
            self.stack[self.depth] = .{ .id = pgid, .child_idx = 0, .count = count };
            self.depth += 1;
            pgid = rawInternalChildAt(raw, count, 0, self.tree.page_size);
        }
    }

    pub fn key(self: *const TreeIterator) []const u8 {
        assert(self.valid);
        const cd = self.cell_data.?;
        const kl: usize = std.mem.readInt(u16, cd[self.cell_off..][0..2], .little);
        return cd[self.cell_off + 4 ..][0..kl];
    }

    pub fn value(self: *const TreeIterator) []const u8 {
        assert(self.valid);
        const cd = self.cell_data.?;
        const kl: usize = std.mem.readInt(u16, cd[self.cell_off..][0..2], .little);
        const vl_raw = std.mem.readInt(u16, cd[self.cell_off + 2 ..][0..2], .little);
        const val_off = self.cell_off + 4 + kl;
        if (vl_raw == val_len_vlog) {
            // For iterator, we can't easily read from vlog without allocator
            // Return empty - callers should use DB.get for vlog values
            return &.{};
        }
        return cd[val_off..][0..@as(usize, vl_raw)];
    }

    fn initRawLeaf(self: *TreeIterator, raw: []const u8, count: usize) void {
        self.count = count;
        self.cell_data = raw[page_header_size..];
        self.idx = 0;
        self.page_in_bounds = false;

        const cd = self.cell_data.?;

        // Look up first cell offset from slot directory (cells may not be physically sorted)
        if (count > 0) {
            const slot_base = cd.len - count * 2;
            self.cell_off = std.mem.readInt(u16, cd[slot_base..][0..2], .little);
        } else {
            self.cell_off = 0;
        }
        if (self.upper) |upper| {
            if (count > 0) {
                const slot_base = cd.len - count * 2;
                const last_off: usize = std.mem.readInt(u16, cd[slot_base + (count - 1) * 2 ..][0..2], .little);
                const last_kl: usize = std.mem.readInt(u16, cd[last_off..][0..2], .little);
                const last_key = cd[last_off + 4 ..][0..last_kl];
                if (std.mem.order(u8, last_key, upper) == .lt) {
                    self.page_in_bounds = true;
                }
            }
        } else {
            self.page_in_bounds = true;
        }
    }

    fn seekTo(self: *TreeIterator, target: ?[]const u8) void {
        if (self.count == 0) {
            self.idx = 0;
            self.cell_off = 0;
            return;
        }
        const cd = self.cell_data.?;
        const slot_base = cd.len - self.count * 2;

        const k = target orelse {
            self.idx = 0;
            self.cell_off = std.mem.readInt(u16, cd[slot_base..][0..2], .little);
            return;
        };

        var lo: usize = 0;
        var hi: usize = self.count;
        while (lo < hi) {
            const mid = (lo + hi) / 2;
            const o: usize = std.mem.readInt(u16, cd[slot_base + mid * 2 ..][0..2], .little);
            const kl: usize = std.mem.readInt(u16, cd[o..][0..2], .little);
            const cell_key = cd[o + 4 ..][0..kl];
            if (std.mem.order(u8, cell_key, k) == .lt) {
                lo = mid + 1;
            } else {
                hi = mid;
            }
        }
        self.idx = lo;
        if (lo < self.count) {
            self.cell_off = std.mem.readInt(u16, cd[slot_base + lo * 2 ..][0..2], .little);
        }
    }

    fn advance(self: *TreeIterator) bool {
        while (true) {
            if (self.idx < self.count) {
                if (self.page_in_bounds) {
                    self.valid = true;
                    return true;
                }
                const cd = self.cell_data.?;
                const kl: usize = std.mem.readInt(u16, cd[self.cell_off..][0..2], .little);
                const k = cd[self.cell_off + 4 ..][0..kl];
                if (self.upper) |upper| {
                    if (std.mem.order(u8, k, upper) != .lt) {
                        self.valid = false;
                        return false;
                    }
                }
                self.valid = true;
                return true;
            }

            // Current leaf exhausted; advance to the next leaf via the stack.
            if (!self.nextLeaf()) {
                self.valid = false;
                return false;
            }
        }
    }
};

// ============================================================================
// Mutation
// ============================================================================

pub const Mutation = struct {
    key: []const u8,
    value: ?[]const u8 = null, // null = delete
    is_vlog: bool = false,
    vlog_off: u64 = 0,
    vlog_len: u32 = 0,
    seq: u32 = 0, // insertion order for stable dedup
};

fn mutationLessThan(_: void, a: Mutation, b: Mutation) bool {
    const cmp = std.mem.order(u8, a.key, b.key);
    if (cmp == .lt) return true;
    if (cmp == .gt) return false;
    return a.seq < b.seq; // stable within same key
}

// ============================================================================
// Batch
// ============================================================================

pub const Batch = struct {
    db: *DB,
    writes: ManagedArrayList(Mutation),
    delete_ranges: ManagedArrayList(KeyRange),
    arena: std.heap.ArenaAllocator,
    committed: bool = false,
    next_seq: u32 = 0,

    sorted: ?[]Mutation = null,
    sorted_at: usize = 0,
    sort_every: u32 = 0, // 0 = no auto-sort

    const KeyRange = struct {
        start: []const u8,
        end: []const u8,
    };

    pub fn set(self: *Batch, key_in: []const u8, value_in: []const u8) void {
        assert(!self.committed);
        assert(key_in.len > 0);
        assert(key_in.len <= max_key_size);

        const alloc = self.arena.allocator();
        const key = alloc.dupe(u8, key_in) catch @panic("talon: batch alloc");
        const value = if (value_in.len > 0)
            alloc.dupe(u8, value_in) catch @panic("talon: batch alloc")
        else
            @as([]u8, &.{});
        const seq = self.next_seq;
        self.next_seq += 1;
        self.writes.append(.{ .key = key, .value = value, .seq = seq }) catch @panic("talon: batch alloc");
        self.maybeAutoSort();
    }

    pub fn delete(self: *Batch, key_in: []const u8) void {
        assert(!self.committed);
        const alloc = self.arena.allocator();
        const key = alloc.dupe(u8, key_in) catch @panic("talon: batch alloc");
        const seq = self.next_seq;
        self.next_seq += 1;
        self.writes.append(.{ .key = key, .value = null, .seq = seq }) catch @panic("talon: batch alloc");
        self.maybeAutoSort();
    }

    pub fn deleteRange(self: *Batch, start: []const u8, end: []const u8) void {
        assert(!self.committed);
        const alloc = self.arena.allocator();
        self.delete_ranges.append(.{
            .start = alloc.dupe(u8, start) catch @panic("talon: batch alloc"),
            .end = alloc.dupe(u8, end) catch @panic("talon: batch alloc"),
        }) catch @panic("talon: batch alloc");
        self.sorted_at = 0; // invalidate sort cache
    }

    pub fn get(self: *Batch, key: []const u8) !?[]u8 {
        assert(!self.committed);

        // Check delete ranges first
        for (self.delete_ranges.items) |r| {
            if (std.mem.order(u8, key, r.start) != .lt and std.mem.order(u8, key, r.end) == .lt) {
                // Check for subsequent override
                var i = self.writes.items.len;
                while (i > 0) {
                    i -= 1;
                    if (std.mem.eql(u8, self.writes.items[i].key, key)) {
                        if (self.writes.items[i].value) |v| {
                            return self.db.allocator.dupe(u8, v) catch null;
                        }
                        return null;
                    }
                }
                return null;
            }
        }

        if (self.writes.items.len == 0) return self.db.getInternal(key);

        // Phase 1: reverse scan unsorted tail
        var i = self.writes.items.len;
        while (i > self.sorted_at) {
            i -= 1;
            if (std.mem.eql(u8, self.writes.items[i].key, key)) {
                if (self.writes.items[i].value) |v| {
                    return self.db.allocator.dupe(u8, v) catch null;
                }
                return null;
            }
        }

        // Phase 2: binary search sorted cache
        if (self.sorted) |s| {
            const idx = binarySearchMutations(s, key);
            if (idx < s.len and std.mem.eql(u8, s[idx].key, key)) {
                if (s[idx].value) |v| {
                    return self.db.allocator.dupe(u8, v) catch null;
                }
                return null;
            }
        }

        return self.db.getInternal(key);
    }

    /// Zero-alloc batch get: copies value into caller's fixed buffer.
    /// Checks batch writes first, then falls back to tree via mmap.
    pub fn getInto(self: *Batch, key: []const u8, out: []u8) !?[]const u8 {
        assert(!self.committed);

        // Check delete ranges
        for (self.delete_ranges.items) |r| {
            if (std.mem.order(u8, key, r.start) != .lt and std.mem.order(u8, key, r.end) == .lt) {
                var i = self.writes.items.len;
                while (i > 0) {
                    i -= 1;
                    if (std.mem.eql(u8, self.writes.items[i].key, key)) {
                        if (self.writes.items[i].value) |v| {
                            assert(out.len >= v.len);
                            @memcpy(out[0..v.len], v);
                            return out[0..v.len];
                        }
                        return null;
                    }
                }
                return null;
            }
        }

        if (self.writes.items.len == 0) return self.db.getInto(key, out);

        // Reverse scan unsorted tail
        var i = self.writes.items.len;
        while (i > self.sorted_at) {
            i -= 1;
            if (std.mem.eql(u8, self.writes.items[i].key, key)) {
                if (self.writes.items[i].value) |v| {
                    assert(out.len >= v.len);
                    @memcpy(out[0..v.len], v);
                    return out[0..v.len];
                }
                return null;
            }
        }

        // Binary search sorted cache
        if (self.sorted) |s| {
            const idx = binarySearchMutations(s, key);
            if (idx < s.len and std.mem.eql(u8, s[idx].key, key)) {
                if (s[idx].value) |v| {
                    assert(out.len >= v.len);
                    @memcpy(out[0..v.len], v);
                    return out[0..v.len];
                }
                return null;
            }
        }

        return self.db.getInto(key, out);
    }

    pub fn directGet(self: *Batch, key: []const u8) !?[]u8 {
        assert(!self.committed);
        return self.db.getInternal(key);
    }

    pub fn commit(self: *Batch) void {
        assert(!self.committed);
        self.committed = true;

        if (self.writes.items.len == 0 and self.delete_ranges.items.len == 0) return;
        if (self.db.closed) return;
        assert(self.writes.items.len <= max_batch_size);

        // TigerStyle: single-mutation fast path — skip sort/dedup/alloc overhead
        const single_mutation = self.writes.items.len == 1 and self.delete_ranges.items.len == 0;
        if (!single_mutation) {
            self.ensureSorted();
        }

        self.db.rwlock.lock();
        defer self.db.rwlock.unlock();

        // Snapshot the copy-on-write boundary for this commit's tree work.
        self.db.tree.beginTxn();

        if (single_mutation) {
            // TigerStyle: single-mutation fast path uses pre-allocated fixed buffer.
            // No arena create/destroy, no sort, no dedup — just one insert/remove.
            var fba = std.heap.FixedBufferAllocator.init(self.db.write_buf);
            const walloc = fba.allocator();

            const m = &self.writes.items[0];

            // Process large value into vlog
            if (m.value) |v| {
                if (v.len > self.db.opts.inline_threshold) {
                    const result = self.db.vlog.append(v);
                    m.is_vlog = true;
                    m.vlog_off = result.offset;
                    m.vlog_len = result.length;
                    m.value = null;
                }
            }

            if (m.value == null and !m.is_vlog) {
                _ = self.db.tree.remove(m.key, walloc);
            } else {
                self.db.tree.insert(m.key, m.value orelse &.{}, m.is_vlog, m.vlog_off, m.vlog_len, walloc);
            }
        } else {
            // Multi-mutation path: use heap-backed arena
            var write_arena = std.heap.ArenaAllocator.init(self.db.allocator);
            defer write_arena.deinit();
            const walloc = write_arena.allocator();

            // Expand range deletes into point-delete mutations and merge with
            // existing sorted mutations. This lets bulkInsert handle everything
            // in one leaf-sequential pass instead of O(n * tree_depth) individual removes.
            var mutations = self.sorted orelse self.writes.items;
            if (self.delete_ranges.items.len > 0) {
                mutations = self.expandRangeDeletes(walloc, mutations);
            }

            // Process large values into vlog
            for (mutations) |*m| {
                if (m.value) |v| {
                    if (v.len > self.db.opts.inline_threshold) {
                        const result = self.db.vlog.append(v);
                        m.is_vlog = true;
                        m.vlog_off = result.offset;
                        m.vlog_len = result.length;
                        m.value = null;
                    }
                }
            }

            if (mutations.len == 1) {
                const m = &mutations[0];
                if (m.value == null and !m.is_vlog) {
                    _ = self.db.tree.remove(m.key, walloc);
                } else {
                    self.db.tree.insert(m.key, m.value orelse &.{}, m.is_vlog, m.vlog_off, m.vlog_len, walloc);
                }
            } else if (mutations.len > 0) {
                self.db.tree.bulkInsert(mutations, walloc);
            }
        }

        // Skip the commit point entirely when nothing durably changed (e.g. a
        // delete of a missing key). Advancing tx_id and rewriting the meta with
        // the SAME root would leave two committed metas sharing a root — and if
        // that root ever tears, recovery would have no intact snapshot to fall
        // back to. Under copy-on-write, any real tree change produces a new root,
        // so an unchanged root means a genuine no-op.
        const new_root = self.db.tree.root;
        const new_vlog_size: u64 = @intCast(self.db.vlog.size);
        if (new_root == self.db.file.meta.root and new_vlog_size == self.db.file.meta.vlog_size) {
            if (self.db.opts.check_invariants) self.db.checkInvariantsLocked();
            return;
        }

        // Sync protocol: data pages must be durable before meta commit.
        // Meta page is the commit point — if we crash after meta write,
        // the new meta references pages that must already be on disk.
        // io_uring: parallel fdatasync of data + vlog in one syscall.
        if (self.db.opts.sync) {
            self.db.syncDataAndVlog();
        }

        // Write meta
        self.db.file.meta.root = new_root;
        self.db.file.meta.vlog_size = new_vlog_size;
        self.db.file.meta.tx_id += 1;
        const slot: usize = @intCast(self.db.file.meta.tx_id % 2);
        self.db.file.writeMetaPage(slot, &self.db.file.meta);

        // Make meta durable so recovery always finds a valid commit point.
        if (self.db.opts.sync) {
            self.db.syncMeta();
        }

        // Invariant checking
        if (self.db.opts.check_invariants) {
            self.db.checkInvariantsLocked();
        }
    }

    pub fn newIter(self: *Batch) Iterator {
        assert(!self.committed);
        if (self.writes.items.len == 0 and self.delete_ranges.items.len == 0) {
            self.db.rwlock.lockShared();
            return Iterator{
                .batch = self,
                .tree_iter = self.db.tree.newIterator(null, null),
                .tree_only = true,
            };
        }
        return self.newIterBounded(null, null);
    }

    pub fn newIterBounded(self: *Batch, lower: ?[]const u8, upper: ?[]const u8) Iterator {
        assert(!self.committed);
        if (self.writes.items.len == 0 and self.delete_ranges.items.len == 0) {
            self.db.rwlock.lockShared();
            return Iterator{
                .batch = self,
                .tree_iter = self.db.tree.newIterator(lower, upper),
                .tree_only = true,
            };
        }
        self.ensureSorted();

        // Slice sorted to [lower, upper)
        const s = self.sorted orelse &[_]Mutation{};
        var start: usize = 0;
        if (lower) |l| start = binarySearchMutations(s, l);
        var end: usize = s.len;
        if (upper) |u| end = binarySearchMutations(s, u);

        self.db.rwlock.lockShared();
        return Iterator{
            .batch = self,
            .tree_iter = self.db.tree.newIterator(lower, upper),
            .batch_sorted = s[start..end],
            .tree_only = false,
        };
    }

    fn maybeAutoSort(self: *Batch) void {
        if (self.sort_every > 0 and self.writes.items.len - self.sorted_at >= self.sort_every) {
            self.ensureSorted();
        }
    }

    fn ensureSorted(self: *Batch) void {
        if (self.sorted_at == self.writes.items.len) return;

        const alloc = self.arena.allocator();
        if (self.sorted_at == 0) {
            const n = self.writes.items.len;
            const s = alloc.alloc(Mutation, n) catch @panic("talon: sort alloc");
            @memcpy(s, self.writes.items);
            std.sort.pdq(Mutation, s, {}, mutationLessThan);
            self.sorted = dedupMutations(s);
            self.sorted_at = self.writes.items.len;
            return;
        }

        // Incremental: sort new writes, merge
        const new_count = self.writes.items.len - self.sorted_at;
        const new_writes = alloc.alloc(Mutation, new_count) catch @panic("talon: sort alloc");
        @memcpy(new_writes, self.writes.items[self.sorted_at..]);
        std.sort.pdq(Mutation, new_writes, {}, mutationLessThan);
        const deduped_new = dedupMutations(new_writes);

        const old_sorted = self.sorted orelse &[_]Mutation{};
        const merged = alloc.alloc(Mutation, old_sorted.len + deduped_new.len) catch @panic("talon: merge alloc");
        var mi: usize = 0;
        var oi: usize = 0;
        var ni: usize = 0;
        while (oi < old_sorted.len and ni < deduped_new.len) {
            const cmp = std.mem.order(u8, old_sorted[oi].key, deduped_new[ni].key);
            if (cmp == .lt) {
                merged[mi] = old_sorted[oi];
                oi += 1;
            } else if (cmp == .gt) {
                merged[mi] = deduped_new[ni];
                ni += 1;
            } else {
                merged[mi] = deduped_new[ni]; // new wins
                oi += 1;
                ni += 1;
            }
            mi += 1;
        }
        while (oi < old_sorted.len) : (oi += 1) {
            merged[mi] = old_sorted[oi];
            mi += 1;
        }
        while (ni < deduped_new.len) : (ni += 1) {
            merged[mi] = deduped_new[ni];
            mi += 1;
        }
        self.sorted = merged[0..mi];
        self.sorted_at = self.writes.items.len;
    }

    /// Expand range deletes into point-delete mutations by iterating the tree,
    /// then merge them into the sorted mutations array. Returns a new sorted
    /// slice suitable for bulkInsert. This turns O(n * tree_depth) individual
    /// removes into a single leaf-sequential pass through bulkInsert.
    ///
    /// Optimization: sorts ranges by start key and iterates the tree sequentially
    /// so that consecutive ranges reuse the iterator position via leaf chain
    /// instead of re-walking from root for each range.
    fn expandRangeDeletes(self: *Batch, walloc: Allocator, existing: []Mutation) []Mutation {
        const ranges = self.delete_ranges.items;

        // Sort ranges by start key for sequential tree access
        const sorted_ranges = walloc.alloc(KeyRange, ranges.len) catch @panic("talon: alloc failed");
        @memcpy(sorted_ranges, ranges);
        std.sort.pdq(KeyRange, sorted_ranges, {}, keyRangeLessThan);

        // Collect keys from all ranges via sorted sequential tree iteration
        var range_deletes = ManagedArrayList(Mutation).init(walloc);
        for (sorted_ranges) |r| {
            var iter = self.db.tree.newIterator(r.start, r.end);
            if (iter.first()) {
                while (true) {
                    const k = walloc.dupe(u8, iter.key()) catch @panic("talon: alloc failed");
                    range_deletes.append(.{ .key = k, .value = null }) catch @panic("talon: alloc failed");
                    if (!iter.next()) break;
                }
            }
        }

        if (range_deletes.items.len == 0) return existing;

        // Sort range deletes and dedup
        std.sort.pdq(Mutation, range_deletes.items, {}, mutationLessThan);
        const deduped = dedupMutations(range_deletes.items);

        // Merge with existing sorted mutations (point mutations win)
        const merged = walloc.alloc(Mutation, existing.len + deduped.len) catch @panic("talon: alloc failed");
        var mi: usize = 0;
        var ei: usize = 0;
        var di: usize = 0;
        while (ei < existing.len and di < deduped.len) {
            const cmp = std.mem.order(u8, existing[ei].key, deduped[di].key);
            if (cmp == .lt) {
                merged[mi] = existing[ei];
                ei += 1;
            } else if (cmp == .gt) {
                merged[mi] = deduped[di];
                di += 1;
            } else {
                merged[mi] = existing[ei]; // point mutation wins over range delete
                ei += 1;
                di += 1;
            }
            mi += 1;
        }
        while (ei < existing.len) : (ei += 1) {
            merged[mi] = existing[ei];
            mi += 1;
        }
        while (di < deduped.len) : (di += 1) {
            merged[mi] = deduped[di];
            mi += 1;
        }
        return merged[0..mi];
    }

    fn keyRangeLessThan(_: void, a: KeyRange, b: KeyRange) bool {
        return std.mem.order(u8, a.start, b.start) == .lt;
    }

    pub fn close(self: *Batch) void {
        self.committed = true;
        // Resources freed when DB destroys the batch
    }

    pub fn deinit(self: *Batch) void {
        self.arena.deinit();
        self.writes.deinit();
        self.delete_ranges.deinit();
    }
};

fn dedupMutations(s: []Mutation) []Mutation {
    if (s.len <= 1) return s;
    var write: usize = 0;
    for (1..s.len) |i| {
        if (std.mem.eql(u8, s[write].key, s[i].key)) {
            s[write] = s[i]; // last write wins
        } else {
            write += 1;
            s[write] = s[i];
        }
    }
    return s[0 .. write + 1];
}

fn binarySearchMutations(s: []const Mutation, key: []const u8) usize {
    var lo: usize = 0;
    var hi: usize = s.len;
    while (lo < hi) {
        const mid = (lo + hi) / 2;
        if (std.mem.order(u8, s[mid].key, key) == .lt) {
            lo = mid + 1;
        } else {
            hi = mid;
        }
    }
    return lo;
}

// ============================================================================
// Merge Iterator
// ============================================================================

pub const Iterator = struct {
    batch: *Batch,
    tree_iter: TreeIterator,
    batch_sorted: []const Mutation = &.{},
    batch_idx: usize = 0,
    tree_only: bool = false,

    curr_key: []const u8 = &.{},
    curr_value: []const u8 = &.{},
    valid: bool = false,
    use_tree: bool = false,

    pub fn first(self: *Iterator) bool {
        if (self.tree_only) {
            const ok = self.tree_iter.first();
            self.valid = ok;
            return ok;
        }
        _ = self.tree_iter.first();
        self.batch_idx = 0;
        return self.step();
    }

    pub fn next(self: *Iterator) bool {
        if (self.tree_only) {
            const ok = self.tree_iter.next();
            self.valid = ok;
            return ok;
        }
        if (self.use_tree) {
            _ = self.tree_iter.next();
        } else {
            self.batch_idx += 1;
        }
        return self.step();
    }

    pub fn key(self: *const Iterator) []const u8 {
        if (self.tree_only) return self.tree_iter.key();
        return self.curr_key;
    }

    pub fn value(self: *const Iterator) []const u8 {
        if (self.tree_only) return self.tree_iter.value();
        return self.curr_value;
    }

    pub fn close(self: *Iterator) void {
        self.valid = false;
        self.batch.db.rwlock.unlockShared();
    }

    fn step(self: *Iterator) bool {
        while (true) {
            const has_tree = self.tree_iter.valid;
            const has_batch = self.batch_idx < self.batch_sorted.len;

            if (!has_tree and !has_batch) {
                self.valid = false;
                return false;
            }

            if (has_tree and has_batch) {
                const tree_key = self.tree_iter.key();
                const batch_m = self.batch_sorted[self.batch_idx];
                const cmp = std.mem.order(u8, tree_key, batch_m.key);

                if (cmp == .lt) {
                    if (self.isDeletedByRange(tree_key)) {
                        _ = self.tree_iter.next();
                        continue;
                    }
                    self.curr_key = tree_key;
                    self.curr_value = self.tree_iter.value();
                    self.use_tree = true;
                } else if (cmp == .eq) {
                    _ = self.tree_iter.next();
                    if (batch_m.value == null) {
                        self.batch_idx += 1;
                        continue;
                    }
                    self.curr_key = batch_m.key;
                    self.curr_value = batch_m.value.?;
                    self.use_tree = false;
                } else {
                    if (batch_m.value == null) {
                        self.batch_idx += 1;
                        continue;
                    }
                    self.curr_key = batch_m.key;
                    self.curr_value = batch_m.value.?;
                    self.use_tree = false;
                }
            } else if (has_tree) {
                if (self.isDeletedByRange(self.tree_iter.key())) {
                    _ = self.tree_iter.next();
                    continue;
                }
                self.curr_key = self.tree_iter.key();
                self.curr_value = self.tree_iter.value();
                self.use_tree = true;
            } else {
                const batch_m = self.batch_sorted[self.batch_idx];
                if (batch_m.value == null) {
                    self.batch_idx += 1;
                    continue;
                }
                self.curr_key = batch_m.key;
                self.curr_value = batch_m.value.?;
                self.use_tree = false;
            }

            self.valid = true;
            return true;
        }
    }

    fn isDeletedByRange(self: *const Iterator, key_bytes: []const u8) bool {
        for (self.batch.delete_ranges.items) |r| {
            if (std.mem.order(u8, key_bytes, r.start) != .lt and
                std.mem.order(u8, key_bytes, r.end) == .lt)
            {
                // Check for override in batch
                for (self.batch_sorted) |m| {
                    if (std.mem.eql(u8, m.key, key_bytes) and m.value != null) return false;
                }
                return true;
            }
        }
        return false;
    }
};

// ============================================================================
// DB (public API)
// ============================================================================

const batch_pool_size: usize = 8;
const write_arena_size: usize = 256 * 1024; // 256KB pre-allocated write buffer

pub const DB = struct {
    allocator: Allocator,
    file: DbFile,
    tree: BTree,
    vlog: ValueLog,
    opts: Options,
    rwlock: std.Thread.RwLock = .{},
    closed: bool = false,

    // TigerStyle: pre-allocated batch pool — no malloc/free per batch
    batch_pool: [batch_pool_size]*Batch = undefined,
    pool_count: usize = 0,

    // TigerStyle: pre-allocated write arena backing buffer — reused every commit
    write_buf: []u8 = &.{},

    // io_uring ring for async fdatasync when sync=true (Linux only).
    ring: if (builtin.os.tag == .linux) ?linux.IoUring else void =
        if (builtin.os.tag == .linux) null else {},

    pub fn open(allocator: Allocator, path: []const u8, opts: Options) !*DB {
        const o = opts;
        if (o.page_size < 4096 or o.page_size & (o.page_size - 1) != 0)
            return error.InvalidPageSize;

        var file = try DbFile.open(allocator, path, o.page_size, o.grow_bytes);
        errdefer file.close();

        const vlog_path = try std.fmt.allocPrint(allocator, "{s}.vlog", .{path});
        defer allocator.free(vlog_path);

        var vlog = try ValueLog.open(allocator, vlog_path);
        errdefer vlog.close();

        const write_buf = try allocator.alloc(u8, write_arena_size);

        // Initialize io_uring for sync mode on Linux (4 SQEs: 2 fdatasync + meta write + fdatasync).
        // On other platforms, fall back to std.posix.fsync — no io_uring available.
        const ring_val = if (comptime builtin.os.tag == .linux) blk: {
            var r: ?linux.IoUring = null;
            if (o.sync) {
                r = linux.IoUring.init(4, 0) catch @panic("talon: io_uring init failed");
            }
            break :blk r;
        } else {};

        const db = try allocator.create(DB);
        db.* = .{
            .allocator = allocator,
            .file = file,
            .tree = undefined,
            .vlog = vlog,
            .opts = o,
            .write_buf = write_buf,
            .ring = ring_val,
        };
        db.tree = BTree.init(&db.file, o.page_size, allocator);
        return db;
    }

    /// Sync data file and vlog. Linux uses io_uring for parallel fsync in one
    /// syscall; other platforms fall back to sequential std.posix.fsync.
    fn syncDataAndVlog(self: *DB) void {
        if (comptime builtin.os.tag == .linux) {
            var ring = &(self.ring.?);
            _ = ring.fsync(0, self.file.file.handle, linux.IORING_FSYNC_DATASYNC) catch
                @panic("talon: io_uring queue fsync failed");
            _ = ring.fsync(1, self.vlog.file.handle, linux.IORING_FSYNC_DATASYNC) catch
                @panic("talon: io_uring queue fsync failed");
            _ = ring.submit_and_wait(2) catch @panic("talon: io_uring submit failed");
            var cqes: [2]linux.io_uring_cqe = undefined;
            _ = ring.copy_cqes(&cqes, 2) catch @panic("talon: io_uring cqe read failed");
            for (&cqes) |*cqe| {
                if (cqe.res < 0) @panic("talon: io_uring fsync failed");
            }
        } else {
            std.posix.fsync(self.file.file.handle) catch @panic("talon: fsync failed");
            std.posix.fsync(self.vlog.file.handle) catch @panic("talon: fsync failed");
        }
    }

    /// Sync data file (meta commit point).
    fn syncMeta(self: *DB) void {
        if (comptime builtin.os.tag == .linux) {
            var ring = &(self.ring.?);
            _ = ring.fsync(0, self.file.file.handle, linux.IORING_FSYNC_DATASYNC) catch
                @panic("talon: io_uring queue meta fsync failed");
            _ = ring.submit_and_wait(1) catch @panic("talon: io_uring submit failed");
            var cqes: [1]linux.io_uring_cqe = undefined;
            _ = ring.copy_cqes(&cqes, 1) catch @panic("talon: io_uring cqe read failed");
            if (cqes[0].res < 0) @panic("talon: io_uring meta fsync failed");
        } else {
            std.posix.fsync(self.file.file.handle) catch @panic("talon: meta fsync failed");
        }
    }

    /// Get with a caller-supplied allocator. Returns error.PageCorrupt if a page
    /// on the read path fails its checksum (never garbage, never silent).
    pub fn getOwned(self: *DB, allocator: Allocator, key_in: []const u8) !?[]u8 {
        if (self.closed) return null;
        self.rwlock.lockShared();
        defer self.rwlock.unlockShared();
        return self.tree.get(key_in, &self.vlog, allocator);
    }

    /// Get using DB's own allocator. Caller must free the returned slice.
    pub fn get(self: *DB, key_in: []const u8) !?[]u8 {
        return self.getOwned(self.allocator, key_in);
    }

    /// Zero-alloc get: copies value into caller's fixed buffer.
    /// Returns a subslice of `out` with the value, or null if not found.
    /// TigerStyle: caller owns the buffer, no heap allocation on the read path.
    pub fn getInto(self: *DB, key_in: []const u8, out: []u8) !?[]const u8 {
        if (self.closed) return null;
        self.rwlock.lockShared();
        defer self.rwlock.unlockShared();
        return self.tree.getInto(key_in, &self.vlog, out);
    }

    fn getInternal(self: *DB, key_in: []const u8) !?[]u8 {
        if (self.closed) return null;
        self.rwlock.lockShared();
        defer self.rwlock.unlockShared();
        return self.tree.get(key_in, &self.vlog, self.allocator);
    }

    pub const BatchOptions = struct {
        sort_every: u32 = 0, // 0 = no auto-sort; e.g. 64 = sort every 64 writes
    };

    pub fn newBatch(self: *DB) *Batch {
        return self.newBatchWithOptions(.{});
    }

    pub fn newBatchWithOptions(self: *DB, opts: BatchOptions) *Batch {
        // TigerStyle: reuse from pool if available, no malloc on hot path
        if (self.pool_count > 0) {
            self.pool_count -= 1;
            const batch = self.batch_pool[self.pool_count];
            batch.* = .{
                .db = self,
                .writes = ManagedArrayList(Mutation).init(self.allocator),
                .delete_ranges = ManagedArrayList(Batch.KeyRange).init(self.allocator),
                .arena = std.heap.ArenaAllocator.init(self.allocator),
                .sort_every = opts.sort_every,
            };
            return batch;
        }
        const batch = self.allocator.create(Batch) catch @panic("talon: batch alloc");
        batch.* = .{
            .db = self,
            .writes = ManagedArrayList(Mutation).init(self.allocator),
            .delete_ranges = ManagedArrayList(Batch.KeyRange).init(self.allocator),
            .arena = std.heap.ArenaAllocator.init(self.allocator),
            .sort_every = opts.sort_every,
        };
        return batch;
    }

    pub fn closeBatch(self: *DB, batch: *Batch) void {
        batch.deinit();
        // TigerStyle: return to pool instead of freeing
        if (self.pool_count < batch_pool_size) {
            self.batch_pool[self.pool_count] = batch;
            self.pool_count += 1;
        } else {
            self.allocator.destroy(batch);
        }
    }

    pub fn checkpoint(self: *DB, dir: []const u8) !void {
        self.rwlock.lock();
        defer self.rwlock.unlock();

        std.fs.cwd().makePath(dir) catch |err| {
            return err;
        };

        const tree_path = try std.fmt.allocPrint(self.allocator, "{s}/talon.db", .{dir});
        defer self.allocator.free(tree_path);
        try self.file.copyTo(tree_path);

        const vlog_path = try std.fmt.allocPrint(self.allocator, "{s}/talon.vlog", .{dir});
        defer self.allocator.free(vlog_path);
        try self.vlog.copyTo(vlog_path);
    }

    pub fn restore(self: *DB, dir: []const u8) !void {
        self.rwlock.lock();
        defer self.rwlock.unlock();

        const tree_path = try std.fmt.allocPrint(self.allocator, "{s}/talon.db", .{dir});
        defer self.allocator.free(tree_path);
        try self.file.restoreFrom(tree_path);

        const vlog_path = try std.fmt.allocPrint(self.allocator, "{s}/talon.vlog", .{dir});
        defer self.allocator.free(vlog_path);
        try self.vlog.restoreFrom(vlog_path);

        self.tree = BTree.init(&self.file, self.opts.page_size, self.allocator);
    }

    pub fn close(self: *DB) void {
        self.closed = true;
        self.rwlock.lock();
        // Drain batch pool
        while (self.pool_count > 0) {
            self.pool_count -= 1;
            self.allocator.destroy(self.batch_pool[self.pool_count]);
        }
        self.tree.deinit();
        self.file.close();
        self.vlog.close();
        if (comptime builtin.os.tag == .linux) {
            if (self.ring) |*ring| ring.deinit();
        }
        if (self.write_buf.len > 0) self.allocator.free(self.write_buf);
        const alloc = self.allocator;
        self.rwlock.unlock();
        alloc.destroy(self);
    }

    pub fn stats(self: *DB) DBStats {
        self.rwlock.lockShared();
        defer self.rwlock.unlockShared();
        return .{
            .page_count = self.file.meta.page_count,
            .page_size = @intCast(self.file.meta.page_size),
            .tx_id = self.file.meta.tx_id,
            .vlog_size = @intCast(self.file.meta.vlog_size),
        };
    }

    // --- Invariant Checking ---

    pub fn checkInvariants(self: *DB) void {
        self.rwlock.lockShared();
        defer self.rwlock.unlockShared();
        self.checkInvariantsLocked();
    }

    fn checkInvariantsLocked(self: *DB) void {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const alloc = arena.allocator();

        var seen = std.AutoHashMap(u64, bool).init(alloc);
        var last_leaf_key: ?[]const u8 = null;
        var leaf_count: usize = 0;
        self.checkNode(alloc, self.tree.root, null, null, 0, &seen, &last_leaf_key, &leaf_count);
    }

    fn checkNode(
        self: *DB,
        alloc: Allocator,
        id: u64,
        min_key: ?[]const u8,
        max_key: ?[]const u8,
        depth: usize,
        seen: *std.AutoHashMap(u64, bool),
        last_leaf_key: *?[]const u8,
        leaf_count: *usize,
    ) void {
        // TigerStyle: depth limit
        assert(depth < max_tree_depth);
        // TigerStyle: no cycles
        assert(!seen.contains(id));
        seen.put(id, true) catch @panic("talon: check alloc");

        const buf = self.file.readPage(alloc, id) catch @panic("talon: check read");
        defer alloc.free(buf);
        const p = decodePage(alloc, id, buf, self.opts.page_size) catch @panic("talon: check decode");

        if (p.isLeaf()) {
            const cells_list = parseLeafCells(alloc, &p);
            const cells = cells_list.items;
            assert(p.count == cells.len);

            for (0..cells.len) |i| {
                // Sorted within page
                if (i > 0) {
                    assert(std.mem.order(u8, cells[i - 1].key, cells[i].key) == .lt);
                }
                // Within bounds
                if (min_key) |mk| assert(std.mem.order(u8, cells[i].key, mk) != .lt);
                if (max_key) |mk| assert(std.mem.order(u8, cells[i].key, mk) == .lt);
                // Global ordering
                if (last_leaf_key.*) |lk| {
                    assert(std.mem.order(u8, lk, cells[i].key) == .lt);
                }
                last_leaf_key.* = alloc.dupe(u8, cells[i].key) catch @panic("talon: check alloc");
            }
            leaf_count.* += 1;
            return;
        }

        // Internal node
        assert(p.isInternal());
        const cells = parseInternalCells(alloc, &p);
        assert(p.count == cells.len);
        assert(cells.len >= 2);

        // Separators sorted
        for (0..cells.len - 2) |i| {
            assert(cells[i].key != null);
            if (cells[i + 1].key) |next_key| {
                assert(std.mem.order(u8, cells[i].key.?, next_key) == .lt);
            }
        }
        assert(cells[cells.len - 1].key == null);

        // Recurse
        for (cells, 0..) |c, i| {
            var child_min: ?[]const u8 = null;
            var child_max: ?[]const u8 = null;
            if (i > 0) child_min = cells[i - 1].key;
            if (child_min == null) child_min = min_key;
            child_max = if (c.key) |k| k else max_key;
            assert(c.child != invalid_page_id);
            self.checkNode(alloc, c.child, child_min, child_max, depth + 1, seen, last_leaf_key, leaf_count);
        }
    }
};

pub const DBStats = struct {
    page_count: u64,
    page_size: usize,
    tx_id: u64,
    vlog_size: i64,
};

// ============================================================================
// File I/O helpers
// ============================================================================

fn preadAll(file: std.fs.File, buf: []u8, offset: u64) !void {
    var total: usize = 0;
    while (total < buf.len) {
        const n = try file.pread(buf[total..], offset + total);
        if (n == 0) return error.UnexpectedEndOfFile;
        total += n;
    }
}

fn pwriteAll(file: std.fs.File, data: []const u8, offset: u64) !void {
    var total: usize = 0;
    while (total < data.len) {
        const n = try file.pwrite(data[total..], offset + total);
        if (n == 0) return error.UnexpectedEndOfFile;
        total += n;
    }
}

fn copyFileN(dst: std.fs.File, src: std.fs.File, n: u64) !void {
    var buf: [32 * 1024]u8 = undefined;
    var off: u64 = 0;
    while (off < n) {
        const sz = @min(buf.len, n - off);
        const nr = try src.pread(buf[0..sz], off);
        if (nr == 0) break;
        try pwriteAll(dst, buf[0..nr], off);
        off += nr;
    }
}

// ============================================================================
// Tests
// ============================================================================

fn testTempPath(comptime suffix: []const u8) []const u8 {
    return "/tmp/talon-zig-test-" ++ suffix;
}

fn testTempVlogPath(comptime suffix: []const u8) []const u8 {
    return "/tmp/talon-zig-test-" ++ suffix ++ ".vlog";
}

fn openTestDB(comptime suffix: []const u8) !*DB {
    // Clean up any leftover files
    std.fs.cwd().deleteFile(testTempPath(suffix)) catch {};
    std.fs.cwd().deleteFile(testTempVlogPath(suffix)) catch {};
    return DB.open(std.testing.allocator, testTempPath(suffix), .{ .check_invariants = true });
}

fn closeTestDB(db: *DB, comptime suffix: []const u8) void {
    db.close();
    std.fs.cwd().deleteFile(testTempPath(suffix)) catch {};
    std.fs.cwd().deleteFile(testTempVlogPath(suffix)) catch {};
}

test "get empty" {
    const db = try openTestDB("empty");
    defer closeTestDB(db, "empty");
    const v = try db.get("missing");
    if (v) |val| std.testing.allocator.free(val);
    try std.testing.expect(v == null);
}

test "set and get" {
    const db = try openTestDB("setget");
    defer closeTestDB(db, "setget");

    const b = db.newBatch();
    b.set("hello", "world");
    b.commit();
    db.closeBatch(b);

    const v = try db.get("hello");
    defer if (v) |val| std.testing.allocator.free(val);
    try std.testing.expect(v != null);
    try std.testing.expectEqualStrings("world", v.?);
}

test "delete" {
    const db = try openTestDB("delete");
    defer closeTestDB(db, "delete");

    const b = db.newBatch();
    b.set("a", "1");
    b.set("b", "2");
    b.set("c", "3");
    b.commit();
    db.closeBatch(b);

    const b2 = db.newBatch();
    b2.delete("b");
    b2.commit();
    db.closeBatch(b2);

    const va = try db.get("a");
    defer if (va) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("1", va.?);

    const vb = try db.get("b");
    if (vb) |v| std.testing.allocator.free(v);
    try std.testing.expect(vb == null);

    const vc = try db.get("c");
    defer if (vc) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("3", vc.?);
}

test "batch read-your-writes" {
    const db = try openTestDB("ryw");
    defer closeTestDB(db, "ryw");

    const b = db.newBatch();
    b.set("key", "v1");
    b.commit();
    db.closeBatch(b);

    const b2 = db.newBatch();
    b2.set("key", "v2");
    const v = try b2.get("key");
    defer if (v) |val| std.testing.allocator.free(val);
    try std.testing.expectEqualStrings("v2", v.?);
    b2.close();
    db.closeBatch(b2);
}

test "many keys" {
    const db = try openTestDB("many");
    defer closeTestDB(db, "many");

    const b = db.newBatch();
    var key_buf: [20]u8 = undefined;
    var val_buf: [20]u8 = undefined;
    const n: usize = 1000;
    for (0..n) |i| {
        const key = std.fmt.bufPrint(&key_buf, "key-{d:0>6}", .{i}) catch unreachable;
        const val = std.fmt.bufPrint(&val_buf, "val-{d:0>6}", .{i}) catch unreachable;
        b.set(key, val);
    }
    b.commit();
    db.closeBatch(b);

    for (0..n) |i| {
        const key = std.fmt.bufPrint(&key_buf, "key-{d:0>6}", .{i}) catch unreachable;
        const expected = std.fmt.bufPrint(&val_buf, "val-{d:0>6}", .{i}) catch unreachable;
        const v = try db.get(key);
        defer if (v) |val| std.testing.allocator.free(val);
        try std.testing.expect(v != null);
        try std.testing.expectEqualStrings(expected, v.?);
    }
}

test "split leaf" {
    const db = try openTestDB("split");
    defer closeTestDB(db, "split");

    const b = db.newBatch();
    var key_buf: [20]u8 = undefined;
    var val_buf: [24]u8 = undefined;
    for (0..200) |i| {
        const k = std.fmt.bufPrint(&key_buf, "key-{d:0>4}", .{i}) catch unreachable;
        const v = std.fmt.bufPrint(&val_buf, "value-{d:0>4}", .{i}) catch unreachable;
        b.set(k, v);
    }
    b.commit();
    db.closeBatch(b);

    // Verify all keys
    for (0..200) |i| {
        const k = std.fmt.bufPrint(&key_buf, "key-{d:0>4}", .{i}) catch unreachable;
        const expected = std.fmt.bufPrint(&val_buf, "value-{d:0>4}", .{i}) catch unreachable;
        const v = try db.get(k);
        defer if (v) |val| std.testing.allocator.free(val);
        try std.testing.expect(v != null);
        try std.testing.expectEqualStrings(expected, v.?);
    }
}

test "iterator" {
    const db = try openTestDB("iter");
    defer closeTestDB(db, "iter");

    const b = db.newBatch();
    var key_buf: [20]u8 = undefined;
    var val_buf: [20]u8 = undefined;
    for (0..20) |i| {
        const k = std.fmt.bufPrint(&key_buf, "k-{d:0>2}", .{i}) catch unreachable;
        const v = std.fmt.bufPrint(&val_buf, "v-{d:0>2}", .{i}) catch unreachable;
        b.set(k, v);
    }
    b.commit();
    db.closeBatch(b);

    const b2 = db.newBatch();
    var iter = b2.newIterBounded("k-05", "k-15");
    var count: usize = 0;
    if (iter.first()) {
        count += 1;
        while (iter.next()) count += 1;
    }
    iter.close();
    b2.close();
    db.closeBatch(b2);

    try std.testing.expectEqual(@as(usize, 10), count);
}

test "persistence" {
    const path = testTempPath("persist");
    const vlog_path = testTempVlogPath("persist");
    std.fs.cwd().deleteFile(path) catch {};
    std.fs.cwd().deleteFile(vlog_path) catch {};
    defer {
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};
    }

    {
        const db = try DB.open(std.testing.allocator, path, .{});
        const b = db.newBatch();
        b.set("survive", "restart");
        b.commit();
        db.closeBatch(b);
        db.close();
    }

    {
        const db = try DB.open(std.testing.allocator, path, .{});
        defer db.close();
        const v = try db.get("survive");
        defer if (v) |val| std.testing.allocator.free(val);
        try std.testing.expect(v != null);
        try std.testing.expectEqualStrings("restart", v.?);
    }
}

test "update" {
    const db = try openTestDB("update");
    defer closeTestDB(db, "update");

    const b = db.newBatch();
    b.set("key", "v1");
    b.commit();
    db.closeBatch(b);

    const b2 = db.newBatch();
    b2.set("key", "v2");
    b2.commit();
    db.closeBatch(b2);

    const v = try db.get("key");
    defer if (v) |val| std.testing.allocator.free(val);
    try std.testing.expectEqualStrings("v2", v.?);
}

test "crc64" {
    // Verify CRC64-ECMA produces deterministic results
    const a = crc64("hello world");
    const b_val = crc64("hello world");
    try std.testing.expectEqual(a, b_val);
    try std.testing.expect(a != 0);
    // Different data should produce different checksums
    try std.testing.expect(crc64("hello") != crc64("world"));
}

test "deleteRange basic" {
    const db = try openTestDB("delrange");
    defer closeTestDB(db, "delrange");

    const b = db.newBatch();
    b.set("a", "1");
    b.set("b", "2");
    b.set("c", "3");
    b.set("d", "4");
    b.set("e", "5");
    b.commit();
    db.closeBatch(b);

    const b2 = db.newBatch();
    b2.deleteRange("b", "e"); // deletes b, c, d
    b2.commit();
    db.closeBatch(b2);

    const va = try db.get("a");
    defer if (va) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("1", va.?);

    try std.testing.expect((try db.get("b")) == null);
    try std.testing.expect((try db.get("c")) == null);
    try std.testing.expect((try db.get("d")) == null);

    const ve = try db.get("e");
    defer if (ve) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("5", ve.?);
}

test "deleteRange empty range" {
    const db = try openTestDB("delrange-empty");
    defer closeTestDB(db, "delrange-empty");

    const b = db.newBatch();
    b.set("a", "1");
    b.set("z", "2");
    b.commit();
    db.closeBatch(b);

    // Range with no matching keys
    const b2 = db.newBatch();
    b2.deleteRange("m", "n");
    b2.commit();
    db.closeBatch(b2);

    const va = try db.get("a");
    defer if (va) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("1", va.?);

    const vz = try db.get("z");
    defer if (vz) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("2", vz.?);
}

test "deleteRange with point mutations in same batch" {
    const db = try openTestDB("delrange-mixed");
    defer closeTestDB(db, "delrange-mixed");

    const b = db.newBatch();
    b.set("j|001", "job1");
    b.set("j|002", "job2");
    b.set("j|003", "job3");
    b.set("jp|001", "pay1");
    b.set("jp|002", "pay2");
    b.set("rl|001|0", "idx1");
    b.set("rl|002|0", "idx2");
    b.commit();
    db.closeBatch(b);

    // Mix of point deletes + range deletes + a set (override within range)
    const b2 = db.newBatch();
    b2.delete("j|001");
    b2.delete("jp|001");
    b2.deleteRange("rl|001|", "rl|001~"); // range delete for rl|001|*
    b2.deleteRange("rl|002|", "rl|002~"); // range delete for rl|002|*
    b2.set("rl|002|0", "override"); // point set overrides range delete
    b2.commit();
    db.closeBatch(b2);

    try std.testing.expect((try db.get("j|001")) == null);
    try std.testing.expect((try db.get("jp|001")) == null);
    try std.testing.expect((try db.get("rl|001|0")) == null);

    // Point SET should win over range delete
    const v_override = try db.get("rl|002|0");
    defer if (v_override) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("override", v_override.?);

    // Unaffected keys remain
    const v2 = try db.get("j|002");
    defer if (v2) |v| std.testing.allocator.free(v);
    try std.testing.expectEqualStrings("job2", v2.?);
}

test "deleteRange bulk (Corvo purge pattern)" {
    const db = try openTestDB("delrange-bulk");
    defer closeTestDB(db, "delrange-bulk");

    var key_buf: [64]u8 = undefined;
    var val_buf: [32]u8 = undefined;

    // Populate 500 jobs with related keys
    {
        const b = db.newBatch();
        for (0..500) |i| {
            var k = std.fmt.bufPrint(&key_buf, "j|{d:0>6}", .{i}) catch unreachable;
            const v = std.fmt.bufPrint(&val_buf, "job-{d}", .{i}) catch unreachable;
            b.set(k, v);

            k = std.fmt.bufPrint(&key_buf, "jp|{d:0>6}", .{i}) catch unreachable;
            b.set(k, "payload");

            if (i % 3 == 0) {
                k = std.fmt.bufPrint(&key_buf, "rl|{d:0>6}|0", .{i}) catch unreachable;
                b.set(k, "idx");
            }
        }
        b.commit();
        db.closeBatch(b);
    }

    // Purge first 200 jobs in one batch
    {
        const b = db.newBatch();
        for (0..200) |i| {
            var k = std.fmt.bufPrint(&key_buf, "j|{d:0>6}", .{i}) catch unreachable;
            b.delete(k);

            k = std.fmt.bufPrint(&key_buf, "jp|{d:0>6}", .{i}) catch unreachable;
            b.delete(k);

            const rs = std.fmt.bufPrint(&key_buf, "rl|{d:0>6}|", .{i}) catch unreachable;
            var end_buf: [64]u8 = undefined;
            const re = std.fmt.bufPrint(&end_buf, "rl|{d:0>6}~", .{i}) catch unreachable;
            b.deleteRange(rs, re);
        }
        b.commit();
        db.closeBatch(b);
    }

    // Verify purged keys are gone
    for (0..200) |i| {
        var k = std.fmt.bufPrint(&key_buf, "j|{d:0>6}", .{i}) catch unreachable;
        try std.testing.expect((try db.get(k)) == null);

        k = std.fmt.bufPrint(&key_buf, "jp|{d:0>6}", .{i}) catch unreachable;
        try std.testing.expect((try db.get(k)) == null);

        if (i % 3 == 0) {
            k = std.fmt.bufPrint(&key_buf, "rl|{d:0>6}|0", .{i}) catch unreachable;
            try std.testing.expect((try db.get(k)) == null);
        }
    }

    // Verify surviving keys
    for (200..500) |i| {
        var k = std.fmt.bufPrint(&key_buf, "j|{d:0>6}", .{i}) catch unreachable;
        const v = try db.get(k);
        defer if (v) |val| std.testing.allocator.free(val);
        const expected = std.fmt.bufPrint(&val_buf, "job-{d}", .{i}) catch unreachable;
        try std.testing.expectEqualStrings(expected, v.?);

        if (i % 3 == 0) {
            k = std.fmt.bufPrint(&key_buf, "rl|{d:0>6}|0", .{i}) catch unreachable;
            const rv = try db.get(k);
            defer if (rv) |val| std.testing.allocator.free(val);
            try std.testing.expectEqualStrings("idx", rv.?);
        }
    }
}

// ============================================================================
// Crash-injection tests (COW integrity)
// ============================================================================

/// Flip a byte covered by the page checksum (outside the [16..24] checksum
/// field), simulating a torn/bit-rotted page while the DB is closed.
fn crashCorruptPage(path: []const u8, page_size: usize, id: u64) !void {
    const f = try std.fs.cwd().openFile(path, .{ .mode = .read_write });
    defer f.close();
    const off: u64 = id * @as(u64, @intCast(page_size)) + page_size / 2;
    var b: [1]u8 = undefined;
    try preadAll(f, &b, off);
    b[0] ^= 0xFF;
    try pwriteAll(f, &b, off);
}

/// Corrupt a meta slot (flip a byte in its CRC'd region) so decodeMeta rejects it.
fn crashCorruptMeta(path: []const u8, page_size: usize, slot: usize) !void {
    const f = try std.fs.cwd().openFile(path, .{ .mode = .read_write });
    defer f.close();
    const off: u64 = @as(u64, @intCast(slot * page_size)) + 20;
    var b: [1]u8 = undefined;
    try preadAll(f, &b, off);
    b[0] ^= 0xFF;
    try pwriteAll(f, &b, off);
}

/// Read the newest committed meta directly from the file's two slots.
fn crashNewestMeta(path: []const u8, page_size: usize) !Meta {
    const f = try std.fs.cwd().openFile(path, .{});
    defer f.close();
    var b0: [meta_size]u8 = undefined;
    var b1: [meta_size]u8 = undefined;
    try preadAll(f, &b0, 0);
    try preadAll(f, &b1, @intCast(page_size));
    const m0 = decodeMeta(&b0);
    const m1 = decodeMeta(&b1);
    if (m0) |a| {
        if (m1) |b| return if (b.tx_id > a.tx_id) b else a;
        return a;
    }
    return m1.?;
}

test "crash: torn newest root falls back to previous snapshot" {
    const path = testTempPath("crash-fallback");
    const vlog_path = testTempVlogPath("crash-fallback");
    std.fs.cwd().deleteFile(path) catch {};
    std.fs.cwd().deleteFile(vlog_path) catch {};
    defer {
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};
    }

    // Two committed snapshots: S1 {A=1, keep=x} then S2 overwrites A=2. Under COW
    // the S2 commit allocates a fresh root, leaving S1's root + pages intact.
    {
        const db = try DB.open(std.testing.allocator, path, .{});
        const b = db.newBatch();
        b.set("A", "1");
        b.set("keep", "x");
        b.commit();
        db.closeBatch(b);

        const b2 = db.newBatch();
        b2.set("A", "2");
        b2.commit();
        db.closeBatch(b2);
        db.close();
    }

    // Simulate power loss: the newest meta persisted but its new root page did
    // not (torn). recoverMeta must fall back to S1, not surface a hybrid tree.
    const m = try crashNewestMeta(path, default_page_size);
    try crashCorruptPage(path, default_page_size, m.root);

    {
        const db = try DB.open(std.testing.allocator, path, .{ .check_invariants = true });
        defer db.close();

        db.checkInvariants(); // valid tree, no torn hybrid

        const va = try db.get("A");
        defer if (va) |v| std.testing.allocator.free(v);
        try std.testing.expectEqualStrings("1", va.?); // reverted to S1, not "2"

        const vk = try db.get("keep");
        defer if (vk) |v| std.testing.allocator.free(v);
        try std.testing.expectEqualStrings("x", vk.?);
    }
}

test "crash: bit-rot on a committed page is detected on read, never garbage" {
    const path = testTempPath("crash-bitrot");
    const vlog_path = testTempVlogPath("crash-bitrot");
    std.fs.cwd().deleteFile(path) catch {};
    std.fs.cwd().deleteFile(vlog_path) catch {};
    defer {
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};
    }

    // Build a multi-level tree so the root is internal and leaves are distinct.
    var key_buf: [24]u8 = undefined;
    {
        const db = try DB.open(std.testing.allocator, path, .{});
        const b = db.newBatch();
        for (0..1500) |i| {
            const k = std.fmt.bufPrint(&key_buf, "key-{d:0>6}", .{i}) catch unreachable;
            b.set(k, "value-payload-padding");
        }
        b.commit();
        db.closeBatch(b);
        db.close();
    }

    // Corrupt every page under the root (all leaves/inner pages), leaving the
    // meta slots and the root page itself intact.
    const m = try crashNewestMeta(path, default_page_size);
    try std.testing.expect(m.root >= 2);
    var id: u64 = 2;
    while (id < m.page_count) : (id += 1) {
        if (id == m.root) continue;
        try crashCorruptPage(path, default_page_size, id);
    }

    {
        // Opens (root checksum still valid) — must NOT wipe the file.
        const db = try DB.open(std.testing.allocator, path, .{});
        defer db.close();
        try std.testing.expectEqual(m.tx_id, db.stats().tx_id);

        // Every descent hits a corrupt page → error.PageCorrupt, never a wrong
        // value and never a silent not-found.
        for (0..20) |i| {
            const k = std.fmt.bufPrint(&key_buf, "key-{d:0>6}", .{i * 70}) catch unreachable;
            try std.testing.expectError(error.PageCorrupt, db.get(k));
        }
    }
}

test "crash: both metas corrupt returns error.Corrupt, never reinitializes" {
    const path = testTempPath("crash-nowipe");
    const vlog_path = testTempVlogPath("crash-nowipe");
    std.fs.cwd().deleteFile(path) catch {};
    std.fs.cwd().deleteFile(vlog_path) catch {};
    defer {
        std.fs.cwd().deleteFile(path) catch {};
        std.fs.cwd().deleteFile(vlog_path) catch {};
    }

    {
        const db = try DB.open(std.testing.allocator, path, .{});
        const b = db.newBatch();
        b.set("precious", "data");
        b.commit();
        db.closeBatch(b);
        db.close();
    }

    // Wreck both meta slots. An existing file with no valid meta must error, not
    // be silently re-initialized (which would destroy "precious").
    try crashCorruptMeta(path, default_page_size, 0);
    try crashCorruptMeta(path, default_page_size, 1);

    try std.testing.expectError(error.Corrupt, DB.open(std.testing.allocator, path, .{}));
}
