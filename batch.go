package talon

import (
	"bytes"
	"fmt"
	"slices"
)

// Batch buffers mutations in memory and applies them atomically on Commit.
// Reads see buffered writes (read-your-writes within a batch).
//
// A Batch must not be used after Commit or Close.
type Batch struct {
	db           *DB
	writes       []mutation
	deleteRanges []keyRange
	committed    bool

	// Cached sorted+deduped writes. Built lazily on first NewIter/Get.
	// sortedAt tracks how many writes were incorporated into the sorted
	// cache; new writes beyond that index are sorted and merged
	// incrementally rather than re-sorting the entire slice.
	sorted   []mutation
	sortedAt int // number of writes incorporated into sorted
	// mergeBuf is a reusable buffer for sorting new writes.
	mergeBuf []mutation
	// mergeOut is a reusable buffer for merge output, swapped with sorted.
	mergeOut []mutation
	// arena is a contiguous byte buffer for key/value copies.
	// Reduces per-mutation heap allocations to a single growing buffer.
	arena []byte
}

type mutation struct {
	key     []byte
	value   []byte // nil = delete
	isVlog  bool
	vlogOff uint64
	vlogLen uint32
}

type keyRange struct {
	start []byte
	end   []byte
}

// ensureSorted builds the sorted+deduped cache incrementally.
//
// On the first call, all writes are sorted. On subsequent calls, only the
// new writes (appended since the last sort) are sorted and merged into the
// existing sorted slice. This turns the common apply pattern (write a few
// keys, iterate, write a few more, iterate again) from O(n² log n) to
// O(k log k + n) where k is the number of new writes.
func (b *Batch) ensureSorted() {
	if b.sortedAt == len(b.writes) {
		return // already up to date
	}

	cmpMut := func(a, b mutation) int {
		return bytes.Compare(a.key, b.key)
	}

	if b.sortedAt == 0 {
		// First sort: copy everything, sort, dedup.
		// Reuse sorted buffer if large enough.
		n := len(b.writes)
		if cap(b.sorted) >= n {
			b.sorted = b.sorted[:n]
		} else {
			b.sorted = make([]mutation, n)
		}
		copy(b.sorted, b.writes)
		slices.SortStableFunc(b.sorted, cmpMut)
		b.sorted = dedupMutations(b.sorted)
		b.sortedAt = len(b.writes)
		return
	}

	// Incremental: sort only new writes, then merge with double-buffering.
	newCount := len(b.writes) - b.sortedAt
	if cap(b.mergeBuf) >= newCount {
		b.mergeBuf = b.mergeBuf[:newCount]
	} else {
		b.mergeBuf = make([]mutation, newCount)
	}
	copy(b.mergeBuf, b.writes[b.sortedAt:])
	slices.SortStableFunc(b.mergeBuf, cmpMut)
	b.mergeBuf = dedupMutations(b.mergeBuf)

	// Forward merge sorted (old) + mergeBuf (new writes).
	// Reuse mergeOut buffer to avoid allocation; swap with sorted after merge.
	oldSorted := b.sorted
	newWrites := b.mergeBuf
	mergedLen := len(oldSorted) + len(newWrites)

	if cap(b.mergeOut) >= mergedLen {
		b.mergeOut = b.mergeOut[:0]
	} else {
		b.mergeOut = make([]mutation, 0, mergedLen)
	}

	i, j := 0, 0
	for i < len(oldSorted) && j < len(newWrites) {
		cmp := bytes.Compare(oldSorted[i].key, newWrites[j].key)
		if cmp < 0 {
			b.mergeOut = append(b.mergeOut, oldSorted[i])
			i++
		} else if cmp > 0 {
			b.mergeOut = append(b.mergeOut, newWrites[j])
			j++
		} else {
			b.mergeOut = append(b.mergeOut, newWrites[j]) // new write wins
			i++
			j++
		}
	}
	b.mergeOut = append(b.mergeOut, oldSorted[i:]...)
	b.mergeOut = append(b.mergeOut, newWrites[j:]...)

	// Swap: mergeOut becomes sorted, old sorted becomes next mergeOut.
	b.sorted, b.mergeOut = b.mergeOut, b.sorted
	b.sortedAt = len(b.writes)
}

// dedupMutations removes duplicate keys from a sorted slice,
// keeping the last occurrence (last write wins).
func dedupMutations(s []mutation) []mutation {
	if len(s) <= 1 {
		return s
	}
	deduped := s[:0]
	for i, m := range s {
		if i > 0 && bytes.Equal(s[i-1].key, m.key) {
			deduped[len(deduped)-1] = m
		} else {
			deduped = append(deduped, m)
		}
	}
	return deduped
}

