package talon

import (
	"bytes"
	"fmt"
)

// CheckInvariants verifies all B+ tree structural invariants. Panics on
// the first violation found. Intended for simulator and testing use only —
// too expensive for production.
func (db *DB) CheckInvariants() {
	db.mu.RLock()
	defer db.mu.RUnlock()

	seen := make(map[pageID]bool)
	var lastLeafKey []byte
	leafCount := 0

	db.checkNode(db.tree.root, nil, nil, 0, seen, &lastLeafKey, &leafCount)
}

// checkNode recursively verifies a node and its subtree.
func (db *DB) checkNode(id pageID, minKey, maxKey []byte, depth int, seen map[pageID]bool, lastLeafKey *[]byte, leafCount *int) {
	assert(depth < maxTreeDepth, "check: tree depth %d exceeds max %d", depth, maxTreeDepth)
	assert(!seen[id], "check: page %d visited twice (cycle)", id)
	seen[id] = true

	p := db.tree.readPage(id)

	if p.isLeaf() {
		cells := db.tree.parseLeafCells(p)
		assert(int(p.count) == len(cells), "check: leaf %d count mismatch: header=%d parsed=%d", id, p.count, len(cells))

		for i, c := range cells {
			// Keys must be sorted within the page.
			if i > 0 {
				cmp := bytes.Compare(cells[i-1].key, c.key)
				assert(cmp < 0, "check: leaf %d keys not sorted at index %d: %q >= %q",
					id, i, cells[i-1].key, c.key)
			}

			// Keys must be within [minKey, maxKey) bounds.
			if minKey != nil {
				assert(bytes.Compare(c.key, minKey) >= 0,
					"check: leaf %d key %q below min %q", id, c.key, minKey)
			}
			if maxKey != nil {
				assert(bytes.Compare(c.key, maxKey) < 0,
					"check: leaf %d key %q at or above max %q", id, c.key, maxKey)
			}

			// Global leaf ordering: this key must be > last key from previous leaf.
			if *lastLeafKey != nil {
				assert(bytes.Compare(*lastLeafKey, c.key) < 0,
					"check: cross-leaf key ordering violated: %q >= %q (leaf %d)",
					*lastLeafKey, c.key, id)
			}
			keyCopy := make([]byte, len(c.key))
			copy(keyCopy, c.key)
			*lastLeafKey = keyCopy
		}

		*leafCount++
		return
	}

	// Internal node.
	assert(p.isInternal(), "check: page %d has unexpected type %d", id, p.flags)
	cells := db.tree.parseInternalCells(p)
	assert(int(p.count) == len(cells),
		"check: internal %d count mismatch: header=%d parsed=%d", id, p.count, len(cells))
	assert(len(cells) >= 2,
		"check: internal %d has %d cells (need >= 2)", id, len(cells))

	// Separator keys must be sorted.
	for i := 0; i < len(cells)-2; i++ {
		assert(cells[i].key != nil, "check: internal %d cell %d has nil key", id, i)
		assert(cells[i+1].key != nil || i+1 == len(cells)-1,
			"check: internal %d cell %d has nil key (not rightmost)", id, i+1)
		if cells[i+1].key != nil {
			assert(bytes.Compare(cells[i].key, cells[i+1].key) < 0,
				"check: internal %d separator keys not sorted at %d: %q >= %q",
				id, i, cells[i].key, cells[i+1].key)
		}
	}

	// Last cell should have nil key (rightmost child).
	assert(cells[len(cells)-1].key == nil,
		"check: internal %d rightmost cell has non-nil key", id)

	// Recurse into children with key bounds.
	for i, c := range cells {
		var childMin, childMax []byte
		if i > 0 {
			childMin = cells[i-1].key // previous separator is the lower bound
		} else {
			childMin = minKey
		}
		if c.key != nil {
			childMax = c.key
		} else {
			childMax = maxKey
		}

		assert(c.child != invalidPageID, "check: internal %d cell %d has invalid child", id, i)
		db.checkNode(c.child, childMin, childMax, depth+1, seen, lastLeafKey, leafCount)
	}
}

// Stats returns basic tree statistics.
func (db *DB) Stats() DBStats {
	db.mu.RLock()
	defer db.mu.RUnlock()

	return DBStats{
		PageCount: db.file.meta.pageCount,
		PageSize:  int(db.file.meta.pageSize),
		TxID:      db.file.meta.txID,
		VlogSize:  int64(db.file.meta.vlogSize),
	}
}

// DBStats contains basic database statistics.
type DBStats struct {
	PageCount uint64
	PageSize  int
	TxID      uint64
	VlogSize  int64
}

func (s DBStats) String() string {
	treeMB := float64(s.PageCount*uint64(s.PageSize)) / (1024 * 1024)
	vlogMB := float64(s.VlogSize) / (1024 * 1024)
	return fmt.Sprintf("pages=%d page_size=%d tx=%d tree=%.1fMB vlog=%.1fMB",
		s.PageCount, s.PageSize, s.TxID, treeMB, vlogMB)
}
