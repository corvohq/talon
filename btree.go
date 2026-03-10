package talon

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// Resource limits.
const (
	maxKeySize   = 512     // keys beyond this are a bug
	maxInlineVal = 1024    // values above this go to vlog
	maxTreeDepth = 8       // 56-way branching: 56^8 > 10^13 keys
	maxBatchSize = 1 << 20 // 1M mutations per batch
)

// btree is a B+ tree stored on pages in a dbFile.
type btree struct {
	file     *dbFile
	pageSize int
	root     pageID

	// Reusable buffers for the write path (protected by db.mu.Lock).
	encodeBuf   []byte     // reused by writePage to avoid encodePage allocs
	leafCellBuf []leafCell // reused by parseLeafCellsMut (write path only)
}

func newBtree(f *dbFile, pageSize int) *btree {
	assert(f.meta != nil, "btree: file has no meta")
	return &btree{
		file:     f,
		pageSize: pageSize,
		root:     f.meta.root,
	}
}

// get returns the value for key, or nil if not found.
// Uses mmap for zero-alloc, zero-syscall page access on the read path.
// Falls back to pread when mmap is unavailable (e.g. FaultFS).
func (t *btree) get(key []byte, vl *valueLog) []byte {
	pgid := t.root
	for {
		raw := t.file.readPageRaw(pgid)
		if raw == nil {
			// No mmap — fall back to allocating read path.
			return t.getSlow(key, vl, pgid)
		}

		flags := binary.LittleEndian.Uint16(raw[0:2])
		count := int(binary.LittleEndian.Uint16(raw[2:4]))
		cellData := raw[pageHeaderSize:]

		if flags == pageTypeInternal {
			pgid = searchInternalRaw(cellData, count, key)
			continue
		}

		if flags != pageTypeLeaf {
			panic(fmt.Sprintf("talon: get: unexpected page type %d at page %d", flags, pgid))
		}
		return searchLeafRaw(cellData, count, key, vl)
	}
}

// getSlow is the allocating fallback for get when mmap is unavailable.
func (t *btree) getSlow(key []byte, vl *valueLog, pgid pageID) []byte {
	for {
		p := t.readPage(pgid)
		if p.isInternal() {
			pgid = t.searchInternal(p, key)
			continue
		}
		cell, found := t.searchLeaf(p, key)
		if !found {
			return nil
		}
		if cell.isVlog {
			return vl.read(cell.vlogOff, cell.vlogLen)
		}
		val := make([]byte, len(cell.value))
		copy(val, cell.value)
		return val
	}
}

// searchInternalRaw finds the child page ID by linearly scanning raw internal
// cell bytes. Internal cell format: [child_pgid:8][key_len:2][key_data...].
// Zero allocations. Linear scan is fine — internal pages have ~30-60 cells.
func searchInternalRaw(cellData []byte, count int, key []byte) pageID {
	_, child := searchInternalRawIdx(cellData, count, key)
	return child
}

// searchInternalRawIdx is like searchInternalRaw but also returns the cell index.
// Used by insert to record the path for splits without allocating *page structs.
func searchInternalRawIdx(cellData []byte, count int, key []byte) (int, pageID) {
	off := 0
	for i := 0; i < count; i++ {
		child := pageID(binary.LittleEndian.Uint64(cellData[off:]))
		kl := int(binary.LittleEndian.Uint16(cellData[off+8:]))

		if kl == 0 {
			return i, child // rightmost child
		}

		k := cellData[off+10 : off+10+kl]
		if bytes.Compare(key, k) < 0 {
			return i, child
		}
		off += 10 + kl
	}
	panic("searchInternalRawIdx: fell through without finding child")
}

// rawInternalCellKey returns the key of cell at index idx from raw internal
// cell bytes. Returns nil for the rightmost child (key_len == 0).
// Internal cell format: [child_pgid:8][key_len:2][key_data...].
// Zero allocations — returns a sub-slice of cellData.
func rawInternalCellKey(cellData []byte, count, idx int) []byte {
	off := 0
	for i := 0; i < count; i++ {
		kl := int(binary.LittleEndian.Uint16(cellData[off+8:]))
		if i == idx {
			if kl == 0 {
				return nil
			}
			return cellData[off+10 : off+10+kl]
		}
		if kl == 0 {
			break // rightmost, no more cells
		}
		off += 10 + kl
	}
	panic(fmt.Sprintf("rawInternalCellKey: index %d out of range (count=%d)", idx, count))
}

