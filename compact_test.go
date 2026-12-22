// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"errors"
	"fmt"
	"testing"

	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

// journalUnits is the capacity of the journal of testdev's default volume:
// two blocks of 16 units.
const journalUnits = 32

// fillJournal writes metadata until the journal is down to the space that the
// next write of a record that adds data may not take, so that it compacts.
func fillJournal(t *testing.T, store *Store, ns NamespaceID) {
	t.Helper()
	for i := 0; store.journal.freeUnits() > reservedUnits(recordMetaPut, journalUnits); i++ {
		if err := store.PutMeta(ns, "key", fmt.Appendf(nil, "value %d", i)); err != nil {
			t.Fatalf("PutMeta(%d) error = %v", i, err)
		}
	}
}

func TestCompactionReclaimsSpace(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	const writes = 5 * journalUnits
	for i := range writes {
		if err := store.PutMeta(ns, "key", fmt.Appendf(nil, "value %d", i)); err != nil {
			t.Fatalf("PutMeta(%d) error = %v", i, err)
		}
	}
	if store.master.Sequence == 0 {
		t.Fatal("master sequence = 0, want the journal compacted")
	}
	reopened := mountOK(t, dev)
	if got, err := reopened.GetMeta(ns, "key"); err != nil || string(got) != fmt.Sprintf("value %d", writes-1) {
		t.Fatalf("GetMeta() = %q, %v, want the last value", got, err)
	}
	if err := reopened.Verify(VerifyOptions{CheckData: true}); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
}

