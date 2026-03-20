package talon

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// dbFile manages the tree file on disk. Pages are read/written by page ID
// at offset pageID * pageSize. The file grows in chunks to amortize
// ftruncate syscalls.
type dbFile struct {
	fs        FS
	path      string
	f         File
	pageSize  int
	growBytes int64
	fileSize  int64
	meta      *meta  // current committed meta
	data      []byte // mmap'd read-only view of the file (nil if unavailable)
	metaBuf   []byte // reusable buffer for meta page writes
}

func openDBFile(fs FS, path string, pageSize int, growBytes int64) (*dbFile, error) {
	f, err := fs.Open(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}

	df := &dbFile{
		fs:        fs,
		path:      path,
		f:         f,
		pageSize:  pageSize,
		growBytes: growBytes,
		fileSize:  info.Size(),
	}

	// Read existing meta or initialize a new database.
	if df.fileSize >= int64(pageSize)*2 {
		df.meta = readMeta(df)
	}

	if df.meta == nil {
		// New database: allocate meta pages (0, 1) and an empty root leaf (2).
		if err := df.initNew(pageSize); err != nil {
			f.Close()
			return nil, err
		}
	}

	if err := df.mmapFile(); err != nil {
		f.Close()
		return nil, err
	}

	return df, nil
}

// mmapFile establishes a read-only mmap of the tree file.
// Only works when the underlying file is *os.File; otherwise a no-op
// and reads fall back to ReadAt.
func (df *dbFile) mmapFile() error {
	if df.fileSize == 0 {
		return nil
	}
	osFile, ok := df.f.(*os.File)
	if !ok {
		return nil // non-OS file (e.g. FaultFS), skip mmap
	}
	data, err := syscall.Mmap(int(osFile.Fd()), 0, int(df.fileSize), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mmap(%d bytes): %w", df.fileSize, err)
	}
	df.data = data
	return nil
}

// munmapFile releases the mmap.
func (df *dbFile) munmapFile() {
	if df.data != nil {
		syscall.Munmap(df.data)
		df.data = nil
	}
}

// remapFile re-establishes the mmap after a file size change.
func (df *dbFile) remapFile() error {
	df.munmapFile()
	return df.mmapFile()
}

// readPageRaw returns a read-only slice of raw page bytes from the mmap.
// Zero allocations, zero syscalls. Returns nil if mmap is unavailable
// or page is out of range.
func (df *dbFile) readPageRaw(id pageID) []byte {
	if df.data == nil {
		return nil
	}
	offset := int64(id) * int64(df.pageSize)
	end := offset + int64(df.pageSize)
	if end > int64(len(df.data)) {
		return nil
	}
	return df.data[offset:end]
}

// initNew creates a fresh database with meta pages and an empty root leaf.
func (df *dbFile) initNew(pageSize int) error {
	// Grow file to hold at least 3 pages (meta0, meta1, root leaf).
	minSize := int64(pageSize) * 3
	if df.fileSize < minSize {
		if err := df.grow(minSize); err != nil {
			return err
		}
	}

	// Write empty root leaf at page 2.
	rootPage := &page{
		id:       2,
		flags:    pageTypeLeaf,
		count:    0,
		cellData: make([]byte, 0),
	}
	df.writePage(rootPage)

	// Write initial meta to both pages.
	m := &meta{
		pageSize:  uint32(pageSize),
		pageCount: 3,
		root:      2,
		freelist:  invalidPageID,
		txID:      1,
		vlogSize:  0,
	}
	df.meta = m
	df.writeMetaPage(0, m)
	df.writeMetaPage(1, m)

	return nil
}

// readPage reads a full page by ID. Returns a pageSize byte slice.
// Uses mmap when available to avoid pread syscalls.
func (df *dbFile) readPage(id pageID) []byte {
	if df.data != nil {
		raw := df.readPageRaw(id)
		if raw != nil {
			buf := make([]byte, df.pageSize)
			copy(buf, raw)
			return buf
		}
	}
	offset := int64(id) * int64(df.pageSize)
	if offset+int64(df.pageSize) > df.fileSize {
		return nil
	}
	buf := make([]byte, df.pageSize)
	n, err := df.f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil
	}
	if n < df.pageSize {
		return nil
	}
	return buf
}

// writePage writes a page to disk at its page ID offset. No fsync.
func (df *dbFile) writePage(p *page) {
	encoded := encodePage(p, df.pageSize)
	offset := int64(p.id) * int64(df.pageSize)

	// Grow file if needed.
	needed := offset + int64(df.pageSize)
	if needed > df.fileSize {
		if err := df.grow(needed); err != nil {
			panic("talon: file grow failed: " + err.Error())
		}
	}

	_, err := df.f.WriteAt(encoded, offset)
	if err != nil {
		panic(fmt.Sprintf("talon: page write failed: page=%d err=%v", p.id, err))
	}
}