// searchLeafRaw finds the value for key in raw leaf cell bytes using binary
// search. Leaf cell format: [key_len:2][val_len:2][key_data...][val_data...].
// Zero allocations except for the returned value copy.
func searchLeafRaw(cellData []byte, count int, key []byte, vl *valueLog) []byte {
	// Build offset table for binary search. Stack-allocated for zero heap alloc.
	const maxCells = 512
	if count > maxCells {
		panic(fmt.Sprintf("talon: leaf has too many cells: %d", count))
	}

	var offsets [maxCells]uint16
	off := 0
	for i := 0; i < count; i++ {
		offsets[i] = uint16(off)
		kl := int(binary.LittleEndian.Uint16(cellData[off:]))
		vLen := binary.LittleEndian.Uint16(cellData[off+2:])
		off += 4 + kl
		if vLen == valLenVlog {
			off += vlogPtrSize
		} else {
			off += int(vLen)
		}
	}

	// Binary search for key.
	lo, hi := 0, count
	for lo < hi {
		mid := (lo + hi) / 2
		o := int(offsets[mid])
		kl := int(binary.LittleEndian.Uint16(cellData[o:]))
		k := cellData[o+4 : o+4+kl]
		if bytes.Compare(k, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	if lo >= count {
		return nil
	}

	// Check exact match.
	o := int(offsets[lo])
	kl := int(binary.LittleEndian.Uint16(cellData[o:]))
	k := cellData[o+4 : o+4+kl]
	if !bytes.Equal(k, key) {
		return nil
	}

	// Found — extract value.
	valLen := binary.LittleEndian.Uint16(cellData[o+2:])
	valOff := o + 4 + kl
	if valLen == valLenVlog {
		voff := binary.LittleEndian.Uint64(cellData[valOff:])
		vlen := binary.LittleEndian.Uint32(cellData[valOff+8:])
		return vl.read(voff, vlen)
	}

	// Copy inline value out (don't alias mmap'd memory).
	vl2 := int(valLen)
	val := make([]byte, vl2)
	copy(val, cellData[valOff:valOff+vl2])
	return val
}

// insert adds or updates a key-value pair in the tree. Returns the old value
// if the key existed (for vlog GC tracking in the future).
//
// If the value exceeds inlineThreshold, the caller must have already written
// it to the vlog and should pass isVlog=true with the vlog coordinates.
func (t *btree) insert(key, value []byte, isVlog bool, vlogOff uint64, vlogLen uint32) {
	if len(key) == 0 {
		panic("talon: btree.insert: empty key")
	}
	if len(key) > maxKeySize {
		panic(fmt.Sprintf("talon: btree.insert: key too large: %d > %d", len(key), maxKeySize))
	}

	// Walk down using zero-alloc mmap traversal, recording only page IDs.
	// Internal pages are read-only during the common case (no split needed).
	// Falls back to allocating path when mmap is unavailable.
	var rawPath [maxTreeDepth]struct {
		id    pageID
		index int
	}
	depth := 0
	pgid := t.root
	usedMmap := true

	for {
		raw := t.file.readPageRaw(pgid)
		if raw == nil {
			// No mmap — fall back to allocating path for remaining traversal.
			usedMmap = false
			break
		}

		flags := binary.LittleEndian.Uint16(raw[0:2])
		count := int(binary.LittleEndian.Uint16(raw[2:4]))
		cellData := raw[pageHeaderSize:]

		if flags == pageTypeLeaf {
			rawPath[depth].id = pgid
			rawPath[depth].index = -1
			depth++
			break
		}

		idx, child := searchInternalRawIdx(cellData, count, key)
		rawPath[depth].id = pgid
		rawPath[depth].index = idx
		depth++
		pgid = child
	}

	if !usedMmap {
		t.insertSlow(key, value, isVlog, vlogOff, vlogLen, rawPath[:depth], depth, pgid)
		return
	}

	if depth == 0 || depth > maxTreeDepth {
		panic(fmt.Sprintf("talon: btree: invalid depth %d", depth))
	}

	// Only decode the leaf (the only page that needs mutation).
	leaf := t.readPage(rawPath[depth-1].id)
	t.insertIntoLeaf(leaf, key, value, isVlog, vlogOff, vlogLen)

	// Check if leaf needs splitting.
	if t.pageUsed(leaf) <= t.pageSize-pageHeaderSize {
		leaf.dirty = true
		t.writePage(leaf)
		return
	}

	// Split needed (rare) — decode parent pages on demand.
	var path [maxTreeDepth]pathEntry
	for i := 0; i < depth-1; i++ {
		path[i] = pathEntry{
			page:  t.readPage(rawPath[i].id),
			index: rawPath[i].index,
		}
	}
	path[depth-1] = pathEntry{page: leaf, index: -1}
	t.splitUpward(path[:depth])
}

// insertSlow is the allocating fallback for insert when mmap is unavailable.
// partialPath contains any internal nodes already traversed via mmap before it
// became unavailable; pgid is where to resume the allocating walk.
func (t *btree) insertSlow(key, value []byte, isVlog bool, vlogOff uint64, vlogLen uint32,
	partialPath []struct{ id pageID; index int }, partialDepth int, pgid pageID) {

	var path [maxTreeDepth]pathEntry
	depth := 0

	// Convert any partial mmap path entries to decoded pages.
	for i := 0; i < partialDepth; i++ {
		path[i] = pathEntry{
			page:  t.readPage(partialPath[i].id),
			index: partialPath[i].index,
		}
		depth++
	}

	// Continue walking with allocating reads.
	for {
		p := t.readPage(pgid)
		if p.isLeaf() {
			path[depth] = pathEntry{page: p, index: -1}
			depth++
			break
		}
		idx, child := t.searchInternalIdx(p, key)
		path[depth] = pathEntry{page: p, index: idx}
		depth++
		pgid = child
	}

	leaf := path[depth-1].page
	t.insertIntoLeaf(leaf, key, value, isVlog, vlogOff, vlogLen)

	if t.pageUsed(leaf) <= t.pageSize-pageHeaderSize {
		leaf.dirty = true
		t.writePage(leaf)
		return
	}

	t.splitUpward(path[:depth])
}

// remove deletes a key from the tree. Returns true if the key existed.
func (t *btree) remove(key []byte) bool {
	var path [maxTreeDepth]pathEntry
	depth := 0
	pgid := t.root

	for {
		p := t.readPage(pgid)
		if p.isLeaf() {
			path[depth] = pathEntry{page: p, index: -1}
			depth++
			break
		}
		idx, child := t.searchInternalIdx(p, key)
		path[depth] = pathEntry{page: p, index: idx}
		depth++
		pgid = child
	}

	leaf := path[depth-1].page
	removed := t.removeFromLeaf(leaf, key)
	if removed {
		leaf.dirty = true
		t.writePage(leaf)
		// TODO: merge underflowing pages
	}
	return removed
}

// deleteRange deletes all keys in [start, end).
func (t *btree) deleteRange(start, end []byte) {
	// Collect keys to delete, then remove them.
	// This is simple but not optimal for large ranges.
	var keys [][]byte
	iter := t.newIterator(start, end)
	for iter.First(); iter.Valid(); iter.Next() {
		k := make([]byte, len(iter.Key()))
		copy(k, iter.Key())
		keys = append(keys, k)
	}
	iter.Close()
	for _, k := range keys {
		t.remove(k)
	}
}

// bulkInsert applies a sorted, deduped list of mutations to the tree.
// Groups consecutive mutations by leaf page — parse once, encode once,
// write once per leaf instead of per mutation.
func (t *btree) bulkInsert(mutations []mutation) {
	if len(mutations) == 0 {
		return
	}

	idx := 0
	for idx < len(mutations) {
		// Walk tree to find leaf for mutations[idx].
		// Use zero-copy mmap for internal nodes (common case).
		// Only decode *page objects for the leaf and on the rare split path.
		var rawPath [maxTreeDepth]struct {
			id    pageID
			index int
		}
		depth := 0
		pgid := t.root
		var leafUpper []byte
		usedMmap := true

		for {
			raw := t.file.readPageRaw(pgid)
			if raw == nil {
				usedMmap = false
				break
			}
			flags := binary.LittleEndian.Uint16(raw[0:2])
			count := int(binary.LittleEndian.Uint16(raw[2:4]))
			cellData := raw[pageHeaderSize:]

			if flags == pageTypeLeaf {
				rawPath[depth].id = pgid
				rawPath[depth].index = -1
				depth++
				break
			}

			pidx, child := searchInternalRawIdx(cellData, count, mutations[idx].key)
			rawPath[depth].id = pgid
			rawPath[depth].index = pidx
			depth++

			// Compute upper bound from this ancestor (zero-copy).
			upperKey := rawInternalCellKey(cellData, count, pidx)
			if upperKey != nil {
				leafUpper = upperKey // bounds only tighten going down
			}

			pgid = child
		}

		// Build path with decoded pages only when needed.
		var path [maxTreeDepth]pathEntry
		if usedMmap {
			// Only decode the leaf page (needs mutation).
			// Internal node pages are decoded lazily if a split propagates up.
			for i := 0; i < depth-1; i++ {
				path[i] = pathEntry{id: rawPath[i].id, index: rawPath[i].index}
			}
			leaf := t.readPage(rawPath[depth-1].id)
			path[depth-1] = pathEntry{page: leaf, id: rawPath[depth-1].id, index: -1}
		} else {
			// Fallback: decode all pages.
			leafUpper = nil
			for i := 0; i < depth; i++ {
				p := t.readPage(rawPath[i].id)
				path[i] = pathEntry{page: p, id: rawPath[i].id, index: rawPath[i].index}
			}
			// Walk remaining levels with allocating reads.
			for {
				p := t.readPage(pgid)
				if p.isLeaf() {
					path[depth] = pathEntry{page: p, id: pgid, index: -1}
					depth++
					break
				}
				pidx, child := t.searchInternalIdx(p, mutations[idx].key)
				path[depth] = pathEntry{page: p, id: pgid, index: pidx}
				depth++
				pgid = child
			}
			// Compute bounds from decoded pages.
			for d := 0; d < depth-1; d++ {
				ancestorCells := t.parseInternalCells(path[d].page)
				if upperKey := ancestorCells[path[d].index].key; upperKey != nil {
					leafUpper = upperKey
				}
			}
		}

		leaf := path[depth-1].page
		cells := t.parseLeafCellsMut(leaf)

		// Track max cell size and total bytes for split-safe budget.
		// Budget: 2*capacity - maxCell guarantees a valid byte-balanced
		// split point exists, because the valid range [total-capacity, capacity]
		// has width 2*capacity - total ≥ maxCell, so at least one cell
		// boundary falls within it.
		capacity := t.pageSize - pageHeaderSize
		usedBytes := 0
		maxCell := 0
		for _, c := range cells {
			s := leafCellSize(len(c.key), len(c.value), c.isVlog)
			usedBytes += s
			if s > maxCell {
				maxCell = s
			}
		}

		// Apply mutations that belong in this leaf, respecting the budget.
		modified := false
		for idx < len(mutations) {
			mk := mutations[idx].key
			if leafUpper != nil && bytes.Compare(mk, leafUpper) >= 0 {
				break
			}

			m := &mutations[idx]
			insertIdx := t.leafSearchIdx(cells, mk)

			if m.value == nil && !m.isVlog {
				// Delete.
				if insertIdx < len(cells) && bytes.Equal(cells[insertIdx].key, mk) {
					usedBytes -= leafCellSize(len(cells[insertIdx].key), len(cells[insertIdx].value), cells[insertIdx].isVlog)
					cells = append(cells[:insertIdx], cells[insertIdx+1:]...)
					modified = true
				}
			} else {
				// Insert or update.
				newCell := leafCell{
					key:     m.key,
					value:   m.value,
					isVlog:  m.isVlog,
					vlogOff: m.vlogOff,
					vlogLen: m.vlogLen,
				}
				newCellSize := leafCellSize(len(m.key), len(m.value), m.isVlog)
				if newCellSize > maxCell {
					maxCell = newCellSize
				}
				budget := 2*capacity - maxCell

				if insertIdx < len(cells) && bytes.Equal(cells[insertIdx].key, mk) {
					// Update existing — adjust size.
					usedBytes -= leafCellSize(len(cells[insertIdx].key), len(cells[insertIdx].value), cells[insertIdx].isVlog)
					usedBytes += newCellSize
					cells[insertIdx] = newCell
					// Budget check: updates can grow values, pushing past the
					// split-safe limit. Apply this update but stop adding more;
					// splitUpward will handle the overflow.
					if usedBytes > budget {
						modified = true
						idx++
						break
					}
				} else {
					// New insert — check budget.
					if usedBytes+newCellSize > budget {
						break // split current batch, continue in next iteration
					}
					usedBytes += newCellSize
					cells = append(cells, leafCell{})
					copy(cells[insertIdx+1:], cells[insertIdx:])
					cells[insertIdx] = newCell
				}
				modified = true
			}
			idx++
		}

		if !modified {
			continue
		}

		// Encode once.
		leaf.count = uint16(len(cells))
		t.encodeLeafCells(leaf, cells)

		if t.pageUsed(leaf) <= t.pageSize-pageHeaderSize {
			leaf.dirty = true
			t.writePage(leaf)
		} else {
			t.splitUpward(path[:depth])
		}
	}
}

// --- Internal helpers ---

type pathEntry struct {
	page  *page   // decoded page (may be nil for internal nodes in mmap fast path)
	id    pageID  // page ID (always set; used to lazily decode page on split)
	index int     // cell index in internal page, -1 for leaf
}

func (t *btree) readPage(id pageID) *page {
	buf := t.file.readPage(id)
	if buf == nil {
		panic(fmt.Sprintf("talon: btree: failed to read page %d", id))
	}
	return decodePage(id, buf)
}

func (t *btree) writePage(p *page) {
	// Reuse encode buffer (safe: writes are under db.mu.Lock).
	if len(t.encodeBuf) < t.pageSize {
		t.encodeBuf = make([]byte, t.pageSize)
	}
	encodePageInto(t.encodeBuf, p, t.pageSize)
	t.file.writePageBuf(p.id, t.encodeBuf)
}

// searchInternal returns the child page ID for the given key in an internal page.
func (t *btree) searchInternal(p *page, key []byte) pageID {
	_, child := t.searchInternalIdx(p, key)
	return child
}

// searchInternalIdx returns the cell index and child page ID for the given key.
func (t *btree) searchInternalIdx(p *page, key []byte) (int, pageID) {
	if !p.isInternal() {
		panic(fmt.Sprintf("talon: searchInternal on non-internal page %d", p.id))
	}

	// Parse cells and binary search.
	cells := t.parseInternalCells(p)
	if len(cells) == 0 {
		panic(fmt.Sprintf("talon: internal page %d has no cells", p.id))
	}

	// Binary search: find first cell where key < cell.key.
	// The child to follow is the one before that cell.
	lo, hi := 0, len(cells)-1
	// Last cell is the rightmost child (no key comparison needed).
	for lo < hi {
		mid := (lo + hi) / 2
		if cells[mid].key == nil {
			// Rightmost child — key always goes left of this.
			hi = mid
			continue
		}
		cmp := bytes.Compare(key, cells[mid].key)
		if cmp < 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}

	return lo, cells[lo].child
}

// searchLeaf returns the leaf cell for key and whether it was found.
func (t *btree) searchLeaf(p *page, key []byte) (leafCell, bool) {
	if !p.isLeaf() {
		panic(fmt.Sprintf("talon: searchLeaf on non-leaf page %d", p.id))
	}

	cells := t.parseLeafCells(p)
	idx := t.leafSearchIdx(cells, key)
	if idx < len(cells) && bytes.Equal(cells[idx].key, key) {
		return cells[idx], true
	}
	return leafCell{}, false
}

// leafSearchIdx returns the index where key would be inserted (or is found).
func (t *btree) leafSearchIdx(cells []leafCell, key []byte) int {
	lo, hi := 0, len(cells)
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(cells[mid].key, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// insertIntoLeaf inserts or updates a key in a leaf page.
func (t *btree) insertIntoLeaf(p *page, key, value []byte, isVlog bool, vlogOff uint64, vlogLen uint32) {
	cells := t.parseLeafCellsMut(p)
	idx := t.leafSearchIdx(cells, key)

	newCell := leafCell{key: key, value: value, isVlog: isVlog, vlogOff: vlogOff, vlogLen: vlogLen}

	if idx < len(cells) && bytes.Equal(cells[idx].key, key) {
		// Update existing.
		cells[idx] = newCell
	} else {
		// Insert new.
		cells = append(cells, leafCell{})
		copy(cells[idx+1:], cells[idx:])
		cells[idx] = newCell
		p.count++
	}

	t.encodeLeafCells(p, cells)
}

// removeFromLeaf removes a key from a leaf page. Returns true if found.
func (t *btree) removeFromLeaf(p *page, key []byte) bool {
	cells := t.parseLeafCellsMut(p)
	idx := t.leafSearchIdx(cells, key)
	if idx >= len(cells) || !bytes.Equal(cells[idx].key, key) {
		return false
	}
	cells = append(cells[:idx], cells[idx+1:]...)
	p.count--
	t.encodeLeafCells(p, cells)
	return true
}

// splitUpward splits overflowing pages from the leaf up to the root.
// Parent pages are NOT written inside split handlers — the loop writes
// them when it reaches that level and confirms they fit (or splits them).
func (t *btree) splitUpward(path []pathEntry) {
	for i := len(path) - 1; i >= 0; i-- {
		// Lazily decode page if needed (mmap fast path defers internal node decode).
		if path[i].page == nil {
			path[i].page = t.readPage(path[i].id)
		}
		p := path[i].page
		if t.pageUsed(p) <= t.pageSize-pageHeaderSize {
			if p.dirty {
				t.writePage(p)
			}
			break
		}

		var midKey []byte
		var right *page
		if p.isLeaf() {
			midKey, right = t.splitLeaf(p)
		} else {
			midKey, right = t.splitInternal(p)
		}
		_ = right // already written by splitLeaf/splitInternal

		if i == 0 {
			t.newRoot(p.id, midKey, right.id)
		} else {
			// Lazily decode parent if needed.
			if path[i-1].page == nil {
				path[i-1].page = t.readPage(path[i-1].id)
			}
			parent := path[i-1].page
			t.insertIntoInternal(parent, midKey, right.id)
			parent.dirty = true
			// Don't write parent here — loop will handle it at level i-1.
		}

	}
}

// splitLeaf splits a leaf page by byte size. Returns the separator key and
// the new right page.
//
// Splits at the byte-balanced midpoint where both halves fit within page
// capacity. This is critical because cells have variable sizes (key lengths,
// inline vs vlog values), so splitting by count can leave one half overflowing.
func (t *btree) splitLeaf(p *page) ([]byte, *page) {
	cells := t.parseLeafCellsMut(p)
	if len(cells) < 2 {
		panic(fmt.Sprintf("talon: splitLeaf: cannot split page %d with %d cells", p.id, len(cells)))
	}

	capacity := t.pageSize - pageHeaderSize
	totalBytes := 0
	for _, c := range cells {
		totalBytes += leafCellSize(len(c.key), len(c.value), c.isVlog)
	}

	// Find byte-balanced split: walk cells accumulating left bytes,
	// pick the point closest to totalBytes/2 where both halves fit.
	// The caller (bulkInsert) enforces budget ≤ 2*capacity - maxCell,
	// guaranteeing at least one valid split point exists.
	leftBytes := 0
	mid := 1
	bestDist := totalBytes
	for i := 0; i < len(cells)-1; i++ {
		leftBytes += leafCellSize(len(cells[i].key), len(cells[i].value), cells[i].isVlog)
		rightBytes := totalBytes - leftBytes
		if leftBytes > capacity || rightBytes > capacity {
			continue
		}
		half := totalBytes / 2
		dist := leftBytes - half
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			bestDist = dist
			mid = i + 1
		}
	}
	leftCells := cells[:mid]
	rightCells := cells[mid:]

	// Allocate right page.
	rightID := t.file.allocPage()
	right := &page{
		id:    rightID,
		flags: pageTypeLeaf,
		count: uint16(len(rightCells)),
		next:  p.next, // right inherits left's next pointer
		dirty: true,
	}
	t.encodeLeafCells(right, rightCells)
	t.writePage(right)

	// Update left page.
	p.count = uint16(len(leftCells))
	p.next = rightID // left now points to right
	t.encodeLeafCells(p, leftCells)
	p.dirty = true
	t.writePage(p)

	// Separator key: first key of right page.
	sep := make([]byte, len(rightCells[0].key))
	copy(sep, rightCells[0].key)
	return sep, right
}

// splitInternal splits an internal page by byte size. Returns the promoted
// key and the new right page.
//
// For a split at index mid: cells[mid].key is promoted, left gets
// cells[:mid] + rightmost child (10 bytes), right gets cells[mid+1:].
func (t *btree) splitInternal(p *page) ([]byte, *page) {
	cells := t.parseInternalCells(p)
	if len(cells) < 3 {
		panic(fmt.Sprintf("talon: splitInternal: cannot split page %d with %d cells", p.id, len(cells)))
	}

	capacity := t.pageSize - pageHeaderSize
	rightmostSize := internalCellSize(0) // 10 bytes for nil-key rightmost child

	// Find byte-balanced split point.
	// Left = cells[:mid] + rightmost child. Right = cells[mid+1:].
	// cells[mid].key is promoted (not stored in either page).
	mid := 1
	bestDist := capacity * 2
	for m := 1; m < len(cells)-1; m++ {
		leftBytes := rightmostSize
		for i := 0; i < m; i++ {
			leftBytes += internalCellSize(len(cells[i].key))
		}
		rightBytes := 0
		for i := m + 1; i < len(cells); i++ {
			rightBytes += internalCellSize(len(cells[i].key))
		}
		if leftBytes > capacity || rightBytes > capacity {
			continue
		}
		half := (leftBytes + rightBytes) / 2
		dist := leftBytes - half
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			bestDist = dist
			mid = m
		}
	}

	// Promote cells[mid].key. Its child becomes the rightmost child of left.
	promotedKey := make([]byte, len(cells[mid].key))
	copy(promotedKey, cells[mid].key)

	// Left gets cells[:mid] + a rightmost child pointing to cells[mid].child.
	leftCells := make([]internalCell, mid+1)
	copy(leftCells, cells[:mid])
	leftCells[mid] = internalCell{child: cells[mid].child, key: nil} // rightmost

	// Right gets cells[mid+1:] (already has rightmost with nil key).
	rightCells := cells[mid+1:]

	rightID := t.file.allocPage()
	right := &page{
		id:    rightID,
		flags: pageTypeInternal,
		count: uint16(len(rightCells)),
		dirty: true,
	}
	t.encodeInternalCells(right, rightCells)
	t.writePage(right)

	// Update left.
	p.count = uint16(len(leftCells))
	t.encodeInternalCells(p, leftCells)
	p.dirty = true
	t.writePage(p)

	return promotedKey, right
}

// newRoot creates a new root internal page with two children.
func (t *btree) newRoot(leftID pageID, sepKey []byte, rightID pageID) {
	rootPgID := t.file.allocPage()
	cells := []internalCell{
		{child: leftID, key: sepKey},
		{child: rightID, key: nil}, // rightmost child
	}
	rootPage := &page{
		id:    rootPgID,
		flags: pageTypeInternal,
		count: uint16(len(cells)),
		dirty: true,
	}
	t.encodeInternalCells(rootPage, cells)
	t.writePage(rootPage)
	t.root = rootPgID
}

// insertIntoInternal inserts a separator key + right child into an internal page.
func (t *btree) insertIntoInternal(p *page, key []byte, rightChild pageID) {
	cells := t.parseInternalCells(p)

	// Find insertion point.
	idx := 0
	for idx < len(cells)-1 { // -1 because last cell has no key (rightmost child)
		if cells[idx].key == nil || bytes.Compare(key, cells[idx].key) < 0 {
			break
		}
		idx++
	}

	// Insert: the new cell's child is rightChild, and the cell at idx
	// has its child become the left child of the new separator.
	newCell := internalCell{child: cells[idx].child, key: key}
	cells[idx].child = rightChild

	cells = append(cells, internalCell{})
	copy(cells[idx+1:], cells[idx:])
	cells[idx] = newCell
	p.count++

	t.encodeInternalCells(p, cells)
}

// --- Cell parsing helpers ---

// parseLeafCells decodes all leaf cells from a page. Allocates a new slice.
// Safe for concurrent use (iterators under mu.RLock).
func (t *btree) parseLeafCells(p *page) []leafCell {
	cells := make([]leafCell, 0, p.count)
	off := 0
	for i := 0; i < int(p.count); i++ {
		cell, n := decodeLeafCell(p.cellData[off:])
		cells = append(cells, cell)
		off += n
	}
	return cells
}

// parseLeafCellsMut decodes leaf cells reusing t.leafCellBuf.
// Only safe under db.mu.Lock (write path).
func (t *btree) parseLeafCellsMut(p *page) []leafCell {
	need := int(p.count) + 1 // +1 for potential insert
	if cap(t.leafCellBuf) < need {
		t.leafCellBuf = make([]leafCell, 0, need*2)
	}
	cells := t.leafCellBuf[:0]
	off := 0
	for i := 0; i < int(p.count); i++ {
		cell, n := decodeLeafCell(p.cellData[off:])
		cells = append(cells, cell)
		off += n
	}
	return cells
}

func (t *btree) encodeLeafCells(p *page, cells []leafCell) {
	// Buffer may temporarily exceed page size before a split.
	// Allocate enough for worst case then trim.
	maxSize := 0
	for _, c := range cells {
		maxSize += leafCellSize(len(c.key), len(c.value), c.isVlog)
	}
	buf := make([]byte, maxSize)
	off := 0
	for _, c := range cells {
		n := encodeLeafCell(buf[off:], c.key, c.value, c.isVlog, c.vlogOff, c.vlogLen)
		off += n
	}
	p.cellData = buf[:off]
}

func (t *btree) parseInternalCells(p *page) []internalCell {
	cells := make([]internalCell, 0, p.count)
	off := 0
	for i := 0; i < int(p.count); i++ {
		cell, n := decodeInternalCell(p.cellData[off:])
		cells = append(cells, cell)
		off += n
	}
	return cells
}

func (t *btree) encodeInternalCells(p *page, cells []internalCell) {
	maxSize := 0
	for _, c := range cells {
		maxSize += internalCellSize(len(c.key))
	}
	buf := make([]byte, maxSize)
	off := 0
	for _, c := range cells {
		n := encodeInternalCell(buf[off:], c.child, c.key)
		off += n
	}
	p.cellData = buf[:off]
}

// pageUsed returns the number of bytes used by cells in a page.
func (t *btree) pageUsed(p *page) int {
	return len(p.cellData)
}

// --- Iterator ---

// treeIterator iterates over leaf cells in key order within [lower, upper).
// Uses zero-copy mmap reads when available (the caller holds db.mu.RLock,
// so mmap pages are stable). Falls back to allocating reads when mmap is
// unavailable (e.g. FaultFS).
type treeIterator struct {
	tree  *btree
	vlog  *valueLog
	lower []byte
	upper []byte

	// Zero-copy mmap path: raw page bytes + cell offset table.
	raw      []byte         // current leaf page raw bytes (mmap alias)
	offsets  []uint16       // cell start offsets within cellData
	cellData []byte         // raw[pageHeaderSize:]
	nextPgID pageID         // next leaf page ID from header
	useMmap  bool           // true if using zero-copy path

	// Fallback allocating path.
	page  *page
	cells []leafCell

	idx   int
	count int
	valid bool
}

func (t *btree) newIterator(lower, upper []byte) *treeIterator {
	return &treeIterator{
		tree:  t,
		lower: lower,
		upper: upper,
	}
}

func (it *treeIterator) First() bool {
	// Try zero-copy mmap path for internal node traversal.
	pgid := it.tree.root
	raw := it.tree.file.readPageRaw(pgid)
	if raw != nil {
		it.useMmap = true
		for {
			flags := binary.LittleEndian.Uint16(raw[0:2])
			count := int(binary.LittleEndian.Uint16(raw[2:4]))
			if flags == pageTypeLeaf {
				it.setRawLeaf(raw, count)
				it.idx = it.rawSearchIdx(it.lower)
				return it.advance()
			}
			pgid = searchInternalRaw(raw[pageHeaderSize:], count, it.lower)
			raw = it.tree.file.readPageRaw(pgid)
			if raw == nil {
				// mmap became unavailable mid-walk, fall back.
				it.useMmap = false
				break
			}
		}
	}

	// Fallback: allocating path.
	it.useMmap = false
	p := it.tree.readPage(pgid)
	for p.isInternal() {
		child := it.tree.searchInternal(p, it.lower)
		p = it.tree.readPage(child)
	}
	it.page = p
	it.cells = it.tree.parseLeafCells(p)
	it.count = len(it.cells)
	it.idx = it.tree.leafSearchIdx(it.cells, it.lower)
	return it.advance()
}

// setRawLeaf sets up the zero-copy leaf state from raw mmap bytes.
func (it *treeIterator) setRawLeaf(raw []byte, count int) {
	it.raw = raw
	it.count = count
	it.nextPgID = pageID(binary.LittleEndian.Uint64(raw[8:16]))
	it.cellData = raw[pageHeaderSize:]

	// Build offset table for O(1) cell access.
	if cap(it.offsets) < count {
		it.offsets = make([]uint16, count)
	} else {
		it.offsets = it.offsets[:count]
	}
	off := 0
	for i := 0; i < count; i++ {
		it.offsets[i] = uint16(off)
		kl := int(binary.LittleEndian.Uint16(it.cellData[off:]))
		vLen := binary.LittleEndian.Uint16(it.cellData[off+2:])
		off += 4 + kl
		if vLen == valLenVlog {
			off += vlogPtrSize
		} else {
			off += int(vLen)
		}
	}
}

// rawSearchIdx returns the index where key would be found using binary search
// on raw mmap bytes. Zero allocations.
func (it *treeIterator) rawSearchIdx(key []byte) int {
	lo, hi := 0, it.count
	for lo < hi {
		mid := (lo + hi) / 2
		o := int(it.offsets[mid])
		kl := int(binary.LittleEndian.Uint16(it.cellData[o:]))
		k := it.cellData[o+4 : o+4+kl]
		if bytes.Compare(k, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// rawKey returns the key at index i from raw mmap bytes. Zero allocations.
func (it *treeIterator) rawKey(i int) []byte {
	o := int(it.offsets[i])
	kl := int(binary.LittleEndian.Uint16(it.cellData[o:]))
	return it.cellData[o+4 : o+4+kl]
}

// rawValue returns the value at index i, reading from vlog if needed.
func (it *treeIterator) rawValue(i int) []byte {
	o := int(it.offsets[i])
	kl := int(binary.LittleEndian.Uint16(it.cellData[o:]))
	vLen := binary.LittleEndian.Uint16(it.cellData[o+2:])
	valOff := o + 4 + kl
	if vLen == valLenVlog {
		voff := binary.LittleEndian.Uint64(it.cellData[valOff:])
		vlen := binary.LittleEndian.Uint32(it.cellData[valOff+8:])
		return it.vlog.read(voff, vlen)
	}
	return it.cellData[valOff : valOff+int(vLen)]
}

func (it *treeIterator) Next() bool {
	it.idx++
	return it.advance()
}

func (it *treeIterator) advance() bool {
	for {
		if it.idx < it.count {
			var key []byte
			if it.useMmap {
				key = it.rawKey(it.idx)
			} else {
				key = it.cells[it.idx].key
			}
			if it.upper != nil && bytes.Compare(key, it.upper) >= 0 {
				it.valid = false
				return false
			}
			it.valid = true
			return true
		}

		// Move to next leaf page.
		if it.useMmap {
			if it.nextPgID == invalidPageID || it.nextPgID == 0 {
				it.valid = false
				return false
			}
			raw := it.tree.file.readPageRaw(it.nextPgID)
			if raw != nil {
				count := int(binary.LittleEndian.Uint16(raw[2:4]))
				it.setRawLeaf(raw, count)
				it.idx = 0
				continue
			}
			// mmap unavailable — fall back to allocating for this page.
			it.useMmap = false
			p := it.tree.readPage(it.nextPgID)
			it.page = p
			it.cells = it.tree.parseLeafCells(p)
			it.count = len(it.cells)
			it.idx = 0
			continue
		}

		if it.page.next == invalidPageID || it.page.next == 0 {
			it.valid = false
			return false
		}
		it.page = it.tree.readPage(it.page.next)
		it.cells = it.tree.parseLeafCells(it.page)
		it.count = len(it.cells)
		it.idx = 0
	}
}

func (it *treeIterator) Valid() bool { return it.valid }

func (it *treeIterator) Key() []byte {
	assert(it.valid, "iterator: Key called on invalid iterator")
	if it.useMmap {
		return it.rawKey(it.idx)
	}
	return it.cells[it.idx].key
}

func (it *treeIterator) Value() []byte {
	assert(it.valid, "iterator: Value called on invalid iterator")
	if it.useMmap {
		return it.rawValue(it.idx)
	}
	cell := it.cells[it.idx]
	if cell.isVlog {
		return it.vlog.read(cell.vlogOff, cell.vlogLen)
	}
	return cell.value
}

func (it *treeIterator) Close() {
	it.valid = false
	it.raw = nil
	it.cellData = nil
	it.offsets = nil
	it.page = nil
	it.cells = nil
}

