# talon

A purpose-built B+ tree storage engine for Raft-backed systems. Provides sorted key-value storage with efficient point reads and prefix scans, designed for single-writer workloads where Raft handles durability.

## Why talon exists

General-purpose storage engines (Pebble, bbolt, BadgerDB) carry complexity that's unnecessary when Raft is the log:

- **No WAL** — Raft is the write-ahead log. Replaying the Raft log recovers state.
- **No LSM compaction** — A B+ tree gives predictable latency without background compaction stalls.
- **No MVCC** — The FSM is single-threaded. One writer, multiple readers via `sync.RWMutex`.
- **No bloom filters** — Point reads go straight to the leaf via the tree index.

The result is ~2700 lines of Go with zero dependencies. The entire read path is zero-alloc through mmap. Writes do 12 allocations per insert.

## Benchmarks

11th Gen Intel i7-11850H, Go 1.23, Linux. 3 runs, median:

```
goos: linux
goarch: amd64
cpu: 11th Gen Intel(R) Core(TM) i7-11850H @ 2.50GHz

BenchmarkInsert-16            9,501 ns/op    17,119 B/op    13 allocs/op    ~105K ops/sec
BenchmarkBatchInsert100-16   70,503 ns/op    73,700 B/op   619 allocs/op   ~1.4M keys/sec
BenchmarkGet-16                 882 ns/op        40 B/op     2 allocs/op   ~1.1M ops/sec
BenchmarkIterator-16          4,831 ns/op     5,652 B/op    11 allocs/op    ~48 ns/key
```

- **Single insert**: full Batch lifecycle — Set, sort, deduplicate, tree walk, leaf decode, insert, encode, page write, meta write
- **Batch insert (100 keys)**: amortizes tree walk and meta write; groups mutations by leaf page via mmap — parse once, encode once per leaf
- **Get**: zero-alloc mmap path with binary search on raw leaf bytes; the 2 allocs are the returned value copy and `fmt.Sprintf` in the benchmark harness
- **Iterator (100 keys)**: zero-copy mmap iterator over committed data; reads keys and values directly from mmap'd leaf pages without copying

## How it works

### File layout

A talon database is two files: a **tree file** (B+ tree pages) and a **value log** (large values).

```
tree file:
┌──────────┬──────────┬──────────┬──────────┬───┐
│  meta 0  │  meta 1  │ root/leaf│  page 3  │...│
│ (page 0) │ (page 1) │ (page 2) │          │   │
└──────────┴──────────┴──────────┴──────────┴───┘
     4KB        4KB        4KB        4KB

value log:
┌────────────────┬──────────────┬──────────────┬───┐
│   header 16B   │  [len][data] │  [len][data] │...│
│  "TVLG" + ver  │   entry 0    │   entry 1    │   │
└────────────────┴──────────────┴──────────────┴───┘
```

**Meta pages** are double-buffered (pages 0 and 1). Each commit writes to the alternate slot (`txID % 2`). On recovery, the page with the higher valid checksum wins. This gives atomic commits without a WAL.

**Leaf pages** store sorted key-value cells:
```
[key_len:2][val_len:2][key_data...][val_data...]
```

Values larger than `InlineThreshold` (default 1024 bytes) are stored in the append-only value log. The leaf cell stores a 12-byte pointer instead:
```
[key_len:2][0xFFFE:2][key_data...][vlog_offset:8][vlog_length:4]
```

**Internal pages** store separator keys and child pointers:
```
[child_pgid:8][key_len:2][key_data...]
```
The rightmost child has a zero-length key.

### Read path (zero-alloc)

`Get` walks the tree using raw mmap'd bytes — no page decoding, no allocations:

1. Read page flags from mmap to determine page type
2. **Internal pages**: linear scan on raw bytes to find the child pointer (30-60 cells, faster than binary search + decode overhead)
3. **Leaf pages**: build a stack-allocated `[512]uint16` offset table, binary search for the key, copy the value out

