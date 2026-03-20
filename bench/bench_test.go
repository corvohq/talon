// Package bench compares Talon against other KV stores on identical workloads.
//
// Run:
//
//	go test -bench=. -benchmem -count=3 -timeout 300s
//
// These benchmarks are inherently imprecise — each engine has different
// durability guarantees, data structures, and concurrency models. Talon
// is purpose-built for single-writer Raft workloads (no WAL, no MVCC),
// so it trades generality for speed in that specific use case.
package bench

import (
	"fmt"
	"os"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/corvohq/talon"
	badger "github.com/dgraph-io/badger/v4"
	bolt "go.etcd.io/bbolt"
)

// --- Adapters ---
// Each adapter wraps a KV store with a uniform interface for benchmarking.

type kvAdapter interface {
	Set(key, value []byte)
	Get(key []byte) []byte
	Delete(key []byte)
	Scan(lower, upper []byte, fn func(k, v []byte))
	Flush() // commit / sync batch
	Close()
}

// --- Talon ---

type talonAdapter struct {
	db    *talon.DB
	batch *talon.Batch
}

func newTalon(dir string) kvAdapter {
	db, err := talon.Open(dir+"/talon.db", nil)
	if err != nil {
		panic(err)
	}
	return &talonAdapter{db: db, batch: db.NewBatch()}
}

func (a *talonAdapter) Set(key, value []byte)   { a.batch.Set(key, value) }
func (a *talonAdapter) Get(key []byte) []byte    { return a.batch.Get(key) }
func (a *talonAdapter) Delete(key []byte)        { a.batch.Delete(key) }
func (a *talonAdapter) Scan(lower, upper []byte, fn func(k, v []byte)) {
	iter := a.batch.NewIter(lower, upper)
	for iter.First(); iter.Valid(); iter.Next() {
		fn(iter.Key(), iter.Value())
	}
	iter.Close()
}
func (a *talonAdapter) Flush() {
	a.batch.Commit()
	a.db.CloseBatch(a.batch)
	a.batch = a.db.NewBatch()
}
func (a *talonAdapter) Close() {
	a.db.CloseBatch(a.batch)
	a.db.Close()
}

// --- Pebble ---

type pebbleAdapter struct {
	db    *pebble.DB
	batch *pebble.Batch
}

func newPebble(dir string) kvAdapter {
	db, err := pebble.Open(dir+"/pebble", &pebble.Options{
		// NoSync matches Talon's durability model (Raft is the WAL).
		DisableWAL: true,
	})
	if err != nil {
		panic(err)
	}
	return &pebbleAdapter{db: db, batch: db.NewBatch()}
}

func (a *pebbleAdapter) Set(key, value []byte) { _ = a.batch.Set(key, value, nil) }
func (a *pebbleAdapter) Get(key []byte) []byte {
	v, closer, err := a.batch.Get(key)
	if err != nil {
		return nil
	}
	out := make([]byte, len(v))
	copy(out, v)
	closer.Close()
	return out
}
func (a *pebbleAdapter) Delete(key []byte) { _ = a.batch.Delete(key, nil) }
func (a *pebbleAdapter) Scan(lower, upper []byte, fn func(k, v []byte)) {
	// Use db.NewIter so scans work on committed data (batch may be fresh/empty).
	iter, err := a.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		panic(err)
	}
	for iter.First(); iter.Valid(); iter.Next() {
		fn(iter.Key(), iter.Value())
	}
	_ = iter.Close()
}
func (a *pebbleAdapter) Flush() {
	_ = a.batch.Commit(pebble.NoSync)
	a.batch = a.db.NewBatch()
}
func (a *pebbleAdapter) Close() {
	_ = a.batch.Close()
	_ = a.db.Close()
}

// --- bbolt ---

type bboltAdapter struct {
	db      *bolt.DB
	pending map[string][]byte // buffer writes for batch commit
	bucket  []byte
}

