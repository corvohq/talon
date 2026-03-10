package talon

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// Value log: append-only file for large values (job payloads up to 256KB).
//
// Layout:
//   [0:4]   magic "TVLG"
//   [4:8]   version uint32
//   [8:16]  reserved
//   [16:..] entries: [len:4][data...]
//
// Entries are never modified or deleted. Dead entries become garbage,
// reclaimed during Raft snapshot compaction.

const (
	vlogMagic      = "TVLG"
	vlogVersion    = 1
	vlogHeaderSize = 16
)

type valueLog struct {
	f    *os.File
	size int64 // current append position
}

func openValueLog(path string) (*valueLog, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}

	vl := &valueLog{f: f, size: info.Size()}

	if vl.size == 0 {
		// Initialize header.
		hdr := make([]byte, vlogHeaderSize)
		copy(hdr[0:4], vlogMagic)
		binary.LittleEndian.PutUint32(hdr[4:8], vlogVersion)
		if _, err := f.WriteAt(hdr, 0); err != nil {
			f.Close()
			return nil, fmt.Errorf("write vlog header: %w", err)
		}
		vl.size = vlogHeaderSize
	} else {
		// Validate header.
		hdr := make([]byte, vlogHeaderSize)
		if _, err := f.ReadAt(hdr, 0); err != nil {
			f.Close()
			return nil, fmt.Errorf("read vlog header: %w", err)
		}
		assert(string(hdr[0:4]) == vlogMagic, "vlog: bad magic: %q", hdr[0:4])
		assert(binary.LittleEndian.Uint32(hdr[4:8]) == vlogVersion, "vlog: unsupported version")
	}

	return vl, nil
}

// append writes data to the value log and returns the offset and length.
func (vl *valueLog) append(data []byte) (offset uint64, length uint32) {
	assert(len(data) > 0, "vlog: cannot append empty value")
	assert(len(data) <= maxVlogEntry, "vlog: value too large: %d > %d", len(data), maxVlogEntry)

	// Write [len:4][data...].
	entry := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(entry[0:4], uint32(len(data)))
	copy(entry[4:], data)

	writeOffset := vl.size
	_, err := vl.f.WriteAt(entry, writeOffset)
	assert(err == nil, "vlog append failed: %v", err)

	vl.size += int64(len(entry))
	return uint64(writeOffset), uint32(len(data))
}

// read returns the value at the given offset.
func (vl *valueLog) read(offset uint64, length uint32) []byte {
	assert(int64(offset)+int64(4+length) <= vl.size,
		"vlog read past end: offset=%d len=%d size=%d", offset, length, vl.size)

	// Read [len:4][data...].
	entry := make([]byte, 4+length)
	_, err := vl.f.ReadAt(entry, int64(offset))
	assert(err == nil, "vlog read failed: offset=%d err=%v", offset, err)

	storedLen := binary.LittleEndian.Uint32(entry[0:4])
	assert(storedLen == length,
		"vlog length mismatch: stored=%d expected=%d offset=%d", storedLen, length, offset)

	return entry[4 : 4+length]
}

// copyTo copies the value log to dst path.
func (vl *valueLog) copyTo(dst string) error {
	if err := vl.f.Sync(); err != nil {
		return fmt.Errorf("sync vlog before copy: %w", err)
	}

	src, err := os.Open(vl.f.Name())
	if err != nil {
		return err
	}
	defer src.Close()

	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}

	if _, err := io.CopyN(out, src, vl.size); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// restoreFrom replaces the value log with the snapshot at src path.
func (vl *valueLog) restoreFrom(src string) error {
	vl.f.Close()

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := vl.f.Name() + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, vl.f.Name()); err != nil {
		return err
	}

	f, err := os.OpenFile(vl.f.Name(), os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	vl.f = f
	vl.size = info.Size()
	return nil
}

func (vl *valueLog) close() error {
	if vl.f != nil {
		return vl.f.Close()
	}
	return nil
}

// Resource limits.
const maxVlogEntry = 256 * 1024 // 256KB max payload
