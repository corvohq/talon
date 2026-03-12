# talon-zig

A purpose-built B+ tree storage engine written in Zig. Designed as the embedded storage layer for [Corvo](https://corvohq.com), a highly scalable job system.

Zero-alloc read path through mmap. Single writer with concurrent readers. No WAL, no LSM compaction, no MVCC, no bloom filters. Optional io_uring-backed fdatasync for single-node durability.

Built with [TigerStyle](https://github.com/tigerbeetle/tigerbeetle/blob/main/docs/TIGER_STYLE.md): assertions at every mutation boundary, fixed-size buffers, pre-allocated pools, no heap allocation on hot paths.

## Features

- **B+ tree** with slotted-page leaf format and in-place raw inserts
- **mmap reads** — zero-copy, zero-allocation point lookups and scans
- **Value log** — large values stored separately, keeping tree pages compact
- **Batch API** — atomic multi-key mutations with read-your-writes
- **Range iterators** — bounded and unbounded scans in sorted key order
- **Range deletes** — efficient bulk deletion by key range
- **Checkpoint/restore** — snapshot the database to a directory
- **io_uring sync** — optional durable commits via parallel fdatasync (Linux)
- **Batch pool** — pre-allocated batch objects, no malloc/free per transaction
- **CRC64-ECMA checksums** — double-buffered meta pages for crash consistency

## Usage

```zig
const talon = @import("talon");

// Open (sync: false for replicated setups, true for single-node durability)
const db = try talon.DB.open(allocator, "/tmp/my.db", .{});
defer db.close();

// Write
const batch = db.newBatch();
batch.set("user:1", "{\"name\": \"alice\"}");
batch.set("user:2", "{\"name\": \"bob\"}");
batch.commit();
db.closeBatch(batch);

// Read (zero-alloc into caller's buffer)
var buf: [4096]u8 = undefined;
if (db.getInto("user:1", &buf)) |value| {
    // value is a slice of buf
}

// Scan
const b = db.newBatch();
var iter = b.newIterBounded("user:1", "user:9");
if (iter.first()) {
    while (true) {
        const k = iter.key();
        const v = iter.value();
        // process k, v
        if (!iter.next()) break;
    }
}
iter.close();
db.closeBatch(b);
```

## As a dependency

Add to your `build.zig.zon`:

```zig
.dependencies = .{
    .talon = .{ .path = "../talon-zig" },
},
```

Then in `build.zig`:

```zig
const talon_dep = b.dependency("talon", .{ .target = target, .optimize = optimize });
exe.root_module.addImport("talon", talon_dep.module("talon"));
```

## Options

```zig
const db = try talon.DB.open(allocator, path, .{
    .page_size = 4096,           // B+ tree page size (must be power of 2, >= 4096)
    .inline_threshold = 1024,    // values larger than this go to the value log
    .grow_bytes = 64 * 1024 * 1024, // file growth increment
    .sync = false,               // io_uring fdatasync on every commit
    .check_invariants = false,   // enable TigerStyle runtime invariant checks
});
```

**`sync: false`** (default) — no fdatasync. Relies on replication for durability. Use this when a replication protocol (primary-backup, Raft, etc.) guarantees that acknowledged writes survive node failure.

**`sync: true`** — fdatasync via io_uring on every commit. Data pages and value log are synced before the meta page (commit point), then the meta page is synced. Guarantees crash consistency on a single node at the cost of write throughput.

## Benchmarks

Run with `zig build bench`. All benchmarks use ReleaseFast and `c_allocator`.

### sync: false (no durability, replicated setup)

| Benchmark | ops | ns/op | ops/sec |
|---|---|---|---|
| Insert (single-key commits) | 50,000 | 1,810 | **552,454** |
| BatchInsert100 (100 keys/commit) | 100,000 | 243 | **4,107,569** |
| Get (point lookups) | 500,000 | 182 | **5,476,260** |
| Scan (100-key range) | 10,000 | 773 | **1,292,107** |
| ApplyPipeline (64 mixed ops/commit) | 500 | 187,339 | **5,337** |

### sync: true (io_uring fdatasync, single-node durable)

| Benchmark | ops | ns/op | ops/sec |
|---|---|---|---|
| Insert (single-key commits) | 5,000 | 9,442,023 | **105** |
| BatchInsert100 (100 keys/commit) | 20,000 | 154,286 | **6,481** |
| ApplyPipeline (64 mixed ops/commit) | 100 | 16,243,964 | **61** |

The ~4,000x difference between sync modes reflects the cost of fdatasync (~4-10ms per call depending on hardware). This is consistent with other storage engines — SQLite, LMDB, BoltDB all show similar per-commit sync overhead. Batching amortizes the cost: 100 keys per batch brings the gap down to ~600x.

### vs talon-go

| Benchmark | talon-zig | talon-go | Speedup |
|---|---|---|---|
| Insert | 552K ops/s | 67K ops/s | **8.2x** |
| BatchInsert100 | 4.1M keys/s | 1.3M keys/s | **3.2x** |
| Get | 5.5M ops/s | 3.6M ops/s | **1.5x** |
| Scan | 1.3M ops/s | 220K ops/s | **5.9x** |
| ApplyPipeline | 5.3K batch/s | 2.7K batch/s | **2.0x** |

## Architecture

```
┌──────────────────────────────────────┐
│              DB (public API)         │
│  open · close · get · newBatch       │
│  checkpoint · restore · stats        │
├──────────────────────────────────────┤
│         Batch (transactions)         │
│  set · delete · deleteRange          │
│  get · getInto · commit              │
│  newIter · newIterBounded            │
├──────────┬───────────────────────────┤
│  BTree   │      ValueLog             │
│  mmap    │   large values            │
│  pwrite  │   append-only             │
├──────────┴───────────────────────────┤
│          DbFile (storage)            │
│  mmap read · pwrite · grow           │
│  double-buffered meta pages          │
│  io_uring fdatasync (optional)       │
└──────────────────────────────────────┘
```

**Page format**: 16-byte header (flags, count, cell_data_used, next pointer) + cell data growing from the front + slot directory (u16 offsets) growing from the back. Binary search over the slot directory for O(log n) lookups within a page.

**Commit protocol** (sync: true):
1. pwrite dirty data pages + append to value log
2. io_uring: parallel fdatasync data file + vlog (one syscall)
3. pwrite meta page (commit point, alternating slots 0/1)
4. io_uring: fdatasync data file

**Reads**: Tree traversal through mmap'd pages. No syscalls, no copies, no allocation. Internal nodes searched via binary search over slot directory, leaf cells decoded in-place from raw bytes.

## Testing

```sh
# Unit tests
zig build test

# Randomized simulator with shadow map verification
# Usage: zig build sim -- [duration_secs] [seed]
zig build sim -- 30 42

# Benchmarks (always ReleaseFast)
zig build bench
```

The simulator exercises all code paths: set, delete, delete-range, get, iterator scans, batch read-your-writes, same-key overwrites, checkpoint/restore, and invariant checking after every batch.

## License

MIT
