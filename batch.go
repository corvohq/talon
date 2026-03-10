package talon

import (
	"bytes"
	"fmt"
	"sort"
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

	// Cached sorted+deduped writes. Built lazily on first NewIter/Get,
	// invalidated on Set/Delete/DeleteRange.
	sorted      []mutation
	sortedValid bool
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

// ensureSorted builds the sorted+deduped cache if it's stale.
func (b *Batch) ensureSorted() {
	if b.sortedValid {
		return
	}
	// Copy, sort, dedup.
	b.sorted = make([]mutation, len(b.writes))
	copy(b.sorted, b.writes)
	sort.SliceStable(b.sorted, func(i, j int) bool {
		return bytes.Compare(b.sorted[i].key, b.sorted[j].key) < 0
	})
	deduped := b.sorted[:0]
	for i, m := range b.sorted {
		if i > 0 && bytes.Equal(b.sorted[i-1].key, m.key) {
			deduped[len(deduped)-1] = m
		} else {
			deduped = append(deduped, m)
		}
	}
	b.sorted = deduped
	b.sortedValid = true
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
// Uses a reverse linear scan (not the sorted cache) because Get is
// frequently interleaved with Set in apply pipelines. Re-sorting after
// every Set would be O(n² log n); the reverse scan is O(k) where k is
// the distance to the last write of this key (typically 1-2 for
// read-modify-write patterns).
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
					return copyBytes(b.writes[i].value)
				}
			}
			return nil // deleted by range
		}
	}

	// Check writes buffer (last write wins, reverse scan).
	for i := len(b.writes) - 1; i >= 0; i-- {
		if bytes.Equal(b.writes[i].key, key) {
			if b.writes[i].value == nil {
				return nil // deleted
			}
			return copyBytes(b.writes[i].value)
		}
	}

	// Fall through to tree.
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
	v := copyBytes(value)
	if v == nil {
		v = []byte{}
	}

	b.writes = append(b.writes, mutation{
		key:   copyBytes(key),
		value: v,
	})
	b.sortedValid = false
}

// Delete marks a key for deletion in the batch buffer.
func (b *Batch) Delete(key []byte) {
	if b.committed {
		panic("talon: batch: Delete called after Commit")
	}
	b.writes = append(b.writes, mutation{
		key:   copyBytes(key),
		value: nil, // nil = delete
	})
	b.sortedValid = false
}

// DeleteRange marks all keys in [start, end) for deletion.
func (b *Batch) DeleteRange(start, end []byte) {
	if b.committed {
		panic("talon: batch: DeleteRange called after Commit")
	}
	b.deleteRanges = append(b.deleteRanges, keyRange{
		start: copyBytes(start),
		end:   copyBytes(end),
	})
	b.sortedValid = false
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

	// Use cached sorted+deduped writes (may already be built by prior Get/NewIter).
	b.ensureSorted()
	b.writes = b.sorted

	db := b.db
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
	b.sortedValid = false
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