func newBbolt(dir string) kvAdapter {
	db, err := bolt.Open(dir+"/bbolt.db", 0600, &bolt.Options{
		NoSync:         true, // match Talon's durability model
		NoFreelistSync: true,
	})
	if err != nil {
		panic(err)
	}
	bucket := []byte("bench")
	_ = db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucket)
		return err
	})
	return &bboltAdapter{db: db, pending: make(map[string][]byte), bucket: bucket}
}

func (a *bboltAdapter) Set(key, value []byte) {
	a.pending[string(key)] = append([]byte{}, value...)
}
func (a *bboltAdapter) Get(key []byte) []byte {
	// Check pending writes first.
	if v, ok := a.pending[string(key)]; ok {
		return v
	}
	var out []byte
	_ = a.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(a.bucket).Get(key)
		if v != nil {
			out = make([]byte, len(v))
			copy(out, v)
		}
		return nil
	})
	return out
}
func (a *bboltAdapter) Delete(key []byte) {
	a.pending[string(key)] = nil // nil = delete sentinel
}
func (a *bboltAdapter) Scan(lower, upper []byte, fn func(k, v []byte)) {
	// Flush pending first so scan sees them.
	a.Flush()
	_ = a.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(a.bucket).Cursor()
		for k, v := c.Seek(lower); k != nil; k, v = c.Next() {
			if upper != nil && string(k) >= string(upper) {
				break
			}
			fn(k, v)
		}
		return nil
	})
}
func (a *bboltAdapter) Flush() {
	if len(a.pending) == 0 {
		return
	}
	_ = a.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(a.bucket)
		for k, v := range a.pending {
			if v == nil {
				_ = b.Delete([]byte(k))
			} else {
				_ = b.Put([]byte(k), v)
			}
		}
		return nil
	})
	a.pending = make(map[string][]byte)
}
func (a *bboltAdapter) Close() {
	a.db.Close()
}

// --- Badger ---

type badgerAdapter struct {
	db    *badger.DB
	batch *badger.WriteBatch
}

func newBadger(dir string) kvAdapter {
	opts := badger.DefaultOptions(dir + "/badger")
	opts.Logger = nil
	opts.SyncWrites = false // match Talon's durability model
	db, err := badger.Open(opts)
	if err != nil {
		panic(err)
	}
	return &badgerAdapter{db: db, batch: db.NewWriteBatch()}
}

func (a *badgerAdapter) Set(key, value []byte) { _ = a.batch.Set(key, value) }
func (a *badgerAdapter) Get(key []byte) []byte {
	var out []byte
	_ = a.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err != nil {
			return err
		}
		out, _ = item.ValueCopy(nil)
		return nil
	})
	return out
}
func (a *badgerAdapter) Delete(key []byte) { _ = a.batch.Delete(key) }
func (a *badgerAdapter) Scan(lower, upper []byte, fn func(k, v []byte)) {
	_ = a.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = nil
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(lower); it.Valid(); it.Next() {
			item := it.Item()
			k := item.Key()
			if upper != nil && string(k) >= string(upper) {
				break
			}
			_ = item.Value(func(v []byte) error {
				fn(k, v)
				return nil
			})
		}
		return nil
	})
}
func (a *badgerAdapter) Flush() {
	_ = a.batch.Flush()
	a.batch = a.db.NewWriteBatch()
}
func (a *badgerAdapter) Close() {
	a.batch.Cancel()
	a.db.Close()
}

// --- Benchmark helpers ---

type engineFactory struct {
	name string
	new  func(dir string) kvAdapter
}

var engines = []engineFactory{
	{"Talon", newTalon},
	{"Pebble", newPebble},
	{"Bbolt", newBbolt},
	{"Badger", newBadger},
}