// sortedSearch returns the index of key in the sorted cache using binary search.
// Returns the index where key would be inserted if not found.
func (b *Batch) sortedSearch(key []byte) int {
	lo, hi := 0, len(b.sorted)
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(b.sorted[mid].key, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// Get returns the value for key. Checks the batch buffer first,
// then falls through to the underlying tree.
//
// Uses a two-phase strategy: first checks the unsorted tail (writes since
// last sort) with reverse linear scan, then checks the sorted cache with
// binary search. This avoids triggering a re-sort on every Get while
// keeping lookup fast for large batches.
//
// The returned slice is valid until Commit or Close. It may alias internal
// batch memory (arena) — callers must copy if they need to retain it.
func (b *Batch) Get(key []byte) []byte {
	if b.committed {
		panic("talon: batch: Get called after Commit")
	}

	// Check delete ranges first.
	for _, r := range b.deleteRanges {
		if bytes.Compare(key, r.start) >= 0 && bytes.Compare(key, r.end) < 0 {
			// Check if there's a subsequent write that overrides the delete range.
			for i := len(b.writes) - 1; i >= 0; i-- {
				if bytes.Equal(b.writes[i].key, key) {
					if b.writes[i].value == nil {
						return nil // explicitly deleted after range delete
					}
					return b.writes[i].value
				}
			}
			return nil // deleted by range
		}
	}

	if len(b.writes) == 0 {
		return b.db.Get(key)
	}

	// Phase 1: Check unsorted tail (writes since last sort) with reverse scan.
	// This is typically 5-10 entries (one job operation's writes).
	for i := len(b.writes) - 1; i >= b.sortedAt; i-- {
		if bytes.Equal(b.writes[i].key, key) {
			if b.writes[i].value == nil {
				return nil
			}
			return b.writes[i].value
		}
	}

	// Phase 2: Check sorted cache with binary search (if it exists).
	if len(b.sorted) > 0 {
		idx := b.sortedSearch(key)
		if idx < len(b.sorted) && bytes.Equal(b.sorted[idx].key, key) {
			if b.sorted[idx].value == nil {
				return nil
			}
			return b.sorted[idx].value
		}
	} else if b.sortedAt > 0 {
		// No sorted cache but sortedAt > 0 shouldn't happen, fall through.
		// Scan all writes as fallback.
		for i := b.sortedAt - 1; i >= 0; i-- {
			if bytes.Equal(b.writes[i].key, key) {
				if b.writes[i].value == nil {
					return nil
				}
				return b.writes[i].value
			}
		}
	}

	return b.db.Get(key)
}

// DirectGet reads the value for key directly from the committed tree,
// bypassing the batch overlay entirely. Use this when the key is known
// to NOT have been written in the current batch (e.g., reading a job
// header that was written by a previous, already-committed batch).
//
// This avoids the O(k) unsorted tail scan and O(log n) sorted cache
// lookup that Batch.Get performs on every call.
func (b *Batch) DirectGet(key []byte) []byte {
	if b.committed {
		panic("talon: batch: DirectGet called after Commit")
	}
	return b.db.Get(key)
}

// Set adds a key-value pair to the batch buffer.
func (b *Batch) Set(key, value []byte) {
	if b.committed {
		panic("talon: batch: Set called after Commit")
	}
	if len(key) == 0 {
		panic("talon: batch: empty key")
	}
	if len(key) > maxKeySize {
		panic(fmt.Sprintf("talon: batch: key too large: %d", len(key)))
	}

	// Normalize nil to empty: nil value is the delete sentinel in mutations,
	// so Set must always store a non-nil value to distinguish from Delete.
	v := b.arenaAlloc(value)
	if v == nil {
		v = []byte{}
	}

	b.writes = append(b.writes, mutation{
		key:   b.arenaAlloc(key),
		value: v,
	})
}

// Delete marks a key for deletion in the batch buffer.
func (b *Batch) Delete(key []byte) {
	if b.committed {
		panic("talon: batch: Delete called after Commit")
	}
	b.writes = append(b.writes, mutation{
		key:   b.arenaAlloc(key),
		value: nil, // nil = delete
	})
}

// DeleteRange marks all keys in [start, end) for deletion.
func (b *Batch) DeleteRange(start, end []byte) {
	if b.committed {
		panic("talon: batch: DeleteRange called after Commit")
	}
	b.deleteRanges = append(b.deleteRanges, keyRange{
		start: b.arenaAlloc(start),
		end:   b.arenaAlloc(end),
	})
	b.sortedAt = 0 // delete ranges invalidate the entire sort cache
}

// NewIter returns an iterator over the batch buffer merged with the underlying
// tree. When the batch has no pending writes or deletes, the merge layer is
// skipped entirely — the iterator reads directly from the tree via mmap with
// zero allocations per key.
func (b *Batch) NewIter(lower, upper []byte) *Iterator {
	if b.committed {
		panic("talon: batch: NewIter called after Commit")
	}
	if len(b.writes) == 0 && len(b.deleteRanges) == 0 {
		return newTreeOnlyIterator(b, lower, upper)
	}
	return newMergeIterator(b, lower, upper)
}

// Commit applies all buffered mutations to the tree atomically.
// After Commit, the batch must not be used.
// If the DB has been closed, Commit silently returns (safe for background goroutines).
func (b *Batch) Commit() {
	if b.committed {
		panic("talon: batch: double Commit")
	}
	b.committed = true

	if len(b.writes) == 0 && len(b.deleteRanges) == 0 {
		return
	}

	if b.db.closed.Load() {
		return
	}

	if len(b.writes) > maxBatchSize {
		panic(fmt.Sprintf("talon: batch: too many mutations: %d > %d", len(b.writes), maxBatchSize))
	}

	db := b.db

	// Single-mutation fast path: skip sort/dedup entirely.
	singleMut := len(b.writes) == 1 && len(b.deleteRanges) == 0
	if !singleMut {
		b.ensureSorted()
		b.writes = b.sorted
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	// Apply delete ranges first.
	for _, r := range b.deleteRanges {
		db.tree.deleteRange(r.start, r.end)
	}

	// Process large values into vlog.
	for i := range b.writes {
		m := &b.writes[i]
		if m.value != nil && len(m.value) > db.opts.InlineThreshold {
			off, length := db.vlog.append(m.value)
			m.isVlog = true
			m.vlogOff = off
			m.vlogLen = uint32(length)
			m.value = nil
		}
	}

	if len(b.writes) == 1 {
		// Fast path: single mutation avoids bulkInsert overhead.
		m := &b.writes[0]
		if m.value == nil && !m.isVlog {
			db.tree.remove(m.key)
		} else {
			db.tree.insert(m.key, m.value, m.isVlog, m.vlogOff, m.vlogLen)
		}
	} else {
		// Bulk insert: group mutations by leaf, parse/encode/write each leaf once.
		db.tree.bulkInsert(b.writes)
	}

	// Update and write meta page (alternating between page 0 and 1).
	db.file.meta.root = db.tree.root
	db.file.meta.vlogSize = uint64(db.vlog.size)
	db.file.meta.txID++
	slot := int(db.file.meta.txID % 2)
	db.file.writeMetaPage(slot, db.file.meta)
}

// Close releases batch resources. Safe to call after Commit.
func (b *Batch) Close() {
	b.writes = nil
	b.deleteRanges = nil
	b.sorted = nil
	b.mergeOut = nil
	b.sortedAt = 0
	b.committed = true
}

// --- Merge Iterator ---

// Iterator merges batch mutations with the underlying tree iterator.
type Iterator struct {
	batch    *Batch
	treeIter *treeIterator
	batchIdx int
	sorted   []mutation // sorted, deduped batch mutations within [lower, upper)
	lower    []byte
	upper    []byte
	treeOnly bool // true if no batch writes — skip merge layer entirely

	// Current state.
	currKey   []byte
	currValue []byte
	valid     bool
	useTree   bool // true if current comes from tree, false if from batch
}

// newTreeOnlyIterator creates an iterator that reads directly from the tree,
// bypassing the merge layer. Used when the batch has no pending writes.
func newTreeOnlyIterator(b *Batch, lower, upper []byte) *Iterator {
	b.db.mu.RLock()
	treeIter := b.db.tree.newIterator(lower, upper)
	treeIter.vlog = b.db.vlog
	return &Iterator{
		batch:    b,
		treeIter: treeIter,
		treeOnly: true,
		lower:    lower,
		upper:    upper,
	}
}

func newMergeIterator(b *Batch, lower, upper []byte) *Iterator {
	// Use cached sorted+deduped writes, sliced to [lower, upper).
	b.ensureSorted()

	// Binary search for the range bounds within the sorted cache.
	start := 0
	if lower != nil {
		start = b.sortedSearch(lower)
	}
	end := len(b.sorted)
	if upper != nil {
		end = b.sortedSearch(upper)
	}
	rangeSlice := b.sorted[start:end]

	b.db.mu.RLock() // held for iterator lifetime
	treeIter := b.db.tree.newIterator(lower, upper)
	treeIter.vlog = b.db.vlog

	return &Iterator{
		batch:    b,
		treeIter: treeIter,
		sorted:   rangeSlice,
		lower:    lower,
		upper:    upper,
	}
}

func (it *Iterator) First() bool {
	if it.treeOnly {
		ok := it.treeIter.First()
		it.valid = ok
		return ok
	}
	it.treeIter.First()
	it.batchIdx = 0
	return it.step()
}

func (it *Iterator) Next() bool {
	if it.treeOnly {
		ok := it.treeIter.Next()
		it.valid = ok
		return ok
	}
	// Advance whichever source was used.
	// Note: step() already advances the tree past duplicates when batch
	// overrides (cmp == 0 case), so no extra duplicate handling needed here.
	if it.useTree {
		it.treeIter.Next()
	} else {
		it.batchIdx++
	}
	return it.step()
}

func (it *Iterator) step() bool {
	for {
		hasTree := it.treeIter.Valid()
		hasBatch := it.batchIdx < len(it.sorted)

		if !hasTree && !hasBatch {
			it.valid = false
			return false
		}

		var key []byte
		var value []byte
		var fromTree bool

		if hasTree && hasBatch {
			cmp := bytes.Compare(it.treeIter.Key(), it.sorted[it.batchIdx].key)
			if cmp < 0 {
				// Check if tree key is in a delete range.
				if it.isDeletedByRange(it.treeIter.Key()) {
					it.treeIter.Next()
					continue
				}
				key = it.treeIter.Key()
				value = it.treeIter.Value()
				fromTree = true
			} else if cmp == 0 {
				// Batch overrides tree.
				m := it.sorted[it.batchIdx]
				it.treeIter.Next() // skip tree's version
				if m.value == nil {
					// Deleted — skip.
					it.batchIdx++
					continue
				}
				key = m.key
				value = m.value
				fromTree = false
			} else {
				m := it.sorted[it.batchIdx]
				if m.value == nil {
					it.batchIdx++
					continue
				}
				key = m.key
				value = m.value
				fromTree = false
			}
		} else if hasTree {
			if it.isDeletedByRange(it.treeIter.Key()) {
				it.treeIter.Next()
				continue
			}
			key = it.treeIter.Key()
			value = it.treeIter.Value()
			fromTree = true
		} else {
			m := it.sorted[it.batchIdx]
			if m.value == nil {
				it.batchIdx++
				continue
			}
			key = m.key
			value = m.value
			fromTree = false
		}

		it.currKey = key
		it.currValue = value
		it.useTree = fromTree
		it.valid = true
		return true
	}
}

func (it *Iterator) isDeletedByRange(key []byte) bool {
	for _, r := range it.batch.deleteRanges {
		if bytes.Compare(key, r.start) >= 0 && bytes.Compare(key, r.end) < 0 {
			// Check if batch has a write that overrides.
			for _, m := range it.sorted {
				if bytes.Equal(m.key, key) && m.value != nil {
					return false
				}
			}
			return true
		}
	}
	return false
}

func (it *Iterator) Valid() bool { return it.valid }

func (it *Iterator) Key() []byte {
	if it.treeOnly {
		return it.treeIter.Key()
	}
	return it.currKey
}

func (it *Iterator) Value() []byte {
	if it.treeOnly {
		return it.treeIter.Value()
	}
	return it.currValue
}

func (it *Iterator) Close() {
	it.treeIter.Close()
	it.batch.db.mu.RUnlock() // release read lock held since iterator creation
	it.valid = false
}

// --- helpers ---

func copyBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

// arenaAlloc copies b into the arena and returns the slice.
// This amortizes many small allocations into fewer large ones.
func (batch *Batch) arenaAlloc(b []byte) []byte {
	if b == nil {
		return nil
	}
	n := len(b)
	if n == 0 {
		return []byte{}
	}
	// Grow arena if needed.
	if cap(batch.arena)-len(batch.arena) < n {
		// Grow by at least 4KB or 2x current size.
		newCap := len(batch.arena) + n
		if newCap < 4096 {
			newCap = 4096
		}
		if c := cap(batch.arena) * 2; c > newCap {
			newCap = c
		}
		newArena := make([]byte, len(batch.arena), newCap)
		copy(newArena, batch.arena)
		batch.arena = newArena
	}
	start := len(batch.arena)
	batch.arena = batch.arena[:start+n]
	copy(batch.arena[start:], b)
	return batch.arena[start : start+n]
}
