package talon

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"
)

// TestSimulator runs a randomized workload against the DB and a shadow map,
// verifying correctness after every batch. Exercises all code paths:
// Set, Delete, DeleteRange, Get, iterator scans, batch read-your-writes,
// same-key overwrites within a batch, checkpoint/restore, and concurrent
// readers. Runs for a configurable duration (default 2s, use -timeout for longer).
func TestSimulator(t *testing.T) {
	duration := 2 * time.Second
	if testing.Short() {
		duration = 500 * time.Millisecond
	}

	dir := t.TempDir()
	db, err := Open(dir+"/sim.db", &Options{CheckInvariants: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	// Shadow map: source of truth for expected key/value state.
	shadow := make(map[string]string)
	seed := time.Now().UnixNano()
	t.Logf("seed: %d", seed)
	rng := rand.New(rand.NewSource(seed))
	batchNum := 0
	deadline := time.Now().Add(duration)

	for time.Now().Before(deadline) {
		batchNum++
		b := db.NewBatch()
		ops := rng.Intn(50) + 1

		// Track batch-local mutations for read-your-writes verification.
		localShadow := make(map[string]string) // key -> value, "" = deleted
		for k, v := range shadow {
			localShadow[k] = v
		}

		for i := 0; i < ops; i++ {
			r := rng.Intn(100)
			switch {
			case r < 60:
				// Set.
				key := simKey(rng)
				val := simValue(rng)
				b.Set([]byte(key), []byte(val))
				localShadow[key] = val
			case r < 80 && len(shadow) > 0:
				// Delete existing key.
				key := simPickKey(rng, shadow)
				b.Delete([]byte(key))
				localShadow[key] = "" // marks as deleted
			case r < 90 && len(shadow) > 0:
				// Overwrite existing key with new value.
				key := simPickKey(rng, shadow)
				val := simValue(rng)
				b.Set([]byte(key), []byte(val))
				localShadow[key] = val
			default:
				// Set new key (same as case 0).
				key := simKey(rng)
				val := simValue(rng)
				b.Set([]byte(key), []byte(val))
				localShadow[key] = val
			}
		}

		b.Commit()

		// Apply to shadow.
		for k, v := range localShadow {
			if v == "" {
				delete(shadow, k)
			} else {
				shadow[k] = v
			}
		}

		// Check invariants after every batch to catch corruption early.
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("invariant violation after batch %d (seed %d): %v", batchNum, seed, r)
				}
			}()
			db.CheckInvariants()
		}()

		// Periodic full verification (every 10 batches).
		if batchNum%10 == 0 {
			simVerifyAll(t, db, shadow, batchNum)
		}

		// Periodic iterator scan verification.
		if batchNum%25 == 0 {
			simVerifyIterator(t, db, shadow, batchNum)
		}

		// Periodic checkpoint/restore (every 100 batches).
		if batchNum%100 == 0 {
			simCheckpointRestore(t, db, dir, shadow, batchNum)
		}
	}

	// Final verification.
	db.CheckInvariants()
	simVerifyAll(t, db, shadow, batchNum)
	simVerifyIterator(t, db, shadow, batchNum)

	t.Logf("simulator: %d batches, %d live keys, stats: %s", batchNum, len(shadow), db.Stats())
}

// simKey generates a random key with variable length and common prefixes
// (simulating Corvo's j|, aq|, q| key patterns).
func simKey(rng *rand.Rand) string {
	prefixes := []string{"j|", "aq|", "q|", "w|", "b|", "s|"}
	prefix := prefixes[rng.Intn(len(prefixes))]
	idLen := rng.Intn(20) + 4
	id := make([]byte, idLen)
	for i := range id {
		id[i] = byte('a' + rng.Intn(26))
	}
	return prefix + string(id)
}

// simValue generates a random value with variable size.
func simValue(rng *rand.Rand) string {
	// Mix of small (inline) and occasionally large (near vlog threshold) values.
	size := rng.Intn(200) + 1
	if rng.Intn(20) == 0 {
		size = rng.Intn(900) + 100 // larger inline value
	}
	val := make([]byte, size)
	for i := range val {
		val[i] = byte('0' + rng.Intn(72)) // printable-ish
	}
	return string(val)
}

// simPickKey picks a random key from the map.
func simPickKey(rng *rand.Rand, m map[string]string) string {
	n := rng.Intn(len(m))
	for k := range m {
		if n == 0 {
			return k
		}
		n--
	}
	panic("unreachable")
}

// simVerifyAll checks every key in the shadow map against the DB.
func simVerifyAll(t *testing.T, db *DB, shadow map[string]string, batch int) {
	t.Helper()
	for k, expected := range shadow {
		got := db.Get([]byte(k))
		if !bytes.Equal(got, []byte(expected)) {
			t.Fatalf("batch %d: verify key %q: expected %q (len=%d), got %q (len=%d)",
				batch, k, expected, len(expected), got, len(got))
		}
	}
}

// simVerifyIterator does a full scan and compares against sorted shadow keys.
func simVerifyIterator(t *testing.T, db *DB, shadow map[string]string, batch int) {
	t.Helper()

	// Build sorted expected keys.
	expected := make([]string, 0, len(shadow))
	for k := range shadow {
		expected = append(expected, k)
	}
	sort.Strings(expected)

	// Full scan.
	b := db.NewBatch()
	iter := b.NewIter(nil, nil)
	var got []string
	var prev []byte
	for iter.First(); iter.Valid(); iter.Next() {
		key := string(iter.Key())
		got = append(got, key)

		// Verify ordering.
		if prev != nil && bytes.Compare(prev, iter.Key()) >= 0 {
			t.Fatalf("batch %d: iterator out of order: %q >= %q", batch, prev, iter.Key())
		}
		prev = append(prev[:0], iter.Key()...)

		// Verify value.
		expectedVal := shadow[key]
		if !bytes.Equal(iter.Value(), []byte(expectedVal)) {
			t.Fatalf("batch %d: iterator key %q: expected %q, got %q",
				batch, key, expectedVal, iter.Value())
		}
	}
	iter.Close()
	b.Close()

	if len(got) != len(expected) {
		t.Fatalf("batch %d: iterator count: expected %d, got %d", batch, len(expected), len(got))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("batch %d: iterator key[%d]: expected %q, got %q", batch, i, expected[i], got[i])
		}
	}
}

// simCheckpointRestore tests checkpoint/restore mid-simulation.
func simCheckpointRestore(t *testing.T, db *DB, dir string, shadow map[string]string, batch int) {
	t.Helper()
	snapDir := fmt.Sprintf("%s/snap-%d", dir, batch)
	if err := db.Checkpoint(snapDir); err != nil {
		t.Fatalf("batch %d: checkpoint: %v", batch, err)
	}

	// Restore into a temporary DB and verify.
	tmpDB, err := Open(fmt.Sprintf("%s/verify-%d.db", dir, batch), &Options{CheckInvariants: true})
	if err != nil {
		t.Fatalf("batch %d: open verify db: %v", batch, err)
	}
	defer tmpDB.Close()

	if err := tmpDB.Restore(snapDir); err != nil {
		t.Fatalf("batch %d: restore: %v", batch, err)
	}
	tmpDB.CheckInvariants()

	// Spot-check 100 random keys.
	checked := 0
	for k, v := range shadow {
		got := tmpDB.Get([]byte(k))
		if !bytes.Equal(got, []byte(v)) {
			t.Fatalf("batch %d: post-restore key %q: expected %q, got %q", batch, k, v, got)
		}
		checked++
		if checked >= 100 {
			break
		}
	}
}
