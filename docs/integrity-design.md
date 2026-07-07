# Talon Integrity Design — COW + checksums + recovery

Goal: after any crash, an opened DB is a *valid* tree at the last (or
next-to-last) committed transaction — never a torn hybrid — even with fsync
off. Per-commit fsync stays an opt-in tunable; integrity does not depend on it.

This is what makes corvo's "a node can die and we keep the data" real:
replication reads each node's local store, so a node that recovers with a
corrupt B-tree poisons the cluster.

## What's already in place (verified in src/talon.zig)

- **Dual-slot meta, CRC64'd, tx_id-arbitrated** (`readMetaPages`, `decodeMeta`,
  `encodeMetaInto`). Slots at offset 0 and `page_size`; the higher valid tx_id
  wins. This is already a correct atomic commit point.
- **`allocPage` is append-only** (`meta.page_count += 1`, never reuses). New
  pages are always fresh — so COW only needs to *route modifications through
  new pages* and path-copy up to the root.
- **fsync ordering is already correct**: commit does data/vlog sync → meta
  write → meta sync (gated on `opts.sync`).
- **CRC64 helper exists** (`crc64`).

## What's missing (the corruption path)

- `writePage(id, buf)` overwrites committed pages **in place**. A torn write or
  a mid-split crash corrupts the *old* snapshot, so the dual-meta fallback is
  useless (the old meta points at the same, now-overwritten, pages).
- **No page checksums** — only the 64-byte meta is CRC'd. Data/leaf/internal
  pages and vlog entries are unprotected: corruption surfaces as garbage, a
  panic, or a silent "not found".
- **Freelist is dead** — `Meta.freelist` is written/read but never allocated
  from or freed to; the file grows with total bytes ever written.

## Page header (16 bytes today, fully packed)

`[0..2] flags` · `[2..4] count` · `[4..8] cell_data_used` · `[8..16] next`.
No spare bytes → adding a checksum requires growing `page_header_size` to 24
(`[16..24] checksum:u64`). Every offset derives from the `page_header_size`
constant, so the change propagates; cell capacity shrinks 8 bytes. On-disk
format changes — fine (no users yet), and it's a new tag.

---

## Milestone 1 — COW + checksums + recovery (the integrity floor)

### 1. Page checksums
- `page_header_size` 16 → 24; add `checksum:u64` at `[16..24]`.
- Compute `crc64` over the full page with the checksum field zeroed, in the
  single page-serialization path (`encodePageInto` / `writePageEncoded` /
  `writePage`). Set before every `pwrite`.
- Verify in `readPageRaw` / `decodePage`; on mismatch return
  `error.PageCorrupt` (never panic, never return garbage).

### 2. Copy-on-write (path copying)
Core rule: a page belonging to the committed tree (id < `page_count` at txn
start) is never modified in place. To modify it: `allocPage()` a new page,
write the new content there, and update its parent to point at the new id —
which copies the parent too, cascading to a new root.

- Track `txn_start_page_count` when a `Batch.commit` begins its tree work.
  A page id `>= txn_start_page_count` was allocated *this* txn and may be
  written in place (not yet committed). Anything below must be COW'd on first
  modification, with an `old_id → new_id` remap for the walk.
- Convert `bulkInsert` / `tryInsertRaw` / `splitLeaf` / `splitUpward` from
  in-place mutation to path-copying: the walk down records the parent chain;
  the first modification at each level clones that node to a new page and
  rewrites the parent slot to the new child id.
- The new root id is written into the meta at commit. The old root + its pages
  remain intact for the previous meta (this is what makes fallback work).
- Freed pages (the old copies) are just *leaked* in M1 — recorded for M2 but
  not reused. No regression: the file already grows unbounded today.

### 3. Recovery
- On open, `readMetaPages` already picks the higher valid tx_id. Extend: verify
  the chosen meta's **root page checksum**; if bad, fall back to the other meta.
- Deeper corruption (a leaf) is caught on read via checksums → `error.PageCorrupt`
  to the caller instead of garbage. With COW intact, the previous meta is a
  clean snapshot to fall back to at open time.
- **Never `initNew()` over an existing-but-unreadable file.** Today a
  both-meta-CRC-fail path silently re-inits (wipes) the DB — change to return
  `error.Corrupt`.

### Crash-safety argument (M1, sync off)
- **Process crash** (panic/OOM/kill): page cache survives → all pages + the new
  meta reach the kernel; reopen sees the new committed tree. Zero loss.
- **Power loss**: writeback may have persisted the meta but not every new page.
  On reopen, the new root (or a page under it) fails its checksum → fall back to
  the previous meta, whose pages are intact (COW never overwrote them). Lose the
  last txn(s), stay valid. The cluster re-supplies the lost writes.

---

## Milestone 2 — freelist reclamation (2-txn retention)

Without this, M1 is crash-safe but the file grows forever.

- `Meta.freelist` → head of a linked list of *freelist pages* (each: array of
  freed page ids + `next`), grouped by the txn that freed them.
- COW-freed pages from txn N are recorded under N. A page becomes reusable once
  the committed meta has advanced ≥ 2 txns past N **and** no live reader
  references a snapshot ≤ N (track the oldest open reader's tx_id). The ≥2 gap
  guarantees the previous committed snapshot (used by recovery) still owns its
  pages.
- `allocPage`: pop a reclaimable free page first, else append.

## Milestone 3 — fsync opt-in polish

- Replace the `sync: bool` with `sync = none | fdatasync | fsync`.
- macOS: use `fcntl(F_FULLFSYNC)` in the sync path (plain `fsync` doesn't flush
  the drive cache).
- Optional group-commit/batched fsync when sync is on.

---

## Test strategy (sim.zig has ZERO crash testing today)

- Add reopen-after-crash cycles: after committed txns, simulate a crash by
  (a) dropping un-fsynced writes and (b) torn-writing a random in-flight page,
  then reopen and assert: valid tree, content == last committed (or previous)
  snapshot, never corrupt/garbage.
- Torn-write / bit-rot injection on a committed page → checksum detects →
  `error.PageCorrupt`, recovery falls back at open.
- Keep the existing shadow-map property test; run it across crash/reopen cycles.

## Rollout (tag per milestone)

Each milestone: implement on this branch, green talon `zig build test` + the new
crash sim, tag talon (e.g. v0.4.0), then bump corvo's `build.zig.zon` talon URL
+ hash and re-run corvo's full suite.
