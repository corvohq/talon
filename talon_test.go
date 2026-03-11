package talon

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"testing"
)

func tempDB(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(dir+"/test.db", &Options{CheckInvariants: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestGetEmpty(t *testing.T) {
	db := tempDB(t)
	v := db.Get([]byte("missing"))
	if v != nil {
		t.Fatalf("expected nil, got %q", v)
	}
}

func TestSetGet(t *testing.T) {
	db := tempDB(t)
	b := db.NewBatch()
	b.Set([]byte("hello"), []byte("world"))
	b.Commit()

	db.CheckInvariants()

	v := db.Get([]byte("hello"))
	if !bytes.Equal(v, []byte("world")) {
		t.Fatalf("expected %q, got %q", "world", v)
	}
}

func TestBatchReadYourWrites(t *testing.T) {
	db := tempDB(t)

	// Write initial value.
	b := db.NewBatch()
	b.Set([]byte("key"), []byte("v1"))
	b.Commit()

	// New batch: overwrite then read.
	b2 := db.NewBatch()
	b2.Set([]byte("key"), []byte("v2"))
	v := b2.Get([]byte("key"))
	if !bytes.Equal(v, []byte("v2")) {
		t.Fatalf("batch read-your-writes: expected %q, got %q", "v2", v)
	}
	b2.Close()
}

func TestBatchDeleteThenRead(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("key"), []byte("val"))
	b.Commit()

	// Delete in a new batch, read before commit — should return nil.
	b2 := db.NewBatch()
	b2.Delete([]byte("key"))
	if v := b2.Get([]byte("key")); v != nil {
		t.Fatalf("expected nil after delete, got %q", v)
	}
	b2.Close()

	// Original value should still be visible (batch was not committed).
	if v := db.Get([]byte("key")); !bytes.Equal(v, []byte("val")) {
		t.Fatalf("expected %q, got %q", "val", v)
	}
}

func TestBatchDeleteRangeOverride(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("a"), []byte("1"))
	b.Set([]byte("b"), []byte("2"))
	b.Set([]byte("c"), []byte("3"))
	b.Commit()

	// Delete range [a, d), then override "b" with a new value.
	b2 := db.NewBatch()
	b2.DeleteRange([]byte("a"), []byte("d"))
	b2.Set([]byte("b"), []byte("new"))

	// "a" and "c" should be nil (deleted by range).
	if v := b2.Get([]byte("a")); v != nil {
		t.Fatalf("a: expected nil, got %q", v)
	}
	if v := b2.Get([]byte("c")); v != nil {
		t.Fatalf("c: expected nil, got %q", v)
	}
	// "b" should reflect the override.
	if v := b2.Get([]byte("b")); !bytes.Equal(v, []byte("new")) {
		t.Fatalf("b: expected %q, got %q", "new", v)
	}
	b2.Close()
}

func TestBatchMultiWriteSameKeyCommit(t *testing.T) {
	db := tempDB(t)

	// Simulate the batch counter pattern: read-modify-write the same key
	// multiple times within a single batch, interspersed with writes to
	// other keys (like job headers, pending keys, etc.). The committed
	// value must be the last write, not an arbitrary earlier one.
	//
	// This catches unstable sort in Commit() dedup — when same-key
	// mutations are scattered among other writes, an unstable sort can
	// reorder them, causing dedup to keep a stale value.
	b := db.NewBatch()
	for i := 0; i < 4; i++ {
		b.Set([]byte(fmt.Sprintf("job-%d", i)), []byte(fmt.Sprintf("data-%d", i)))
		b.Set([]byte("counter"), []byte(fmt.Sprintf("%d", i+1)))
	}
	b.Commit()
	db.CheckInvariants()

	v := db.Get([]byte("counter"))
	if !bytes.Equal(v, []byte("4")) {
		t.Fatalf("expected last write %q, got %q", "4", v)
	}
}

func TestDelete(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("a"), []byte("1"))
	b.Set([]byte("b"), []byte("2"))
	b.Set([]byte("c"), []byte("3"))
	b.Commit()
	db.CheckInvariants()

	b2 := db.NewBatch()
	b2.Delete([]byte("b"))
	b2.Commit()
	db.CheckInvariants()

	if v := db.Get([]byte("a")); !bytes.Equal(v, []byte("1")) {
		t.Fatalf("a: expected %q, got %q", "1", v)
	}
	if v := db.Get([]byte("b")); v != nil {
		t.Fatalf("b: expected nil, got %q", v)
	}
	if v := db.Get([]byte("c")); !bytes.Equal(v, []byte("3")) {
		t.Fatalf("c: expected %q, got %q", "3", v)
	}
}

