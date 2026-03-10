package talon

import (
	"encoding/binary"
	"fmt"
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
	fs   FS
	path string
	f    File
	size int64 // current append position
}

func openValueLog(fs FS, path string) (*valueLog, error) {
	f, err := fs.Open(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}

	vl := &valueLog{fs: fs, path: path, f: f, size: info.Size()}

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
	if len(data) == 0 {
		panic("talon: vlog: cannot append empty value")
	}
	if len(data) > maxVlogEntry {
		panic(fmt.Sprintf("talon: vlog: value too large: %d > %d", len(data), maxVlogEntry))
	}

	// Write [len:4][data...].
	entry := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(entry[0:4], uint32(len(data)))
	copy(entry[4:], data)

	writeOffset := vl.size
	_, err := vl.f.WriteAt(entry, writeOffset)
	if err != nil {
		panic(fmt.Sprintf("talon: vlog append failed: %v", err))
	}

	vl.size += int64(len(entry))
	return uint64(writeOffset), uint32(len(data))
}

// read returns the value at the given offset.
func (vl *valueLog) read(offset uint64, length uint32) []byte {
	if int64(offset)+int64(4+length) > vl.size {
		panic(fmt.Sprintf("talon: vlog read past end: offset=%d len=%d size=%d", offset, length, vl.size))
	}

	// Read [len:4][data...].
	entry := make([]byte, 4+length)
	_, err := vl.f.ReadAt(entry, int64(offset))
	if err != nil {
		panic(fmt.Sprintf("talon: vlog read failed: offset=%d err=%v", offset, err))
	}

	storedLen := binary.LittleEndian.Uint32(entry[0:4])
	if storedLen != length {
		panic(fmt.Sprintf("talon: vlog length mismatch: stored=%d expected=%d offset=%d", storedLen, length, offset))
	}

	return entry[4 : 4+length]
}

// copyTo copies the value log to dst path.
func (vl *valueLog) copyTo(dst string) error {
	if err := vl.f.Sync(); err != nil {
		return fmt.Errorf("sync vlog before copy: %w", err)
	}

	src, err := vl.fs.Open(vl.path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp := dst + ".tmp"
	out, err := vl.fs.Open(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}

	if err := copyFileN(out, src, vl.size); err != nil {
		out.Close()
		vl.fs.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		vl.fs.Remove(tmp)
		return err
	}
	return vl.fs.Rename(tmp, dst)
}

// restoreFrom replaces the value log with the snapshot at src path.
func (vl *valueLog) restoreFrom(src string) error {
	vl.f.Close()

	in, err := vl.fs.Open(src, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	inInfo, err := in.Stat()
	if err != nil {
		in.Close()
		return err
	}
	inSize := inInfo.Size()

	tmp := vl.path + ".tmp"
	out, err := vl.fs.Open(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		in.Close()
		return err
	}
	if err := copyFileAll(out, in, inSize); err != nil {
		out.Close()
		in.Close()
		vl.fs.Remove(tmp)
		return err
	}
	out.Close()
	in.Close()

	if err := vl.fs.Rename(tmp, vl.path); err != nil {
		return err
	}

	f, err := vl.fs.Open(vl.path, os.O_RDWR, 0644)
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
