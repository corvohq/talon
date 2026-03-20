// Package talon implements a purpose-built B+ tree storage engine for
// Raft-backed systems. It provides sorted key-value storage with efficient
// point reads and prefix scans, designed for single-writer workloads where
// Raft handles durability.
//
// Talon does not have a WAL, LSM compaction, MVCC, bloom filters, or
// concurrent writer support. These are unnecessary when Raft is the log
// and the FSM is single-threaded.
package talon

import (
	"fmt"
	"sync"
	"sync/atomic"
)

const batchPoolSize = 8

// DB is a persistent sorted key-value store backed by a B+ tree on disk.
//
// Concurrency: a single writer (via Batch.Commit) and multiple concurrent
// readers (via Get and read-only iterators) are supported. The write path
// holds an exclusive lock; readers hold a shared lock.
type DB struct {
	mu     sync.RWMutex
	tree   *btree
	file   *dbFile
	vlog   *valueLog
	opts   Options
	closed atomic.Bool

	// Batch pool: reuse Batch structs to reduce alloc pressure.
	poolMu    sync.Mutex
	batchPool [batchPoolSize]*Batch
	poolCount int
}

// Options configures a DB instance.
type Options struct {
	// PageSize is the B+ tree page size in bytes. Must be a power of 2,
	// minimum 4096. Default: 4096.
	PageSize int

	// InlineThreshold is the maximum value size stored inline in leaf pages.
	// Values larger than this are written to the value log. Default: 1024.
	InlineThreshold int

	// GrowBytes is the number of bytes to grow the tree file by when more
	// pages are needed. Default: 64MB.
	GrowBytes int64

	// CheckInvariants enables full B+ tree invariant checking after every
	// Batch.Commit. Expensive — use only in testing and simulation.
	CheckInvariants bool

	// FS is the virtual filesystem for all I/O operations.
	// Default: DefaultFS (wraps os.*). Set to a FaultFS for simulation.
	FS FS
}

func (o *Options) setDefaults() {
	if o.FS == nil {
		o.FS = DefaultFS{}
	}
	if o.PageSize == 0 {
		o.PageSize = 4096
	}
	if o.InlineThreshold == 0 {
		o.InlineThreshold = 1024
	}
	if o.GrowBytes == 0 {
		o.GrowBytes = 64 * 1024 * 1024
	}
}

// Open opens or creates a DB at the given path.
func Open(path string, opts *Options) (*DB, error) {
	o := Options{}
	if opts != nil {
		o = *opts
	}
	o.setDefaults()

	if o.PageSize < 4096 || o.PageSize&(o.PageSize-1) != 0 {
		return nil, fmt.Errorf("talon: page size must be a power of 2 >= 4096, got %d", o.PageSize)
	}

	f, err := openDBFile(o.FS, path, o.PageSize, o.GrowBytes)
	if err != nil {
		return nil, fmt.Errorf("talon: open db file: %w", err)
	}

	vl, err := openValueLog(o.FS, path+".vlog")
	if err != nil {
		f.close()
		return nil, fmt.Errorf("talon: open value log: %w", err)
	}

	tree := newBtree(f, o.PageSize)

	return &DB{
		tree: tree,
		file: f,
		vlog: vl,
		opts: o,
	}, nil
}

// Get returns the value for key, or nil if not found.
// Safe for concurrent use with other Gets and with Batch.Commit.
// Returns nil if the DB has been closed.
func (db *DB) Get(key []byte) []byte {
	if db.closed.Load() {
		return nil
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.tree.get(key, db.vlog)
}

// NewBatch creates a new write batch. All mutations are buffered in memory
// until Commit is called. Reads within the batch see buffered writes.
//
// A batch must not be used after Commit or Close.
func (db *DB) NewBatch() *Batch {
	db.poolMu.Lock()
	if db.poolCount > 0 {
		db.poolCount--
		b := db.batchPool[db.poolCount]
		db.batchPool[db.poolCount] = nil
		db.poolMu.Unlock()
		b.db = db
		b.committed = false
		b.writes = b.writes[:0]
		b.deleteRanges = b.deleteRanges[:0]
		b.sorted = b.sorted[:0]
		b.sortedAt = 0
		b.arena = b.arena[:0]
		return b
	}
	db.poolMu.Unlock()

	return &Batch{
		db:     db,
		writes: make([]mutation, 0, 64),
	}
}

// CloseBatch returns the batch to the pool for reuse. Call this after
// Commit instead of letting the batch be garbage collected.
func (db *DB) CloseBatch(b *Batch) {
	b.committed = true
	db.poolMu.Lock()
	if db.poolCount < batchPoolSize {
		db.batchPool[db.poolCount] = b
		db.poolCount++
	}
	db.poolMu.Unlock()
}

// Checkpoint writes all state to disk and copies the tree file and value log
// to the given directory for use in a Raft snapshot. Call between FSM applies.
func (db *DB) Checkpoint(dir string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if err := db.opts.FS.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("talon: checkpoint mkdir: %w", err)
	}

	if err := db.file.copyTo(dir + "/talon.db"); err != nil {
		return fmt.Errorf("talon: checkpoint tree: %w", err)
	}

	if err := db.vlog.copyTo(dir + "/talon.vlog"); err != nil {
		return fmt.Errorf("talon: checkpoint vlog: %w", err)
	}

	return nil
}

// Restore replaces the current DB state from a snapshot directory.
func (db *DB) Restore(dir string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if err := db.file.restoreFrom(dir + "/talon.db"); err != nil {
		return fmt.Errorf("talon: restore tree: %w", err)
	}

	if err := db.vlog.restoreFrom(dir + "/talon.vlog"); err != nil {
		return fmt.Errorf("talon: restore vlog: %w", err)
	}

	db.tree = newBtree(db.file, db.opts.PageSize)
	return nil
}

// Close closes the database files. Subsequent Commits are silently ignored.
func (db *DB) Close() error {
	db.closed.Store(true)
	db.mu.Lock()
	defer db.mu.Unlock()

	var firstErr error
	if err := db.file.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := db.vlog.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