func TestDeleteRange(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	for i := 0; i < 10; i++ {
		b.Set([]byte(fmt.Sprintf("key-%02d", i)), []byte(fmt.Sprintf("val-%02d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Delete keys [key-03, key-07).
	b2 := db.NewBatch()
	b2.DeleteRange([]byte("key-03"), []byte("key-07"))
	b2.Commit()
	db.CheckInvariants()

	for i := 0; i < 10; i++ {
		k := []byte(fmt.Sprintf("key-%02d", i))
		v := db.Get(k)
		if i >= 3 && i < 7 {
			if v != nil {
				t.Fatalf("%s: expected nil, got %q", k, v)
			}
		} else {
			expected := []byte(fmt.Sprintf("val-%02d", i))
			if !bytes.Equal(v, expected) {
				t.Fatalf("%s: expected %q, got %q", k, expected, v)
			}
		}
	}
}

func TestIterator(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	for i := 0; i < 20; i++ {
		b.Set([]byte(fmt.Sprintf("k-%02d", i)), []byte(fmt.Sprintf("v-%02d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Iterate [k-05, k-15).
	b2 := db.NewBatch()
	iter := b2.NewIter([]byte("k-05"), []byte("k-15"))
	var keys []string
	for iter.First(); iter.Valid(); iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	iter.Close()
	b2.Close()

	if len(keys) != 10 {
		t.Fatalf("expected 10 keys, got %d: %v", len(keys), keys)
	}
	if keys[0] != "k-05" || keys[9] != "k-14" {
		t.Fatalf("unexpected range: %v", keys)
	}
}

func TestMergeIterator(t *testing.T) {
	db := tempDB(t)

	// Write initial data.
	b := db.NewBatch()
	b.Set([]byte("a"), []byte("1"))
	b.Set([]byte("c"), []byte("3"))
	b.Set([]byte("e"), []byte("5"))
	b.Commit()

	// Batch with overlapping writes and deletes.
	b2 := db.NewBatch()
	b2.Set([]byte("b"), []byte("2"))   // new key
	b2.Set([]byte("c"), []byte("33"))  // overwrite
	b2.Delete([]byte("e"))              // delete

	iter := b2.NewIter(nil, nil)
	var result []string
	for iter.First(); iter.Valid(); iter.Next() {
		result = append(result, fmt.Sprintf("%s=%s", iter.Key(), iter.Value()))
	}
	iter.Close()
	b2.Close()

	expected := []string{"a=1", "b=2", "c=33"}
	if len(result) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, result)
	}
	for i := range expected {
		if result[i] != expected[i] {
			t.Fatalf("at %d: expected %q, got %q", i, expected[i], result[i])
		}
	}
}

func TestMergeIteratorLastWriteWins(t *testing.T) {
	db := tempDB(t)

	// Same pattern as the Commit unstable-sort bug, but via iterator.
	// Interleave same-key writes with other keys so unstable sort could
	// reorder the same-key mutations.
	b := db.NewBatch()
	for i := 0; i < 4; i++ {
		b.Set([]byte(fmt.Sprintf("job-%d", i)), []byte(fmt.Sprintf("data-%d", i)))
		b.Set([]byte("counter"), []byte(fmt.Sprintf("%d", i+1)))
	}

	// Iterator should see counter=4 (last write), not an earlier value.
	iter := b.NewIter([]byte("counter"), []byte("counterz"))
	if !iter.First() {
		t.Fatal("expected counter in iterator")
	}
	if !bytes.Equal(iter.Value(), []byte("4")) {
		t.Fatalf("iterator: expected counter=%q, got %q", "4", iter.Value())
	}
	iter.Close()
	b.Close()
}

func TestIteratorEmptyRange(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("a"), []byte("1"))
	b.Set([]byte("z"), []byte("2"))
	b.Commit()

	// Range with no keys in it.
	b2 := db.NewBatch()
	iter := b2.NewIter([]byte("m"), []byte("n"))
	if iter.First() {
		t.Fatalf("expected empty range, got key %q", iter.Key())
	}
	iter.Close()
	b2.Close()
}

func TestIteratorUnboundedLower(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("b"), []byte("2"))
	b.Set([]byte("d"), []byte("4"))
	b.Set([]byte("f"), []byte("6"))
	b.Commit()

	// nil lower = start from beginning.
	b2 := db.NewBatch()
	iter := b2.NewIter(nil, []byte("e"))
	var keys []string
	for iter.First(); iter.Valid(); iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	iter.Close()
	b2.Close()

	if len(keys) != 2 || keys[0] != "b" || keys[1] != "d" {
		t.Fatalf("expected [b d], got %v", keys)
	}
}

func TestIteratorUnboundedBoth(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("x"), []byte("1"))
	b.Set([]byte("a"), []byte("2"))
	b.Set([]byte("m"), []byte("3"))
	b.Commit()

	// nil lower + nil upper = full scan.
	b2 := db.NewBatch()
	iter := b2.NewIter(nil, nil)
	var keys []string
	for iter.First(); iter.Valid(); iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	iter.Close()
	b2.Close()

	if len(keys) != 3 || keys[0] != "a" || keys[1] != "m" || keys[2] != "x" {
		t.Fatalf("expected [a m x], got %v", keys)
	}
}

func TestIteratorDeleteRangeVisibility(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	for i := 0; i < 10; i++ {
		b.Set([]byte(fmt.Sprintf("k-%02d", i)), []byte(fmt.Sprintf("v-%02d", i)))
	}
	b.Commit()

	// Delete range [k-03, k-07) in a new batch, then iterate.
	b2 := db.NewBatch()
	b2.DeleteRange([]byte("k-03"), []byte("k-07"))

	iter := b2.NewIter(nil, nil)
	var keys []string
	for iter.First(); iter.Valid(); iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	iter.Close()
	b2.Close()

	// Should see k-00..k-02, k-07..k-09 (6 keys, not 10).
	if len(keys) != 6 {
		t.Fatalf("expected 6 keys after delete range, got %d: %v", len(keys), keys)
	}
	if keys[0] != "k-00" || keys[2] != "k-02" || keys[3] != "k-07" || keys[5] != "k-09" {
		t.Fatalf("unexpected keys: %v", keys)
	}
}

func TestIteratorAcrossLeafSplits(t *testing.T) {
	db := tempDB(t)

	// Insert enough keys to force multiple leaf splits.
	b := db.NewBatch()
	n := 500
	for i := 0; i < n; i++ {
		b.Set([]byte(fmt.Sprintf("key-%04d", i)), []byte(fmt.Sprintf("val-%04d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Full scan should return all keys in order.
	b2 := db.NewBatch()
	iter := b2.NewIter(nil, nil)
	var keys []string
	for iter.First(); iter.Valid(); iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	iter.Close()
	b2.Close()

	if len(keys) != n {
		t.Fatalf("expected %d keys, got %d", n, len(keys))
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] <= keys[i-1] {
			t.Fatalf("keys not sorted at %d: %q <= %q", i, keys[i], keys[i-1])
		}
	}
	// Spot check first and last.
	if keys[0] != "key-0000" || keys[n-1] != "key-0499" {
		t.Fatalf("unexpected range: first=%q last=%q", keys[0], keys[n-1])
	}
}

func TestIteratorMergeBatchWithSplitTree(t *testing.T) {
	db := tempDB(t)

	// Build a tree with enough keys to have multiple leaves.
	b := db.NewBatch()
	for i := 0; i < 200; i++ {
		b.Set([]byte(fmt.Sprintf("k-%04d", i)), []byte(fmt.Sprintf("old-%04d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Batch: overwrite some, delete some, add new keys between existing ones.
	b2 := db.NewBatch()
	b2.Set([]byte("k-0050"), []byte("updated"))     // overwrite
	b2.Set([]byte("k-0150"), []byte("updated"))     // overwrite
	b2.Delete([]byte("k-0100"))                      // delete
	b2.Set([]byte("k-0100-new"), []byte("inserted")) // new key in gap

	iter := b2.NewIter([]byte("k-0049"), []byte("k-0152"))
	var result []string
	for iter.First(); iter.Valid(); iter.Next() {
		result = append(result, fmt.Sprintf("%s=%s", iter.Key(), iter.Value()))
	}
	iter.Close()
	b2.Close()

	// Verify overwrite, delete, and insert are all visible.
	found := make(map[string]string)
	for _, r := range result {
		parts := bytes.SplitN([]byte(r), []byte("="), 2)
		found[string(parts[0])] = string(parts[1])
	}
	if found["k-0050"] != "updated" {
		t.Fatalf("k-0050 should be updated, got %q", found["k-0050"])
	}
	if _, ok := found["k-0100"]; ok {
		t.Fatal("k-0100 should be deleted")
	}
	if found["k-0100-new"] != "inserted" {
		t.Fatalf("k-0100-new should be inserted, got %q", found["k-0100-new"])
	}
	if found["k-0150"] != "updated" {
		t.Fatalf("k-0150 should be updated, got %q", found["k-0150"])
	}
}

func TestSplitLeaf(t *testing.T) {
	db := tempDB(t)

	// Insert enough keys to trigger leaf splits.
	b := db.NewBatch()
	for i := 0; i < 200; i++ {
		b.Set([]byte(fmt.Sprintf("key-%04d", i)), []byte(fmt.Sprintf("value-%04d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Verify all keys.
	for i := 0; i < 200; i++ {
		k := []byte(fmt.Sprintf("key-%04d", i))
		expected := []byte(fmt.Sprintf("value-%04d", i))
		v := db.Get(k)
		if !bytes.Equal(v, expected) {
			t.Fatalf("key %s: expected %q, got %q", k, expected, v)
		}
	}
}

func TestLargeValueVlog(t *testing.T) {
	db := tempDB(t)

	// Value larger than InlineThreshold (1024 default).
	bigVal := make([]byte, 4096)
	for i := range bigVal {
		bigVal[i] = byte(i % 256)
	}

	b := db.NewBatch()
	b.Set([]byte("big"), bigVal)
	b.Set([]byte("small"), []byte("inline"))
	b.Commit()
	db.CheckInvariants()

	v := db.Get([]byte("big"))
	if !bytes.Equal(v, bigVal) {
		t.Fatalf("big value mismatch: len=%d expected=%d", len(v), len(bigVal))
	}

	v2 := db.Get([]byte("small"))
	if !bytes.Equal(v2, []byte("inline")) {
		t.Fatalf("small: expected %q, got %q", "inline", v2)
	}
}

func TestUpdate(t *testing.T) {
	db := tempDB(t)

	b := db.NewBatch()
	b.Set([]byte("key"), []byte("v1"))
	b.Commit()

	b2 := db.NewBatch()
	b2.Set([]byte("key"), []byte("v2"))
	b2.Commit()
	db.CheckInvariants()

	v := db.Get([]byte("key"))
	if !bytes.Equal(v, []byte("v2")) {
		t.Fatalf("expected %q, got %q", "v2", v)
	}
}

func TestCheckpointRestore(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir+"/test.db", &Options{CheckInvariants: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// Write data.
	b := db.NewBatch()
	for i := 0; i < 100; i++ {
		b.Set([]byte(fmt.Sprintf("k-%03d", i)), []byte(fmt.Sprintf("v-%03d", i)))
	}
	b.Commit()

	// Checkpoint.
	snapDir := dir + "/snapshot"
	if err := db.Checkpoint(snapDir); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	db.Close()

	// Open a new DB and restore.
	db2, err := Open(dir+"/test2.db", &Options{CheckInvariants: true})
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer db2.Close()

	if err := db2.Restore(snapDir); err != nil {
		t.Fatalf("restore: %v", err)
	}
	db2.CheckInvariants()

	// Verify data.
	for i := 0; i < 100; i++ {
		k := []byte(fmt.Sprintf("k-%03d", i))
		expected := []byte(fmt.Sprintf("v-%03d", i))
		v := db2.Get(k)
		if !bytes.Equal(v, expected) {
			t.Fatalf("%s: expected %q, got %q", k, expected, v)
		}
	}
}

func TestManyKeys(t *testing.T) {
	db := tempDB(t)

	n := 5000
	b := db.NewBatch()
	for i := 0; i < n; i++ {
		b.Set([]byte(fmt.Sprintf("key-%06d", i)), []byte(fmt.Sprintf("val-%06d", i)))
	}
	b.Commit()
	db.CheckInvariants()

	// Verify all.
	for i := 0; i < n; i++ {
		k := []byte(fmt.Sprintf("key-%06d", i))
		expected := []byte(fmt.Sprintf("val-%06d", i))
		v := db.Get(k)
		if !bytes.Equal(v, expected) {
			t.Fatalf("%s: expected %q, got %q", k, expected, v)
		}
	}

	// Verify count via iterator.
	b2 := db.NewBatch()
	iter := b2.NewIter(nil, nil)
	count := 0
	for iter.First(); iter.Valid(); iter.Next() {
		count++
	}
	iter.Close()
	b2.Close()

	if count != n {
		t.Fatalf("iterator count: expected %d, got %d", n, count)
	}

	t.Logf("stats: %s", db.Stats())
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/persist.db"

	// Write data.
	db, err := Open(path, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	b := db.NewBatch()
	b.Set([]byte("survive"), []byte("restart"))
	b.Commit()
	db.Close()

	// Reopen and verify.
	db2, err := Open(path, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	v := db2.Get([]byte("survive"))
	if !bytes.Equal(v, []byte("restart")) {
		t.Fatalf("expected %q, got %q", "restart", v)
	}
}

func BenchmarkInsert(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := db.NewBatch()
		batch.Set(
			[]byte(fmt.Sprintf("key-%010d", i)),
			[]byte(fmt.Sprintf("value-%010d", i)),
		)
		batch.Commit()
	}
}

func BenchmarkBatchInsert100(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := db.NewBatch()
		for j := 0; j < 100; j++ {
			n := i*100 + j
			batch.Set(
				[]byte(fmt.Sprintf("key-%010d", n)),
				[]byte(fmt.Sprintf("value-%010d", n)),
			)
		}
		batch.Commit()
	}
}

func BenchmarkGet(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	// Pre-populate.
	batch := db.NewBatch()
	for i := 0; i < 100000; i++ {
		batch.Set(
			[]byte(fmt.Sprintf("key-%010d", i)),
			[]byte(fmt.Sprintf("value-%010d", i)),
		)
	}
	batch.Commit()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		db.Get([]byte(fmt.Sprintf("key-%010d", i%100000)))
	}
}

func BenchmarkIterator(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	// Pre-populate with 100K keys.
	batch := db.NewBatch()
	for i := 0; i < 100000; i++ {
		batch.Set(
			[]byte(fmt.Sprintf("key-%010d", i)),
			[]byte(fmt.Sprintf("value-%010d", i)),
		)
	}
	batch.Commit()

	// Benchmark: iterate 100 keys per op via batch iterator.
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := fmt.Sprintf("key-%010d", (i*100)%99900)
		end := fmt.Sprintf("key-%010d", (i*100)%99900+100)
		batch := db.NewBatch()
		iter := batch.NewIter([]byte(start), []byte(end))
		for iter.First(); iter.Valid(); iter.Next() {
			_ = iter.Key()
			_ = iter.Value()
		}
		iter.Close()
		batch.Close()
	}
}

// BenchmarkApplyPipeline models Corvo's FSM apply pattern: a single batch
// with many interleaved Set/Get/Iterate calls across multiple "operations".
// Each operation writes 3-5 keys, reads 1-2 back, and does a prefix scan.
// This exercises incremental sort, two-phase Get, and arena allocation.
func BenchmarkApplyPipeline(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	// Pre-populate with 10K keys to simulate existing data.
	setup := db.NewBatch()
	for i := 0; i < 10000; i++ {
		setup.Set(
			fmt.Appendf(nil, "j|%010d", i),
			fmt.Appendf(nil, "val-%010d", i),
		)
	}
	setup.Commit()

	// Each benchmark iteration: one "apply batch" with 64 operations.
	// Models a Raft apply of 64 enqueue/fetch/ack ops sharing one kv.Batch.
	const opsPerBatch = 64

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		batch := db.NewBatch()

		for op := 0; op < opsPerBatch; op++ {
			base := (i*opsPerBatch + op) * 5

			// Write 3-5 keys (like enqueue writing job + queue state).
			for k := 0; k < 5; k++ {
				key := fmt.Appendf(nil, "j|%010d", 10000+base+k)
				val := fmt.Appendf(nil, "payload-%010d", base+k)
				batch.Set(key, val)
			}

			// Read back 2 keys (like fetch reading job header + queue).
			_ = batch.Get(fmt.Appendf(nil, "j|%010d", 10000+base))
			_ = batch.Get(fmt.Appendf(nil, "j|%010d", 10000+base+1))

			// Prefix scan over 10 keys (like listing active queue jobs).
			lower := fmt.Appendf(nil, "j|%010d", base%10000)
			upper := fmt.Appendf(nil, "j|%010d", base%10000+10)
			iter := batch.NewIter(lower, upper)
			for iter.First(); iter.Valid(); iter.Next() {
				_ = iter.Key()
			}
			iter.Close()
		}

		batch.Commit()
	}
}

// BenchmarkBatchGet measures Batch.Get with interleaved Set calls,
// exercising the two-phase lookup (unsorted tail + sorted cache).
func BenchmarkBatchGet(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(dir+"/bench.db", nil)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	// Pre-populate.
	setup := db.NewBatch()
	for i := 0; i < 10000; i++ {
		setup.Set(
			fmt.Appendf(nil, "key-%010d", i),
			fmt.Appendf(nil, "value-%010d", i),
		)
	}
	setup.Commit()

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		batch := db.NewBatch()

		// Simulate 100 interleaved Set/Get pairs.
		for j := 0; j < 100; j++ {
			n := i*100 + j
			batch.Set(
				fmt.Appendf(nil, "key-%010d", 10000+n),
				fmt.Appendf(nil, "value-%010d", n),
			)
			// Read back a recently-written key (hits unsorted tail).
			_ = batch.Get(fmt.Appendf(nil, "key-%010d", 10000+n))
			// Read an older key (hits sorted cache or tree).
			_ = batch.Get(fmt.Appendf(nil, "key-%010d", j%10000))
		}

		batch.Close()
	}
}

// TestStress exercises concurrent reads and writes, verifying data integrity.
// Run with -race to catch data races.
func TestStress(t *testing.T) {
	db := tempDB(t)
	const numKeys = 10000
	const batchSize = 50
	const numReaders = 4

	// Phase 1: Write all keys in batches, verify after each batch.
	for start := 0; start < numKeys; start += batchSize {
		end := start + batchSize
		if end > numKeys {
			end = numKeys
		}

		b := db.NewBatch()
		for i := start; i < end; i++ {
			b.Set(
				[]byte(fmt.Sprintf("stress-%06d", i)),
				[]byte(fmt.Sprintf("value-%06d", i)),
			)
		}
		b.Commit()

		// Spot-check: verify first, last, and random key from this batch.
		for _, i := range []int{start, end - 1, start + (end-start)/2} {
			k := []byte(fmt.Sprintf("stress-%06d", i))
			expected := []byte(fmt.Sprintf("value-%06d", i))
			v := db.Get(k)
			if !bytes.Equal(v, expected) {
				t.Fatalf("after batch [%d,%d): key %s: expected %q, got %q", start, end, k, expected, v)
			}
		}
	}
	db.CheckInvariants()

	// Phase 2: Full verification — every key must be present and correct.
	for i := 0; i < numKeys; i++ {
		k := []byte(fmt.Sprintf("stress-%06d", i))
		expected := []byte(fmt.Sprintf("value-%06d", i))
		v := db.Get(k)
		if !bytes.Equal(v, expected) {
			t.Fatalf("full verify: key %s: expected %q, got %q", k, expected, v)
		}
	}

	// Phase 3: Concurrent readers + writer.
	// Writer updates existing keys; readers verify consistency.
	var wg sync.WaitGroup
	done := make(chan struct{})

	// Readers: concurrent Get + Iterator.
	for r := 0; r < numReaders; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(id)))
			for {
				select {
				case <-done:
					return
				default:
				}

				// Random point read.
				i := rng.Intn(numKeys)
				k := []byte(fmt.Sprintf("stress-%06d", i))
				v := db.Get(k)
				if v == nil {
					t.Errorf("reader %d: key %s missing", id, k)
					return
				}

				// Short iterator scan.
				lo := rng.Intn(numKeys - 10)
				b := db.NewBatch()
				iter := b.NewIter(
					[]byte(fmt.Sprintf("stress-%06d", lo)),
					[]byte(fmt.Sprintf("stress-%06d", lo+10)),
				)
				count := 0
				var prev []byte
				for iter.First(); iter.Valid(); iter.Next() {
					if prev != nil && bytes.Compare(prev, iter.Key()) >= 0 {
						t.Errorf("reader %d: iterator out of order: %q >= %q", id, prev, iter.Key())
						iter.Close()
						b.Close()
						return
					}
					prev = append(prev[:0], iter.Key()...)
					count++
				}
				iter.Close()
				b.Close()
				if count == 0 {
					t.Errorf("reader %d: empty iterator at [%d, %d+10)", id, lo, lo)
					return
				}
			}
		}(r)
	}

	// Writer: update keys concurrently with readers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		for round := 0; round < 100; round++ {
			b := db.NewBatch()
			for j := 0; j < batchSize; j++ {
				i := rand.Intn(numKeys)
				b.Set(
					[]byte(fmt.Sprintf("stress-%06d", i)),
					[]byte(fmt.Sprintf("updated-%06d-%03d", i, round)),
				)
			}
			b.Commit()
		}
	}()

	wg.Wait()

	// Phase 4: Final full scan via iterator — count must equal numKeys.
	b := db.NewBatch()
	iter := b.NewIter(nil, nil)
	count := 0
	var prevKey []byte
	for iter.First(); iter.Valid(); iter.Next() {
		if prevKey != nil && bytes.Compare(prevKey, iter.Key()) >= 0 {
			t.Fatalf("final scan: keys out of order: %q >= %q", prevKey, iter.Key())
		}
		prevKey = append(prevKey[:0], iter.Key()...)
		count++
	}
	iter.Close()
	b.Close()

	if count != numKeys {
		t.Fatalf("final scan: expected %d keys, got %d", numKeys, count)
	}
	db.CheckInvariants()
}

// TestSplitLeafVariableSizes exercises the byte-balanced split path by
// inserting a mix of large and small cells into the same leaf via bulk
// insert. With count-based splitting, the large cells would all land on
// one side and overflow page capacity.
func TestSplitLeafVariableSizes(t *testing.T) {
	db := tempDB(t)

	// Phase 1: Bulk insert keys with highly variable value sizes.
	// Use a common prefix so they all target the same leaf initially.
	b := db.NewBatch()
	for i := 0; i < 50; i++ {
		key := []byte(fmt.Sprintf("pfx-%04d", i))
		var val []byte
		if i%5 == 0 {
			// Large inline value (near maxInlineVal).
			val = make([]byte, 900)
			for j := range val {
				val[j] = byte(i)
			}
		} else {
			// Small value.
			val = []byte(fmt.Sprintf("v%d", i))
		}
		b.Set(key, val)
	}
	b.Commit()
	db.CheckInvariants()

	// Phase 2: Verify all keys survived the split.
	for i := 0; i < 50; i++ {
		key := []byte(fmt.Sprintf("pfx-%04d", i))
		v := db.Get(key)
		if v == nil {
			t.Fatalf("key %s missing after split", key)
		}
		if i%5 == 0 {
			if len(v) != 900 {
				t.Fatalf("key %s: expected 900 bytes, got %d", key, len(v))
			}
		}
	}

	// Phase 3: Add more skewed data — all large values in one key range.
	b2 := db.NewBatch()
	for i := 0; i < 30; i++ {
		key := []byte(fmt.Sprintf("zzz-%04d", i))
		val := make([]byte, 800+i)
		for j := range val {
			val[j] = byte(i)
		}
		b2.Set(key, val)
	}
	b2.Commit()
	db.CheckInvariants()

	// Verify.
	for i := 0; i < 30; i++ {
		key := []byte(fmt.Sprintf("zzz-%04d", i))
		v := db.Get(key)
		if v == nil {
			t.Fatalf("key %s missing", key)
		}
		if len(v) != 800+i {
			t.Fatalf("key %s: expected %d bytes, got %d", key, 800+i, len(v))
		}
	}
}

// TestBulkUpdateGrowingValues exercises the bulkInsert budget check for updates.
// When many existing cells are updated with larger values in a single batch,
// the leaf can exceed page capacity. The budget check must trigger a split.
func TestBulkUpdateGrowingValues(t *testing.T) {
	db := tempDB(t)

	// Insert many small values into the same leaf range.
	b := db.NewBatch()
	for i := 0; i < 50; i++ {
		key := fmt.Appendf(nil, "key-%03d", i)
		b.Set(key, []byte("x")) // 1-byte values
	}
	b.Commit()

	// Now update them all with much larger values in a single batch.
	// This triggers the update budget overflow -> split path.
	b = db.NewBatch()
	for i := 0; i < 50; i++ {
		key := fmt.Appendf(nil, "key-%03d", i)
		val := make([]byte, 200) // 200-byte values: 50 * ~210 = ~10500 bytes >> 4080 capacity
		for j := range val {
			val[j] = byte(i)
		}
		b.Set(key, val)
	}
	b.Commit() // must not panic

	db.CheckInvariants()

	// Verify all values are correct.
	for i := 0; i < 50; i++ {
		key := fmt.Appendf(nil, "key-%03d", i)
		v := db.Get(key)
		if len(v) != 200 {
			t.Fatalf("key %s: expected 200 bytes, got %d", key, len(v))
		}
		if v[0] != byte(i) {
			t.Fatalf("key %s: expected fill byte %d, got %d", key, i, v[0])
		}
	}
}

// Temporarily skip this test (used for manual profiling).
func TestCleanupTempFiles(t *testing.T) {
	// Verify temp dirs are cleaned up.
	entries, _ := os.ReadDir(os.TempDir())
	for _, e := range entries {
		if len(e.Name()) > 5 && e.Name()[:5] == "talon" {
			t.Logf("leftover temp: %s", e.Name())
		}
	}
}