// writePageBuf writes a pre-encoded page buffer to disk. No fsync.
func (df *dbFile) writePageBuf(id pageID, buf []byte) {
	offset := int64(id) * int64(df.pageSize)

	needed := offset + int64(df.pageSize)
	if needed > df.fileSize {
		if err := df.grow(needed); err != nil {
			panic("talon: file grow failed: " + err.Error())
		}
	}

	_, err := df.f.WriteAt(buf, offset)
	if err != nil {
		panic(fmt.Sprintf("talon: page write failed: page=%d err=%v", id, err))
	}
}

// writeMetaPage writes the meta to the given meta page slot (0 or 1).
func (df *dbFile) writeMetaPage(slot int, m *meta) {
	if slot != 0 && slot != 1 {
		panic(fmt.Sprintf("talon: meta page slot must be 0 or 1, got %d", slot))
	}
	if len(df.metaBuf) < df.pageSize {
		df.metaBuf = make([]byte, df.pageSize)
	}
	encodeMetaInto(df.metaBuf, m)
	offset := int64(slot) * int64(df.pageSize)
	_, err := df.f.WriteAt(df.metaBuf, offset)
	if err != nil {
		panic(fmt.Sprintf("talon: meta write failed: slot=%d err=%v", slot, err))
	}
}

// allocPage returns the next available page ID and increments the page count.
// If the freelist has pages, pop from there. Otherwise grow the file.
func (df *dbFile) allocPage() pageID {
	// TODO: pop from freelist first
	id := pageID(df.meta.pageCount)
	df.meta.pageCount++

	needed := int64(df.meta.pageCount) * int64(df.pageSize)
	if needed > df.fileSize {
		err := df.grow(needed)
		assert(err == nil, "file grow for alloc failed: %v", err)
	}
	return id
}

// freePage returns a page to the freelist for reuse.
func (df *dbFile) freePage(id pageID) {
	assert(id >= 2, "cannot free meta page %d", id)
	// TODO: implement freelist
	_ = id
}

// grow extends the file to at least minSize, growing by growBytes chunks.
func (df *dbFile) grow(minSize int64) error {
	newSize := df.fileSize
	if newSize < minSize {
		// Grow in chunks.
		chunks := (minSize - newSize + df.growBytes - 1) / df.growBytes
		newSize += chunks * df.growBytes
	}
	if err := df.f.Truncate(newSize); err != nil {
		return fmt.Errorf("truncate to %d: %w", newSize, err)
	}
	df.fileSize = newSize

	// Re-establish mmap if it was previously active.
	if df.data != nil {
		return df.remapFile()
	}
	return nil
}

// copyTo copies the entire tree file to dst path.
func (df *dbFile) copyTo(dst string) error {
	// Flush OS buffers for this file.
	if err := df.f.Sync(); err != nil {
		return fmt.Errorf("sync before copy: %w", err)
	}

	// Open source for reading (separate handle to avoid seek conflicts).
	src, err := df.fs.Open(df.path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp := dst + ".tmp"
	out, err := df.fs.Open(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}

	// Only copy up to pageCount * pageSize (not the pre-allocated tail).
	activeSize := int64(df.meta.pageCount) * int64(df.pageSize)
	if err := copyFileN(out, src, activeSize); err != nil {
		out.Close()
		df.fs.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		df.fs.Remove(tmp)
		return err
	}
	return df.fs.Rename(tmp, dst)
}

// restoreFrom replaces the tree file with the snapshot at src path.
func (df *dbFile) restoreFrom(src string) error {
	df.munmapFile()
	df.f.Close()

	in, err := df.fs.Open(src, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	inInfo, err := in.Stat()
	if err != nil {
		in.Close()
		return err
	}
	inSize := inInfo.Size()

	tmp := df.path + ".tmp"
	out, err := df.fs.Open(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		in.Close()
		return err
	}
	if err := copyFileAll(out, in, inSize); err != nil {
		out.Close()
		in.Close()
		df.fs.Remove(tmp)
		return err
	}
	out.Close()
	in.Close()

	if err := df.fs.Rename(tmp, df.path); err != nil {
		return err
	}

	// Reopen.
	f, err := df.fs.Open(df.path, os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	df.f = f
	df.fileSize = info.Size()
	df.meta = readMeta(df)
	assert(df.meta != nil, "restored file has no valid meta page")
	return df.mmapFile()
}

func (df *dbFile) close() error {
	df.munmapFile()
	if df.f != nil {
		return df.f.Close()
	}
	return nil
}
