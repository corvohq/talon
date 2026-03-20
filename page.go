package talon

import (
	"encoding/binary"
	"fmt"
)

// Page types.
const (
	pageTypeMeta     uint16 = 0x01
	pageTypeInternal uint16 = 0x02
	pageTypeLeaf     uint16 = 0x03
	pageTypeFreelist uint16 = 0x04
)

// Page header layout (16 bytes):
//
//	[0:2]  flags     (page type)
//	[2:4]  count     (number of cells)
//	[4:8]  reserved
//	[8:16] next      (leaf: next leaf page, freelist: next freelist page)
const pageHeaderSize = 16

// Cell value sentinels.
const (
	// valLenVlog signals the value is stored in the value log.
	// The cell data is [vlog_offset:8][vlog_length:4] instead of inline bytes.
	valLenVlog uint16 = 0xFFFE

	// vlogPtrSize is the size of a value log pointer in a leaf cell.
	vlogPtrSize = 12 // 8-byte offset + 4-byte length
)

// pageID is a page number. Pages 0 and 1 are meta pages.
// Data pages start at page 2.
type pageID uint64

const invalidPageID pageID = 0

// page is an in-memory representation of a B+ tree page.
type page struct {
	id       pageID
	flags    uint16
	count    uint16
	next     pageID // leaf→next leaf, freelist→next freelist page
	cellData []byte   // raw cell bytes after the header (excludes slot directory)
	slots    []uint16 // cell offsets within cellData (slot directory)
	dirty    bool
}

// isLeaf returns true if this is a leaf page.
func (p *page) isLeaf() bool { return p.flags == pageTypeLeaf }

// isInternal returns true if this is an internal page.
func (p *page) isInternal() bool { return p.flags == pageTypeInternal }

// --- Leaf cell encoding ---
//
// Each leaf cell:
//   [key_len:2] [val_len:2] [key_data...] [val_data... or vlog_ptr]
//
// If val_len == valLenVlog:
//   [key_len:2] [val_len:2] [key_data...] [vlog_offset:8] [vlog_length:4]

// leafCell is a parsed leaf cell.
type leafCell struct {
	key     []byte
	value   []byte // inline value, or nil if in vlog
	vlogOff uint64 // valid if isVlog
	vlogLen uint32 // valid if isVlog
	isVlog  bool
}

// leafCellSize returns the encoded size of a leaf cell.
func leafCellSize(keyLen, valLen int, isVlog bool) int {
	size := 2 + 2 + keyLen // key_len + val_len + key
	if isVlog {
		size += vlogPtrSize
	} else {
		size += valLen
	}
	return size
}

// encodeLeafCell writes a leaf cell into dst and returns bytes written.
func encodeLeafCell(dst []byte, key, value []byte, isVlog bool, vlogOff uint64, vlogLen uint32) int {
	binary.LittleEndian.PutUint16(dst[0:2], uint16(len(key)))
	off := 4 + len(key)

	if isVlog {
		binary.LittleEndian.PutUint16(dst[2:4], valLenVlog)
		copy(dst[4:], key)
		binary.LittleEndian.PutUint64(dst[off:off+8], vlogOff)
		binary.LittleEndian.PutUint32(dst[off+8:off+12], vlogLen)
		return off + vlogPtrSize
	}

	binary.LittleEndian.PutUint16(dst[2:4], uint16(len(value)))
	copy(dst[4:], key)
	copy(dst[off:], value)
	return off + len(value)
}

// decodeLeafCell reads a leaf cell from src and returns it with bytes consumed.
// Inline bounds checks instead of assert() to avoid variadic boxing allocations.
func decodeLeafCell(src []byte) (leafCell, int) {
	if len(src) < 4 {
		panic(fmt.Sprintf("talon: leaf cell too short: %d bytes", len(src)))
	}
	keyLen := int(binary.LittleEndian.Uint16(src[0:2]))
	valLen := binary.LittleEndian.Uint16(src[2:4])

	if len(src) < 4+keyLen {
		panic(fmt.Sprintf("talon: leaf cell key overflow: need %d, have %d", 4+keyLen, len(src)))
	}

	key := src[4 : 4+keyLen]
	off := 4 + keyLen

	if valLen == valLenVlog {
		if len(src) < off+vlogPtrSize {
			panic("talon: leaf cell vlog ptr overflow")
		}
		voff := binary.LittleEndian.Uint64(src[off : off+8])
		vlen := binary.LittleEndian.Uint32(src[off+8 : off+12])
		return leafCell{key: key, isVlog: true, vlogOff: voff, vlogLen: vlen}, off + vlogPtrSize
	}

	vl := int(valLen)
	if len(src) < off+vl {
		panic(fmt.Sprintf("talon: leaf cell value overflow: need %d, have %d", off+vl, len(src)))
	}
	value := src[off : off+vl]
	return leafCell{key: key, value: value}, off + vl
}

