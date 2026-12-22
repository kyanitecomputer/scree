package scree

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

func TestPowerLossDuringAppendKeepsPriorEntries(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	ns := createNamespace(t, store, "test")
	if _, err := store.Append(ns, &Entry{Subject: "ok", Payload: []byte("one"), Timestamp: 1}); err != nil {
		t.Fatalf("Append(first) error = %v", err)
	}
	if err := store.Sync(); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	flash.FailAfterWrites(0)
	_, err = store.Append(ns, &Entry{Subject: "lost", Payload: []byte("two"), Timestamp: 2})
	if !errors.Is(err, testflash.ErrInjected) {
		t.Fatalf("Append(second) error = %v, want %v", err, testflash.ErrInjected)
	}
	flash.ClearFailures()

	reopened, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() reopened error = %v", err)
	}
	entry, err := reopened.LoadEntry(ns, 1)
	if err != nil {
		t.Fatalf("LoadEntry(ns) error = %v", err)
	}
	if entry.Subject != "ok" || string(entry.Payload) != "one" {
		t.Fatalf("LoadEntry(ns) = %+v, want ok/one", entry)
	}
	if _, err := reopened.LoadEntry(ns, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadEntry(2) error = %v, want %v", err, ErrNotFound)
	}
}

func TestTornAppendIsSkipped(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	ns := createNamespace(t, store, "test")
	if _, err := store.Append(ns, &Entry{Subject: "a", Payload: []byte("one"), Timestamp: 1}); err != nil {
		t.Fatalf("Append(one) error = %v", err)
	}
	flash.TearAfterWrites(0, 16)
	if _, err := store.Append(ns, &Entry{Subject: "a", Payload: []byte("torn"), Timestamp: 2}); !errors.Is(err, testflash.ErrInjected) {
		t.Fatalf("Append(torn) error = %v, want %v", err, testflash.ErrInjected)
	}
	flash.ClearFailures()

	// The store goes on past the torn unit, and so does a remount.
	if _, err := store.Append(ns, &Entry{Subject: "a", Payload: []byte("two"), Timestamp: 3}); err != nil {
		t.Fatalf("Append(two) error = %v", err)
	}
	reopened, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() reopened error = %v", err)
	}
	if _, err := reopened.Append(ns, &Entry{Subject: "a", Payload: []byte("three"), Timestamp: 4}); err != nil {
		t.Fatalf("Append(three) after remount error = %v", err)
	}
	reopened, err = Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() reopened again error = %v", err)
	}
	for seq, want := range map[uint64]string{1: "one", 2: "two", 3: "three"} {
		entry, err := reopened.LoadEntry(ns, seq)
		if err != nil || string(entry.Payload) != want {
			t.Fatalf("LoadEntry(%d) = %+v, %v, want %s", seq, entry, err, want)
		}
	}
}

// FuzzReplay writes records of any type and content, with valid framing,
// into a journal. Mount must reject them with an error or mount a store
// that stays consistent: it compacts and remounts to the same content.
func FuzzReplay(f *testing.F) {
	f.Add([]byte{byte(recordNamespaceCreate), 11, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 'a'})
	f.Add([]byte{byte(recordEntryRemove), 3, 1, 2, 3, byte(recordSetLastSequence), 16})
	f.Add([]byte{byte(recordNextNamespace), 8, 9, 0, 0, 0, 0, 0, 0, 0})
	for _, seqs := range [][]uint64{{math.MaxUint64}, {5, 0, 7}} {
		namespace := binary.LittleEndian.AppendUint64(nil, 1)
		seed := append([]byte{byte(recordNamespaceCreate), 11}, append(namespace, 1, 0, 'a')...)
		for _, seq := range seqs {
			seed = append(seed, byte(recordEntry), entryHeaderSize)
			seed = append(seed, encodeNamespaceSequence(1, seq)...)
			seed = append(seed, make([]byte, entryHeaderSize-16)...)
		}
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, dev := testdev.New(t)
		if err := Format(dev, FormatOptions{}); err != nil {
			t.Fatalf("Format() error = %v", err)
		}
		sb, err := mountSuperblock(dev)
		if err != nil {
			t.Fatalf("mountSuperblock() error = %v", err)
		}
		j := openJournal(dev, sb, 0)
		for len(data) >= 2 {
			n := min(int(data[1]), len(data)-2)
			if err := j.append(journalEntry{Type: recordType(data[0]), Data: data[2 : 2+n]}); err != nil {
				break
			}
			data = data[2+n:]
		}
		store, err := Mount(dev, MountOptions{})
		if err != nil {
			return
		}
		want := dump(t, store)
		if err := store.compact(0); err != nil {
			return
		}
		if got := dump(t, mountOK(t, dev)); !got.sameContent(want) {
			t.Fatalf("content after compaction differs\ngot:%s\nwant:%s", got.describe(), want.describe())
		}
	})
}
