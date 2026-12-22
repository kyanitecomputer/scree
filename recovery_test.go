package scree

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"src.kyanite.computer/scree/blkdev"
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

// corruptUnit clears a byte in the data of a journal unit, as bit rot does.
func corruptUnit(t *testing.T, flash *testflash.NOR, store *Store, unit int) {
	t.Helper()
	block, off := store.journal.location(unit)
	if err := flash.CorruptByte(int64(block*store.dev.BlockSize()+off+journalOffsetData), 0); err != nil {
		t.Fatalf("CorruptByte() error = %v", err)
	}
}

func TestStatsReportDamagedRecords(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "accounts")
	if err := store.PutMeta(ns, "former", []byte("password")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.DeleteMeta(ns, "former"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	if err := store.PutMeta(ns, "admin", []byte("password")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if stats := mountOK(t, dev).Stats(); stats.DamagedRecords != 0 || stats.TornRecord {
		t.Fatalf("Stats() of an intact volume = %+v", stats)
	}

	corruptUnit(t, flash, store, 2) // the delete
	damaged := mountOK(t, dev)
	if stats := damaged.Stats(); stats.DamagedRecords != 1 || stats.TornRecord {
		t.Fatalf("Stats() with a damaged record = %+v, want 1 damaged", stats)
	}
	if err := damaged.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}
	if stats := damaged.Stats(); stats.DamagedRecords != 1 {
		t.Fatalf("Stats() after a compaction = %+v, want the damage still reported", stats)
	}
	if stats := mountOK(t, dev).Stats(); stats.DamagedRecords != 0 {
		t.Fatalf("Stats() of the compacted volume = %+v", stats)
	}
}

// TestTornWriteIsNotDamage cuts a write short, goes on after a remount and
// checks that no later mount takes the torn unit for a damaged record.
func TestTornWriteIsNotDamage(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	flash.CutPower(testflash.PowerCut{Op: 1, Keep: 20})
	if err := store.PutMeta(ns, "key", []byte("torn")); !errors.Is(err, testflash.ErrPowerLost) {
		t.Fatalf("PutMeta() error = %v, want %v", err, testflash.ErrPowerLost)
	}
	flash.PowerOn()
	store = mountOK(t, dev)
	if stats := store.Stats(); !stats.TornRecord || stats.DamagedRecords != 0 {
		t.Fatalf("Stats() after a torn write = %+v, want only a torn record", stats)
	}
	if err := store.PutMeta(ns, "key", []byte("value")); err != nil {
		t.Fatalf("PutMeta() after a torn write error = %v", err)
	}
	if stats := mountOK(t, dev).Stats(); stats.TornRecord || stats.DamagedRecords != 0 || stats.Compactions != 1 {
		t.Fatalf("Stats() after the next write = %+v, want the torn record compacted away", stats)
	}
}

// TestIgnoredProgramIsReported checks that a write the flash ignored fails and
// that the writes after it are not lost behind an erased unit.
func TestIgnoredProgramIsReported(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "config")
	flash.CutPower(testflash.PowerCut{Op: 1, Ignored: true})
	if err := store.PutMeta(ns, "a", []byte("1")); !errors.Is(err, errNotWritten) {
		t.Fatalf("PutMeta() that was ignored error = %v, want %v", err, errNotWritten)
	}
	if err := store.PutMeta(ns, "b", []byte("2")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if got, err := mountOK(t, dev).GetMeta(ns, "b"); err != nil || string(got) != "2" {
		t.Fatalf("GetMeta() after a remount = %q, %v, want 2", got, err)
	}
}

// failingReadBackDevice fails reads of a block after a write to it.
type failingReadBackDevice struct {
	blkdev.BlockDevice
	block   int
	written *bool
}

func (d failingReadBackDevice) WriteAt(block, off int, src []byte) error {
	*d.written = *d.written || block == d.block
	return d.BlockDevice.WriteAt(block, off, src)
}

func (d failingReadBackDevice) ReadAt(block, off int, dst []byte) error {
	if block == d.block && *d.written {
		return errTestIO
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

// TestWriteAfterFailedReadBack fails to read back a write in the journal, and
// each write of a compaction. The store must go on afterwards, with the
// failed write undone.
func TestWriteAfterFailedReadBack(t *testing.T) {
	for _, block := range []int{journalStart, journalStart + 2, masterBlockA, masterBlockB} {
		dev := newFormattedDevice(t, FormatOptions{})
		store := mountOK(t, dev)
		ns := createNamespace(t, store, "config")
		if err := store.PutMeta(ns, "key", []byte("before")); err != nil {
			t.Fatalf("PutMeta() error = %v", err)
		}
		if block != journalStart {
			fillJournal(t, store, ns)
		}
		want := dump(t, store)
		unreadable := failingReadBackDevice{dev, block, new(bool)}
		store.dev, store.journal.dev = unreadable, unreadable
		if err := store.PutMeta(ns, "key", []byte("failed")); !errors.Is(err, errTestIO) {
			t.Fatalf("PutMeta() with block %d unreadable error = %v, want %v", block, err, errTestIO)
		}
		store.dev, store.journal.dev = dev, dev
		if got := dump(t, store); !got.sameContent(want) {
			t.Fatalf("content after the failed write differs\ngot:%s\nwant:%s", got.describe(), want.describe())
		}
		if err := store.PutMeta(ns, "other", []byte("after")); err != nil {
			t.Fatalf("PutMeta() after block %d was unreadable error = %v", block, err)
		}
		if got, want := dump(t, mountOK(t, dev)), dump(t, store); !got.sameContent(want) {
			t.Fatalf("remounted content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
		}
	}
}

// blankReadDevice returns blank data without an error for reads number blank
// to blank+n-1, as a flash bus does that loses its chip for a moment.
type blankReadDevice struct {
	blkdev.BlockDevice
	blank, n int
	reads    *int
}

func (d blankReadDevice) ReadAt(block, off int, dst []byte) error {
	*d.reads++
	if *d.reads >= d.blank && *d.reads < d.blank+d.n {
		for i := range dst {
			dst[i] = 0xff
		}
		return nil
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

// TestBlankSpellDuringMount makes the reads of a mount come back blank, from
// every read on and for every number of reads. The mount must fail or have all
// records. One of the volumes has an older second master node, as versions
// that wrote one node per compaction left it.
func TestBlankSpellDuringMount(t *testing.T) {
	for _, outdated := range []int{0, masterBlockA, masterBlockB} {
		_, store, _ := changedVolume(t)
		want := dump(t, store)
		if outdated != 0 {
			old := store.master
			old.Sequence--
			old.Region = 1 - old.Region
			if err := writeMaster(store.dev, outdated, old); err != nil {
				t.Fatalf("writeMaster() error = %v", err)
			}
		}
		reads := 0
		if _, err := Mount(blankReadDevice{store.dev, 0, 0, &reads}, MountOptions{}); err != nil {
			t.Fatalf("Mount() error = %v", err)
		}
		total := reads
		for blank := 1; blank <= total; blank++ {
			for n := 1; n <= total+1; n++ {
				reads = 0
				reopened, err := Mount(blankReadDevice{store.dev, blank, n, &reads}, MountOptions{})
				if err != nil {
					if n == 1 {
						t.Fatalf("Mount() with only read %d blank error = %v", blank, err)
					}
					continue
				}
				if got := dump(t, reopened); !got.sameContent(want) {
					t.Fatalf("content with %d reads from %d on blank, block %d outdated, differs\ngot:%s\nwant:%s", n, blank, outdated, got.describe(), want.describe())
				}
			}
		}
	}
}

// TestBlankReadOfTornRecord reads the unit of a damaged last record as blank
// once. The damage must still be reported.
func TestBlankReadOfTornRecord(t *testing.T) {
	flash, store, _ := changedVolume(t)
	last := store.journal.nextUnit - 1
	corruptUnit(t, flash, store, last)
	reads := 0
	reopened, err := Mount(blankReadDevice{store.dev, 1 + 2 + last + 1, 1, &reads}, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	if !reopened.Stats().TornRecord {
		t.Fatal("Stats().TornRecord = false, want true")
	}
}

// unstableUnitDevice reads one unit as erased every other time, as a cut write
// can leave it.
type unstableUnitDevice struct {
	blkdev.BlockDevice
	block, off int
	reads      *int
}

func (d unstableUnitDevice) ReadAt(block, off int, dst []byte) error {
	if block == d.block && off == d.off {
		*d.reads++
		if *d.reads%2 == 1 {
			fillErased(dst, d.EraseValue())
			return nil
		}
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

// TestUnstableTornRecord cuts a write so that its unit reads as erased and as
// programmed in turn. The volume must mount.
func TestUnstableTornRecord(t *testing.T) {
	flash, store, ns := changedVolume(t)
	want := dump(t, store)
	block, off := store.journal.location(store.journal.nextUnit)
	flash.CutPower(testflash.PowerCut{Op: 1, Keep: 1})
	if err := store.PutMeta(ns, "cut", nil); err == nil {
		t.Fatal("PutMeta() with a power cut error = nil")
	}
	flash.PowerOn()
	reopened, err := Mount(unstableUnitDevice{store.dev, block, off, new(int)}, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	if got := dump(t, reopened); !got.sameContent(want) {
		t.Fatalf("content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
}

// TestRecordAfterTheJournal erases a gap into the journal, as a write that the
// flash ignored leaves it. The records after it must not be dropped silently.
func TestRecordAfterTheJournal(t *testing.T) {
	_, store, ns := changedVolume(t)
	store.journal.nextUnit++
	if err := store.PutMeta(ns, "after", nil); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if _, err := Mount(store.dev, MountOptions{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Mount() error = %v, want %v", err, ErrCorrupt)
	}
}

// TestStrayBitAfterTheJournal clears a bit in an unused unit. The volume must
// mount with all records, and the next write must not append over the bit.
func TestStrayBitAfterTheJournal(t *testing.T) {
	for _, ahead := range []int{0, 1, 5} {
		flash, store, ns := changedVolume(t)
		want := dump(t, store)
		block, off := store.journal.location(store.journal.nextUnit + ahead)
		if err := flash.CorruptByte(int64(block*store.dev.BlockSize()+off+100), 0xfe); err != nil {
			t.Fatalf("CorruptByte() error = %v", err)
		}
		reopened := mountOK(t, store.dev)
		if got := dump(t, reopened); !got.sameContent(want) {
			t.Fatalf("content with a bit cleared %d units after the journal differs\ngot:%s\nwant:%s", ahead, got.describe(), want.describe())
		}
		if err := reopened.PutMeta(ns, "other", nil); err != nil {
			t.Fatalf("PutMeta() error = %v", err)
		}
		if err := reopened.Verify(VerifyOptions{CheckData: true}); err != nil {
			t.Fatalf("Verify() after a write error = %v", err)
		}
		if got, want := dump(t, mountOK(t, store.dev)), dump(t, reopened); !got.sameContent(want) {
			t.Fatalf("remounted content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
		}
	}
}

// TestBlankReadBack reads a new password back as erased although it is on the
// flash. The write fails, and storing the old one again must reach the flash.
func TestBlankReadBack(t *testing.T) {
	_, store, ns := changedVolume(t)
	dev, reads := store.dev, 0
	store.journal.dev = blankReadDevice{dev, 1, 1, &reads}
	if err := store.PutMeta(ns, "admin", []byte("failed password")); !errors.Is(err, errNotWritten) {
		t.Fatalf("PutMeta() error = %v, want %v", err, errNotWritten)
	}
	store.journal.dev = dev
	if err := store.PutMeta(ns, "admin", []byte("new password")); err != nil {
		t.Fatalf("PutMeta() of the old value error = %v", err)
	}
	if got, err := mountOK(t, dev).GetMeta(ns, "admin"); err != nil || string(got) != "new password" {
		t.Fatalf("GetMeta() after a remount = %q, %v, want the old value", got, err)
	}
}

// TestRemoveAfterFailedReadBack removes nothing the store knows of, after an
// append that reached the flash but could not be read back.
func TestRemoveAfterFailedReadBack(t *testing.T) {
	tests := []struct {
		name   string
		remove func(*Store, NamespaceID) (uint64, error)
	}{
		{"Purge", (*Store).Purge},
		{"PurgeUpTo", func(s *Store, ns NamespaceID) (uint64, error) { return s.PurgeUpTo(ns, 1) }},
		{"SetLastSequence", func(s *Store, ns NamespaceID) (uint64, error) { return s.SetLastSequence(ns, 0) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := newFormattedDevice(t, FormatOptions{})
			store := mountOK(t, dev)
			ns := createNamespace(t, store, "log")
			unreadable := failingReadBackDevice{dev, journalStart, new(bool)}
			store.journal.dev = unreadable
			if _, err := store.Append(ns, &Entry{Subject: "a"}); !errors.Is(err, errTestIO) {
				t.Fatalf("Append() error = %v, want %v", err, errTestIO)
			}
			store.journal.dev = dev
			if n, err := tt.remove(store, ns); n != 0 || err != nil {
				t.Fatalf("%s() = %d, %v, want 0, nil", tt.name, n, err)
			}
			if _, err := mountOK(t, dev).LoadEntry(ns, 1); !errors.Is(err, ErrNotFound) {
				t.Fatalf("LoadEntry() after a remount error = %v, want %v", err, ErrNotFound)
			}
		})
	}
}