// --- Internal cell encoding ---
//
// Each internal cell:
//   [child_pgid:8] [key_len:2] [key_data...]
//
// The rightmost child has no key (just the pgid at the end of the cell list).

// internalCell is a parsed internal node cell.
type internalCell struct {
	child pageID
	key   []byte // nil for rightmost child
}

// internalCellSize returns the encoded size of an internal cell.
func internalCellSize(keyLen int) int {
	return 8 + 2 + keyLen // child_pgid + key_len + key
}

// encodeInternalCell writes an internal cell into dst and returns bytes written.
func encodeInternalCell(dst []byte, child pageID, key []byte) int {
	binary.LittleEndian.PutUint64(dst[0:8], uint64(child))
	binary.LittleEndian.PutUint16(dst[8:10], uint16(len(key)))
	copy(dst[10:], key)
	return 8 + 2 + len(key)
}

// decodeInternalCell reads an internal cell from src and returns it with bytes consumed.
// Inline bounds checks instead of assert() to avoid variadic boxing allocations.
func decodeInternalCell(src []byte) (internalCell, int) {
	if len(src) < 10 {
		panic(fmt.Sprintf("talon: internal cell too short: %d bytes", len(src)))
	}
	child := pageID(binary.LittleEndian.Uint64(src[0:8]))
	keyLen := int(binary.LittleEndian.Uint16(src[8:10]))
	if len(src) < 10+keyLen {
		panic("talon: internal cell key overflow")
	}
	var key []byte
	if keyLen > 0 {
		key = src[10 : 10+keyLen]
	}
	return internalCell{child: child, key: key}, 10 + keyLen
}

// --- Page serialization ---

// encodePage allocates a new buffer and encodes the page into it.
// Used by cold paths (initNew, etc). Hot paths use encodePageInto.
func encodePage(p *page, pageSize int) []byte {
	buf := make([]byte, pageSize)
	encodePageInto(buf, p, pageSize)
	return buf
}

// encodePageInto encodes a page into an existing buffer. Zero allocations.
//
// Page layout: [header:16][cells...][free space][slot_0:2][slot_1:2]...[slot_n:2]
// The slot directory at the page tail stores uint16 offsets of each cell within
// the cell data region, enabling O(log n) binary search without scanning.
func encodePageInto(dst []byte, p *page, pageSize int) {
	slotBytes := int(p.count) * 2
	if len(p.cellData)+slotBytes > pageSize-pageHeaderSize {
		panic(fmt.Sprintf("talon: encodePage: cell data %d + slots %d exceeds page capacity %d for page %d",
			len(p.cellData), slotBytes, pageSize-pageHeaderSize, p.id))
	}

	binary.LittleEndian.PutUint16(dst[0:2], p.flags)
	binary.LittleEndian.PutUint16(dst[2:4], p.count)
	binary.LittleEndian.PutUint32(dst[4:8], uint32(len(p.cellData))) // cellDataUsed
	binary.LittleEndian.PutUint64(dst[8:16], uint64(p.next))

	n := copy(dst[pageHeaderSize:], p.cellData)

	// Write slot directory at page tail.
	slotStart := pageSize - slotBytes
	for i := 0; i < int(p.count); i++ {
		binary.LittleEndian.PutUint16(dst[slotStart+i*2:], p.slots[i])
	}

	// Clear gap between cell data end and slot directory start.
	clear(dst[pageHeaderSize+n : slotStart])
}

// decodePage reads a page from a byte slice.
// Takes ownership of buf — cellData aliases buf[pageHeaderSize:] to avoid a copy.
// Callers must ensure buf is not shared (readPage already copies from mmap).
func decodePage(id pageID, buf []byte) *page {
	if len(buf) < pageHeaderSize {
		panic(fmt.Sprintf("talon: page buffer too small: %d", len(buf)))
	}
	count := int(binary.LittleEndian.Uint16(buf[2:4]))
	slotBytes := count * 2

	// Parse slot directory from the tail of the page.
	slotStart := len(buf) - slotBytes
	slots := make([]uint16, count)
	for i := 0; i < count; i++ {
		slots[i] = binary.LittleEndian.Uint16(buf[slotStart+i*2:])
	}

	return &page{
		id:       id,
		flags:    binary.LittleEndian.Uint16(buf[0:2]),
		count:    binary.LittleEndian.Uint16(buf[2:4]),
		next:     pageID(binary.LittleEndian.Uint64(buf[8:16])),
		cellData: buf[pageHeaderSize:slotStart], // alias buf, excludes slot directory
		slots:    slots,
	}
}