func TestCompactionKeepsState(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	emptied := createNamespace(t, store, "emptied")
	kept := createNamespace(t, store, "kept")
	gone := createNamespace(t, store, "gone")
	for _, ns := range []NamespaceID{emptied, kept} {
		for i := range 4 {
			if _, err := store.Append(ns, &Entry{Subject: fmt.Sprintf("s%d", i), Payload: []byte{byte(i)}, Timestamp: 1}); err != nil {
				t.Fatalf("Append() error = %v", err)
			}
		}
	}
	if err := store.PutMeta(kept, "k", []byte("v")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.RemoveEntry(kept, 2); err != nil {
		t.Fatalf("RemoveEntry() error = %v", err)
	}
	if _, err := store.Purge(emptied); err != nil {
		t.Fatalf("Purge() error = %v", err)
	}
	if err := store.DeleteNamespace(gone); err != nil {
		t.Fatalf("DeleteNamespace() error = %v", err)
	}
	if err := store.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}

	reopened := mountOK(t, dev)
	if got, want := dump(t, reopened), dump(t, store); !got.sameContent(want) {
		t.Fatalf("content after compaction differs\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
	if seq, err := reopened.Append(emptied, &Entry{Subject: "x", Timestamp: 1}); err != nil || seq != 5 {
		t.Fatalf("Append() to the emptied namespace = %d, %v, want 5, nil", seq, err)
	}
	if id, err := reopened.CreateNamespace("new"); err != nil || id != 4 {
		t.Fatalf("CreateNamespace() = %d, %v, want 4: the ID of a deleted namespace must not be reused", id, err)
	}
}

func TestCompactionNoSpace(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "full")
	var appended int
	for {
		_, err := store.Append(ns, &Entry{Subject: "s", Timestamp: 1})
		if errors.Is(err, ErrNoSpace) {
			break
		}
		if err != nil {
			t.Fatalf("Append(%d) error = %v", appended, err)
		}
		appended++
	}
	// The namespace takes a unit and the entries all but an eighth, which
	// removals may use, and a sixteenth, which a compaction frees.
	if want := journalUnits - 1 - journalUnits/8 - journalUnits/16; appended != want {
		t.Fatalf("Append() stored %d entries before it ran out of space, want %d", appended, want)
	}

	// Removing data works when adding does not, and makes room to add.
	if err := store.RemoveEntry(ns, 1); err != nil {
		t.Fatalf("RemoveEntry() on a full store error = %v", err)
	}
	if _, err := store.Append(ns, &Entry{Subject: "s", Timestamp: 1}); err != nil {
		t.Fatalf("Append() after a removal error = %v", err)
	}
	if _, err := store.Append(ns, &Entry{Subject: "s", Timestamp: 1}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("Append() on a full store error = %v, want %v", err, ErrNoSpace)
	}
	if got, want := dump(t, mountOK(t, dev)), dump(t, store); !got.sameContent(want) {
		t.Fatalf("remounted content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
}

func TestReservedUnits(t *testing.T) {
	tests := []struct {
		name     string
		typ      recordType
		capacity int
		want     int
	}{
		{name: "entry", typ: recordEntry, capacity: 64, want: 8},
		{name: "small journal", typ: recordMetaPut, capacity: 4, want: 1},
		{name: "remove", typ: recordEntryRemove, capacity: 64, want: 0},
		{name: "purge", typ: recordNamespacePurge, capacity: 64, want: 0},
		{name: "delete namespace", typ: recordNamespaceDelete, capacity: 64, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reservedUnits(tt.typ, tt.capacity); got != tt.want {
				t.Fatalf("reservedUnits() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCompactionFailureLeavesJournal(t *testing.T) {
	// The write compacts: two block erases, two snapshot records, and the
	// erase and the write of either master node.
	for op := 1; op <= 8; op++ {
		flash, dev := testdev.New(t)
		if err := Format(dev, FormatOptions{}); err != nil {
			t.Fatalf("Format() error = %v", err)
		}
		store := mountOK(t, dev)
		ns := createNamespace(t, store, "config")
		fillJournal(t, store, ns)
		want := dump(t, store)
		flash.CutPower(testflash.PowerCut{Op: op, Transient: true})
		if err := store.PutMeta(ns, "key", []byte("late")); err == nil {
			t.Fatalf("PutMeta() with operation %d failing error = nil", op)
		}
		if got := dump(t, store); !got.sameContent(want) {
			t.Fatalf("content after a failed compaction at operation %d differs\ngot:%s\nwant:%s", op, got.describe(), want.describe())
		}
		if err := store.PutMeta(ns, "key", []byte("again")); err != nil {
			t.Fatalf("PutMeta() after operation %d failed error = %v", op, err)
		}
		if err := store.Verify(VerifyOptions{CheckData: true}); err != nil {
			t.Fatalf("Verify() after operation %d failed error = %v", op, err)
		}
	}
}

func TestCompactionCommitCompletesDespiteError(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	fillJournal(t, store, ns)
	// The master write fails after it programmed the whole node.
	flash.CutPower(testflash.PowerCut{Op: 6, Keep: dev.WriteSize(), Transient: true})
	if err := store.PutMeta(ns, "key", []byte("late")); err != nil {
		t.Fatalf("PutMeta() error = %v, want the compaction to count as committed", err)
	}
	if got, err := mountOK(t, dev).GetMeta(ns, "key"); err != nil || string(got) != "late" {
		t.Fatalf("GetMeta() after remount = %q, %v, want late", got, err)
	}
}

func TestStatsTrackTheJournal(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	stats := store.Stats()
	if stats.JournalUnits != journalUnits || stats.JournalUsedUnits != 1 || stats.Compactions != 0 {
		t.Fatalf("Stats() after the namespace = %+v", stats)
	}
	fillJournal(t, store, ns)
	full := store.Stats()
	if full.JournalUsedUnits <= stats.JournalUsedUnits || full.Compactions != 0 {
		t.Fatalf("Stats() with a full journal = %+v", full)
	}
	if err := store.PutMeta(ns, "key", []byte("compacts")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	after := store.Stats()
	if after.Compactions != 1 || after.JournalUsedUnits >= full.JournalUsedUnits {
		t.Fatalf("Stats() after the compaction = %+v, was %+v", after, full)
	}
	if got := mountOK(t, dev).Stats(); got.Compactions != 1 || got.JournalUsedUnits != after.JournalUsedUnits {
		t.Fatalf("Stats() after a remount = %+v, want %+v", got, after)
	}
}

// TestIgnoredEraseDoesNotRestoreOldRecords ignores the erase of the second
// block of a region, which holds a deleted key, in a compaction whose records
// end right before it.
func TestIgnoredEraseDoesNotRestoreOldRecords(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	for i := range journalUnits/2 - 1 {
		if err := store.PutMeta(ns, fmt.Sprint(i), nil); err != nil {
			t.Fatalf("PutMeta(%d) error = %v", i, err)
		}
	}
	if err := store.PutMeta(ns, "former", []byte("password")); err != nil {
		t.Fatalf("PutMeta(former) error = %v", err)
	}
	if err := store.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}
	if err := store.DeleteMeta(ns, "former"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	flash.CutPower(testflash.PowerCut{Op: 2, Ignored: true})
	if err := store.compact(1); err == nil {
		t.Fatal("compact() with an ignored erase error = nil")
	}
	if _, err := mountOK(t, dev).GetMeta(ns, "former"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta(former) after a remount error = %v, want %v", err, ErrNotFound)
	}
}

// TestFullStoreCompactsRarely fills a store and then only replaces values.
func TestFullStoreCompactsRarely(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{JournalBlocks: 12})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	keys := 0
	for ; ; keys++ {
		err := store.PutMeta(ns, fmt.Sprint(keys), []byte("first"))
		if errors.Is(err, ErrNoSpace) {
			break
		}
		if err != nil {
			t.Fatalf("PutMeta(%d) error = %v", keys, err)
		}
	}
	const writes = 200
	before := store.Stats()
	for i := range writes {
		if err := store.PutMeta(ns, fmt.Sprint(i%keys), fmt.Appendf(nil, "value %d", i)); err != nil {
			t.Fatalf("PutMeta() of an existing key error = %v", err)
		}
	}
	gain := before.JournalUnits / 16
	if got := store.Stats().Compactions - before.Compactions; got > uint64(writes/gain+1) {
		t.Fatalf("%d writes to a store with %d of %d units live compacted %d times, want one in %d",
			writes, keys+1, before.JournalUnits, got, gain)
	}
}

// TestOverfullStoreStaysWritable fills a store past the limit for new data, as
// earlier versions allowed. Its values can still be replaced and removed.
func TestOverfullStoreStaysWritable(t *testing.T) {
	store := mountOK(t, newFormattedDevice(t, FormatOptions{}))
	ns := createNamespace(t, store, "config")
	const keys = journalUnits - journalUnits/8 - 2
	for i := range keys {
		record, err := encodeMetaRecord(ns, fmt.Sprint(i), nil)
		if err != nil {
			t.Fatalf("encodeMetaRecord() error = %v", err)
		}
		if err := store.appendRecord(recordMetaPut, record); err != nil {
			t.Fatalf("appendRecord(%d) error = %v", i, err)
		}
		store.applyMetaPut(ns, fmt.Sprint(i), nil)
	}
	if err := store.PutMeta(ns, "new", nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("PutMeta() of a new key error = %v, want %v", err, ErrNoSpace)
	}
	for i := range 3 * journalUnits {
		if err := store.PutMeta(ns, "0", []byte{byte(i)}); err != nil {
			t.Fatalf("PutMeta() of an existing key error = %v", err)
		}
	}
	for i := range keys {
		if err := store.DeleteMeta(ns, fmt.Sprint(i)); err != nil {
			t.Fatalf("DeleteMeta(%d) error = %v", i, err)
		}
	}
}

func TestLiveRecordsCountsSnapshot(t *testing.T) {
	for seed := range uint64(20) {
		store := mountOK(t, newFormattedDevice(t, FormatOptions{JournalBlocks: 12}))
		want := newModel()
		for _, o := range randomOps(seed, 60) {
			call, apply := o.resolve(want)
			if call == nil {
				continue
			}
			if err := call(store); err != nil {
				t.Fatalf("operation %+v error = %v", o, err)
			}
			apply(want)
			records, err := store.snapshot()
			if err != nil {
				t.Fatalf("snapshot() error = %v", err)
			}
			if got := store.liveRecords(); got != len(records) {
				t.Fatalf("seed %d: liveRecords() after %+v = %d, snapshot() has %d", seed, o, got, len(records))
			}
		}
	}
}

func TestUnchangedMetaWritesNothing(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	if err := store.PutMeta(ns, "empty", nil); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	used := store.Stats().JournalUsedUnits
	if err := store.PutMeta(ns, "empty", []byte{}); err != nil {
		t.Fatalf("PutMeta() of the same value error = %v", err)
	}
	if err := store.DeleteMeta(ns, "missing"); err != nil {
		t.Fatalf("DeleteMeta() of a missing key error = %v", err)
	}
	if got := store.Stats().JournalUsedUnits; got != used {
		t.Fatalf("writes that change nothing took %d units", got-used)
	}

	// The flash has a key that the store does not know of, since it could not
	// read back the write. Deleting it must reach the flash.
	store.journal.dev = failingReadBackDevice{dev, journalStart, new(bool)}
	if err := store.PutMeta(ns, "missing", nil); !errors.Is(err, errTestIO) {
		t.Fatalf("PutMeta() that does not read back error = %v, want %v", err, errTestIO)
	}
	store.journal.dev = dev
	if _, err := mountOK(t, dev).GetMeta(ns, "missing"); err != nil {
		t.Fatalf("GetMeta() from flash error = %v, want the key there", err)
	}
	if err := store.DeleteMeta(ns, "missing"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	if _, err := mountOK(t, dev).GetMeta(ns, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta() of the deleted key from flash error = %v, want %v", err, ErrNotFound)
	}

	// The same for a value: the store has the old one, the flash the new one.
	store.journal.dev = failingReadBackDevice{dev, store.journal.start, new(bool)}
	if err := store.PutMeta(ns, "empty", []byte("new")); !errors.Is(err, errTestIO) {
		t.Fatalf("PutMeta() that does not read back error = %v, want %v", err, errTestIO)
	}
	store.journal.dev = dev
	if err := store.PutMeta(ns, "empty", nil); err != nil {
		t.Fatalf("PutMeta() of the old value error = %v", err)
	}
	if got, err := mountOK(t, dev).GetMeta(ns, "empty"); err != nil || len(got) != 0 {
		t.Fatalf("GetMeta() of the old value from flash = %q, %v, want it empty", got, err)
	}
}
