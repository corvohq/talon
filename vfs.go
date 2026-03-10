package talon

import (
	"io"
	"os"
)

// FS is a virtual filesystem interface for talon's I/O operations.
// Production uses DefaultFS (wrapping os.*). Simulators can inject
// faults via a custom implementation.
type FS interface {
	Open(name string, flag int, perm os.FileMode) (File, error)
	Remove(name string) error
	Rename(old, new string) error
	Stat(name string) (os.FileInfo, error)
	MkdirAll(name string, perm os.FileMode) error
}

// File is the interface for talon's file operations.
// *os.File satisfies this interface.
type File interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Stat() (os.FileInfo, error)
	Sync() error
	Close() error
}

// DefaultFS wraps the os package. Used in production.
type DefaultFS struct{}

func (DefaultFS) Open(name string, flag int, perm os.FileMode) (File, error) {
	return os.OpenFile(name, flag, perm)
}

func (DefaultFS) Remove(name string) error        { return os.Remove(name) }
func (DefaultFS) Rename(old, new string) error     { return os.Rename(old, new) }
func (DefaultFS) Stat(name string) (os.FileInfo, error) { return os.Stat(name) }
func (DefaultFS) MkdirAll(name string, perm os.FileMode) error { return os.MkdirAll(name, perm) }

// copyFileN copies n bytes from src to dst starting at offset 0 in both.
// Uses ReadAt/WriteAt so it works with any File implementation.
func copyFileN(dst, src File, n int64) error {
	buf := make([]byte, 32*1024)
	off := int64(0)
	for off < n {
		sz := int64(len(buf))
		if sz > n-off {
			sz = n - off
		}
		nr, err := src.ReadAt(buf[:sz], off)
		if err != nil && err != io.EOF {
			return err
		}
		if nr == 0 {
			break
		}
		if _, err := dst.WriteAt(buf[:nr], off); err != nil {
			return err
		}
		off += int64(nr)
	}
	return nil
}

// copyFileAll copies all bytes from src to dst starting at offset 0.
func copyFileAll(dst, src File, srcSize int64) error {
	return copyFileN(dst, src, srcSize)
}