The only allocation is the returned value copy (to avoid aliasing mmap'd memory). When mmap is unavailable (e.g. `FaultFS`), `Get` falls back to an allocating pread path automatically.

### Write path

`Batch` buffers mutations in memory. `Commit` applies them atomically:

1. Sort and deduplicate mutations (incremental — only new writes since last sort are sorted and merged)
2. Route large values to the value log
3. **Single mutation fast path**: walk tree via raw mmap (zero-alloc traversal), only decode the target leaf page, insert, encode, write
4. **Bulk path**: walk internal nodes via mmap (`searchInternalRawIdx`), compute leaf bounds from raw bytes (`rawInternalCellKey`), only decode leaf pages. Group sorted mutations by leaf — parse once, encode once, write once. Parent pages decoded lazily only if a split propagates up.
5. Split overflowing pages upward (deferred parent writes prevent writing pages that will immediately overflow)
6. Write meta page to alternate slot with incremented `txID`

Batch read-your-writes:
- `Get` uses a two-phase lookup: reverse linear scan on the unsorted tail (writes since last sort, typically 5-10 entries), then O(log n) binary search on the sorted cache. No re-sort triggered.
- `NewIter` on a clean batch (no writes) goes directly to the zero-copy tree iterator
- `NewIter` on a dirty batch triggers incremental sort (only new writes), then slices by range bounds

Write-path optimizations:
- Tree walk uses `readPageRaw` (mmap) instead of allocating `*page` structs for internal nodes
- Ancestor bounds computed from raw mmap bytes — no `parseInternalCells` allocation
- Reusable encode buffer (`encodeBuf`) eliminates per-write page encoding allocations
- Reusable `[]leafCell` slice (`parseLeafCellsMut`) for write-path cell parsing
- `decodePage` aliases the read buffer instead of copying `cellData`
- Bounds checks are inline `if/panic` instead of `assert(cond, fmt, args...any)` to avoid Go's variadic interface boxing

Batch allocation optimizations:
- Arena allocator (`arenaAlloc`) copies keys/values into a single growing byte buffer, amortizing many small allocations into fewer large ones (4KB minimum, 2x growth)
- Incremental sort: `ensureSorted` tracks `sortedAt` — only new writes are sorted and merged with the existing sorted cache (O(k log k + n) instead of O(n log n) full re-sort)
- Reusable merge buffer (`mergeBuf`) for incremental sort merges

### Concurrency

- Readers (`Get`, iterators) hold `sync.RWMutex.RLock` — multiple concurrent readers allowed
- Writers (`Batch.Commit`) hold `sync.RWMutex.Lock` — single writer, exclusive
- Iterator holds `RLock` for its entire lifetime (from `NewIter` to `Close`)
- Write-path buffer reuse (`encodeBuf`, `leafCellBuf`) is safe because writes are serialized under the exclusive lock

### Snapshots

`Checkpoint` copies the tree file and value log to a directory (only active pages, not pre-allocated space). `Restore` atomically replaces the current state from a snapshot. Both hold the exclusive lock. Designed for Raft snapshot install/restore.

### Virtual filesystem

All I/O goes through the `FS` and `File` interfaces (modeled after Pebble's `vfs.FS`). Production uses `DefaultFS` wrapping `os.*`. Simulators inject faults via a custom `FaultFS` — no special casing in talon's core.

```go
type FS interface {
    Open(name string, flag int, perm os.FileMode) (File, error)
    Remove(name string) error
    Rename(old, new string) error
    Stat(name string) (os.FileInfo, error)
    MkdirAll(name string, perm os.FileMode) error
}

type File interface {
    io.ReaderAt
    io.WriterAt
    Truncate(size int64) error
    Stat() (os.FileInfo, error)
    Sync() error
    Close() error
}
```

When the underlying `File` is an `*os.File`, talon uses mmap for zero-alloc reads. Non-OS files (e.g. `FaultFS`) skip mmap and fall back to `ReadAt` automatically.

## API

```go
// Open or create a database.
db, err := talon.Open("/path/to/db", &talon.Options{
    PageSize:        4096,   // page size (power of 2, >= 4096)
    InlineThreshold: 1024,   // values larger than this go to value log
    GrowBytes:       64<<20, // grow file in 64MB chunks
    CheckInvariants: false,  // enable for testing
    FS:              nil,    // nil = DefaultFS (wraps os.*)
})
defer db.Close()

// Point read (concurrent-safe).
val := db.Get([]byte("key"))

// Write batch (atomic commit).
b := db.NewBatch()
b.Set([]byte("key"), []byte("value"))
b.Delete([]byte("old-key"))
b.DeleteRange([]byte("prefix-a"), []byte("prefix-b"))
b.Commit()

// Read-your-writes within a batch.
b2 := db.NewBatch()
b2.Set([]byte("k"), []byte("v"))
v := b2.Get([]byte("k")) // returns "v"
b2.Commit()

// Range iteration (merge iterator sees batch + tree).
b3 := db.NewBatch()
iter := b3.NewIter([]byte("start"), []byte("end")) // [start, end)
for iter.First(); iter.Valid(); iter.Next() {
    fmt.Printf("%s = %s\n", iter.Key(), iter.Value())
}
iter.Close()
b3.Close()

// Raft snapshots.
db.Checkpoint("/path/to/snapshot")
db.Restore("/path/to/snapshot")
```

## Design constraints

These are intentional:

- **No concurrent writers** — Raft FSM apply is single-threaded
- **No WAL** — Raft log is the WAL
- **No online value log GC** — dead entries reclaimed during Raft snapshot compaction
- **No page merge on underflow** — pages can become sparse after deletes but remain allocated (TODO)
- **No freelist** — deleted pages are not yet recycled (TODO)
- **Max key size 512 bytes** — keys beyond this are a bug in the application
- **Max tree depth 8** — with ~56-way branching, supports >10^13 keys

## Invariant checking

Enable `CheckInvariants: true` in tests and simulation. After every `Batch.Commit`, this walks the entire tree verifying:

- Keys are sorted within each page
- Keys respect parent separator bounds
- Internal page structure (cell counts, rightmost child sentinel)
- Leaf chain ordering (cross-page key monotonicity)
- No page cycles

This is the [TigerStyle](https://tigerbeetle.com/blog/2023-10-12-tigerstyle/) approach: assertions that verify invariants catch bugs at the source rather than letting them propagate into silent corruption.
