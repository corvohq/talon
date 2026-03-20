package talon

import (
	"encoding/binary"
	"hash/crc64"
)

// Meta page layout (page 0 and page 1, double-buffered):
//
//	[0:4]   magic     "TLON"
//	[4:8]   version   uint32
//	[8:12]  pageSize  uint32
//	[12:16] reserved
//	[16:24] pageCount uint64
//	[24:32] root      pageID
//	[32:40] freelist  pageID
//	[40:48] txID      uint64 (monotonic commit counter)
//	[48:56] vlogSize  uint64 (value log append position)
//	[56:64] checksum  uint64 (crc64 of bytes 0:56)

const (
	metaMagic   = "TLON"
	metaVersion = 1
	metaSize    = 64 // fixed header portion (rest is padding to pageSize)
)

var crcTable = crc64.MakeTable(crc64.ECMA)

type meta struct {
	pageSize  uint32
	pageCount uint64
	root      pageID
	freelist  pageID
	txID      uint64
	vlogSize  uint64
}

// encodeMeta writes the meta page into a newly allocated buffer.
func encodeMeta(m *meta, pageSize int) []byte {
	buf := make([]byte, pageSize)
	encodeMetaInto(buf, m)
	return buf
}

// encodeMetaInto encodes the meta page into an existing buffer. Zero allocations.
func encodeMetaInto(buf []byte, m *meta) {
	clear(buf)
	copy(buf[0:4], metaMagic)
	binary.LittleEndian.PutUint32(buf[4:8], metaVersion)
	binary.LittleEndian.PutUint32(buf[8:12], m.pageSize)
	// [12:16] reserved
	binary.LittleEndian.PutUint64(buf[16:24], m.pageCount)
	binary.LittleEndian.PutUint64(buf[24:32], uint64(m.root))
	binary.LittleEndian.PutUint64(buf[32:40], uint64(m.freelist))
	binary.LittleEndian.PutUint64(buf[40:48], m.txID)
	binary.LittleEndian.PutUint64(buf[48:56], m.vlogSize)

	checksum := crc64.Checksum(buf[0:56], crcTable)
	binary.LittleEndian.PutUint64(buf[56:64], checksum)
}

// decodeMeta reads a meta page. Returns nil if magic or checksum is invalid.
func decodeMeta(buf []byte) *meta {
	if len(buf) < metaSize {
		return nil
	}
	if string(buf[0:4]) != metaMagic {
		return nil
	}
	if binary.LittleEndian.Uint32(buf[4:8]) != metaVersion {
		return nil
	}

	stored := binary.LittleEndian.Uint64(buf[56:64])
	computed := crc64.Checksum(buf[0:56], crcTable)
	if stored != computed {
		return nil
	}

	return &meta{
		pageSize:  binary.LittleEndian.Uint32(buf[8:12]),
		pageCount: binary.LittleEndian.Uint64(buf[16:24]),
		root:      pageID(binary.LittleEndian.Uint64(buf[24:32])),
		freelist:  pageID(binary.LittleEndian.Uint64(buf[32:40])),
		txID:      binary.LittleEndian.Uint64(buf[40:48]),
		vlogSize:  binary.LittleEndian.Uint64(buf[48:56]),
	}
}

// readMeta reads both meta pages (0 and 1) and returns the one with the
// higher valid txID. Returns nil if neither is valid (new database).
func readMeta(f *dbFile) *meta {
	m0 := decodeMeta(f.readPage(0))
	m1 := decodeMeta(f.readPage(1))

	if m0 == nil && m1 == nil {
		return nil
	}
	if m0 == nil {
		return m1
	}
	if m1 == nil {
		return m0
	}
	// Both valid — use the one with the higher txID.
	if m1.txID > m0.txID {
		return m1
	}
	return m0
}