func setupDir(b *testing.B, name string) string {
	dir, err := os.MkdirTemp("", "kvbench-"+name+"-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// --- Benchmarks ---

// BenchmarkInsert measures single key insert + commit.
func BenchmarkInsert(b *testing.B) {
	for _, e := range engines {
		b.Run(e.name, func(b *testing.B) {
			dir := setupDir(b, e.name)
			kv := e.new(dir)
			defer kv.Close()

			var keyBuf, valBuf [32]byte
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				kv.Set(
					fmt.Appendf(keyBuf[:0], "key-%010d", i),
					fmt.Appendf(valBuf[:0], "value-%010d", i),
				)
				kv.Flush()
			}
		})
	}
}

// BenchmarkBatchInsert100 measures 100 key batch insert + commit.
func BenchmarkBatchInsert100(b *testing.B) {
	for _, e := range engines {
		b.Run(e.name, func(b *testing.B) {
			dir := setupDir(b, e.name)
			kv := e.new(dir)
			defer kv.Close()

			var keyBuf, valBuf [32]byte
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j := 0; j < 100; j++ {
					n := i*100 + j
					kv.Set(
						fmt.Appendf(keyBuf[:0], "key-%010d", n),
						fmt.Appendf(valBuf[:0], "value-%010d", n),
					)
				}
				kv.Flush()
			}
		})
	}
}

// BenchmarkGet measures point reads against 100K pre-populated keys.
func BenchmarkGet(b *testing.B) {
	for _, e := range engines {
		b.Run(e.name, func(b *testing.B) {
			dir := setupDir(b, e.name)
			kv := e.new(dir)
			defer kv.Close()

			var keyBuf, valBuf [32]byte
			for i := 0; i < 100000; i++ {
				kv.Set(
					fmt.Appendf(keyBuf[:0], "key-%010d", i),
					fmt.Appendf(valBuf[:0], "value-%010d", i),
				)
			}
			kv.Flush()

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				kv.Get(fmt.Appendf(keyBuf[:0], "key-%010d", i%100000))
			}
		})
	}
}

// BenchmarkScan measures iterating 100 keys from a 100K key dataset.
func BenchmarkScan(b *testing.B) {
	for _, e := range engines {
		b.Run(e.name, func(b *testing.B) {
			dir := setupDir(b, e.name)
			kv := e.new(dir)
			defer kv.Close()

			var keyBuf, valBuf [32]byte
			for i := 0; i < 100000; i++ {
				kv.Set(
					fmt.Appendf(keyBuf[:0], "key-%010d", i),
					fmt.Appendf(valBuf[:0], "value-%010d", i),
				)
			}
			kv.Flush()

			var lowerBuf, upperBuf [32]byte
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				start := (i * 100) % 99900
				lower := fmt.Appendf(lowerBuf[:0], "key-%010d", start)
				upper := fmt.Appendf(upperBuf[:0], "key-%010d", start+100)
				kv.Scan(lower, upper, func(k, v []byte) {})
			}
		})
	}
}

// BenchmarkApplyPipeline models Corvo's FSM apply pattern: 64 interleaved
// Set/Get/Iterate operations within a single batch, then commit.
func BenchmarkApplyPipeline(b *testing.B) {
	for _, e := range engines {
		b.Run(e.name, func(b *testing.B) {
			dir := setupDir(b, e.name)
			kv := e.new(dir)
			defer kv.Close()

			var keyBuf, valBuf [32]byte
			// Pre-populate with 10K keys.
			for i := 0; i < 10000; i++ {
				kv.Set(
					fmt.Appendf(keyBuf[:0], "j|%010d", i),
					fmt.Appendf(valBuf[:0], "val-%010d", i),
				)
			}
			kv.Flush()

			var lowerBuf, upperBuf [32]byte
			const opsPerBatch = 64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for op := 0; op < opsPerBatch; op++ {
					base := (i*opsPerBatch + op) * 5

					for k := 0; k < 5; k++ {
						kv.Set(
							fmt.Appendf(keyBuf[:0], "j|%010d", 10000+base+k),
							fmt.Appendf(valBuf[:0], "payload-%010d", base+k),
						)
					}

					_ = kv.Get(fmt.Appendf(keyBuf[:0], "j|%010d", 10000+base))
					_ = kv.Get(fmt.Appendf(keyBuf[:0], "j|%010d", 10000+base+1))

					lower := fmt.Appendf(lowerBuf[:0], "j|%010d", base%10000)
					upper := fmt.Appendf(upperBuf[:0], "j|%010d", base%10000+10)
					kv.Scan(lower, upper, func(k, v []byte) {})
				}
				kv.Flush()
			}
		})
	}
}
