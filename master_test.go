// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"testing"

	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

func TestMountMaster(t *testing.T) {
	tests := []struct {
		name      string
		a, b      *masterNode // nil leaves the block torn
		wantSeq   uint64
		wantSlot  int
		wantError error
	}{
		{name: "higher sequence in b", a: &masterNode{Sequence: 4}, b: &masterNode{Sequence: 5, Region: 1}, wantSeq: 5, wantSlot: masterBlockB},
		{name: "higher sequence in a", a: &masterNode{Sequence: 6, Region: 1}, b: &masterNode{Sequence: 5}, wantSeq: 6, wantSlot: masterBlockA},
		{name: "equal sequences", a: &masterNode{Sequence: 3}, b: &masterNode{Sequence: 3}, wantSeq: 3, wantSlot: masterBlockA},
		{name: "a torn", b: &masterNode{Sequence: 2}, wantSeq: 2, wantSlot: masterBlockB},
		{name: "b torn", a: &masterNode{Sequence: 2}, wantSeq: 2, wantSlot: masterBlockA},
		{name: "both torn", wantError: ErrCorrupt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := newFormattedDevice(t, FormatOptions{})
			for block, m := range map[int]*masterNode{masterBlockA: tt.a, masterBlockB: tt.b} {
				if m == nil {
					tearBlock(t, dev, block, 20)
					continue
				}
				sb, err := mountSuperblock(dev)
				if err != nil {
					t.Fatalf("mountSuperblock() error = %v", err)
				}
				m.FreeStart = sb.JournalStart + sb.JournalBlocks
				m.FreeBlocks = sb.BlockCount - m.FreeStart
				if err := writeMaster(dev, block, *m); err != nil {
					t.Fatalf("writeMaster(%d) error = %v", block, err)
				}
			}
			got, slot, err := mountMaster(dev)
			if !errors.Is(err, tt.wantError) {
				t.Fatalf("mountMaster() error = %v, want %v", err, tt.wantError)
			}
			if err == nil && (got.Sequence != tt.wantSeq || slot != tt.wantSlot) {
				t.Fatalf("mountMaster() = sequence %d in block %d, want %d in %d", got.Sequence, slot, tt.wantSeq, tt.wantSlot)
			}
		})
	}
}

func TestCommitMaster(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	m, slot, err := mountMaster(dev)
	if err != nil {
		t.Fatalf("mountMaster() error = %v", err)
	}
	for i, wantSlot := range []int{masterBlockB, masterBlockA, masterBlockB} {
		m.Sequence++
		m.Region = 1 - m.Region
		slot, err = commitMaster(dev, slot, m)
		if err != nil || slot != wantSlot {
			t.Fatalf("commitMaster() #%d = block %d, %v, want block %d", i, slot, err, wantSlot)
		}
		got, gotSlot, err := mountMaster(dev)
		if err != nil || got != m || gotSlot != slot {
			t.Fatalf("mountMaster() after commit #%d = %+v in block %d, %v, want %+v in block %d", i, got, gotSlot, err, m, slot)
		}
	}
}

func TestValidateMasterRegion(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	sb, err := mountSuperblock(dev)
	if err != nil {
		t.Fatalf("mountSuperblock() error = %v", err)
	}
	m := newMasterNode(sb)
	m.Region = 2
	if err := validateMaster(sb, m); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("validateMaster(region 2) error = %v, want %v", err, ErrCorrupt)
	}
}

func TestMountRejectsOtherVersion(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	for block := range 2 {
		setSuperblockVersion(t, dev, block, 1)
	}
	if _, err := Mount(dev, MountOptions{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Mount() of a version 1 volume error = %v, want %v", err, ErrUnsupportedFormat)
	}
}

// setSuperblockVersion rewrites a superblock with another version and a
// matching CRC.
func setSuperblockVersion(t *testing.T, dev blkdev.BlockDevice, block int, version uint32) {
	t.Helper()
	buf := make([]byte, unitSize(dev.WriteSize()))
	if err := dev.ReadAt(block, 0, buf); err != nil {
		t.Fatalf("ReadAt(%d) error = %v", block, err)
	}
	binary.LittleEndian.PutUint32(buf[superOffsetVersion:], version)
	binary.LittleEndian.PutUint32(buf[superOffsetCRC:], crc32.ChecksumIEEE(buf[:superOffsetCRC]))
	eraseBlocks(t, dev, block)
	if err := dev.WriteAt(block, 0, buf); err != nil {
		t.Fatalf("WriteAt(%d) error = %v", block, err)
	}
}

// corruptBlock clears the first byte of a block, which makes the superblock or
// master node in it invalid.
func corruptBlock(t *testing.T, flash *testflash.NOR, block int) {
	t.Helper()
	if err := flash.CorruptByte(int64(block*testdev.Geometry.EraseBlockSize), 0); err != nil {
		t.Fatalf("CorruptByte() error = %v", err)
	}
}

// changedVolume returns a volume that compacted after it stored a password
// and an account, then changed the one and deleted the other. The region in
// use before the compaction still has both.
func changedVolume(t *testing.T) (*testflash.NOR, *Store, NamespaceID) {
	t.Helper()
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "accounts")
	for _, key := range []string{"admin", "former"} {
		if err := store.PutMeta(ns, key, []byte("old password")); err != nil {
			t.Fatalf("PutMeta(%s) error = %v", key, err)
		}
	}
	if err := store.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}
	if err := store.PutMeta(ns, "admin", []byte("new password")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.DeleteMeta(ns, "former"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	return flash, store, ns
}

// TestDamagedCopyIsRestored damages each copy of the superblock and of the
// master node after a clean write.
func TestDamagedCopyIsRestored(t *testing.T) {
	for block := range journalStart {
		flash, store, ns := changedVolume(t)
		want := dump(t, store)
		corruptBlock(t, flash, block)
		if err := store.Verify(VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Verify() with block %d damaged error = %v, want %v", block, err, ErrCorrupt)
		}
		reopened := mountOK(t, store.dev)
		if got := dump(t, reopened); !got.sameContent(want) {
			t.Fatalf("content with block %d damaged differs\ngot:%s\nwant:%s", block, got.describe(), want.describe())
		}
		if err := reopened.PutMeta(ns, "other", nil); err != nil {
			t.Fatalf("PutMeta() with block %d damaged error = %v", block, err)
		}
		if err := reopened.Verify(VerifyOptions{CheckData: true}); err != nil {
			t.Fatalf("Verify() after a write with block %d damaged error = %v", block, err)
		}
	}
}

// deadBlockDevice fails every erase of one block.
type deadBlockDevice struct {
	blkdev.BlockDevice
	dead int
}

func (d deadBlockDevice) EraseBlock(block int) error {
	if block == d.dead {
		return errTestIO
	}
	return d.BlockDevice.EraseBlock(block)
}

// TestDeadCopy damages each copy in a block that cannot be written again. Only
// a master node stops writes, as an older one would bring back old records.
func TestDeadCopy(t *testing.T) {
	for block := range journalStart {
		flash, store, ns := changedVolume(t)
		corruptBlock(t, flash, block)
		reopened := mountOK(t, deadBlockDevice{store.dev, block})
		var want error
		if block >= masterBlockA {
			want = errTestIO
		}
		if err := reopened.PutMeta(ns, "other", nil); !errors.Is(err, want) {
			t.Fatalf("PutMeta() with block %d dead error = %v, want %v", block, err, want)
		}
		if err := reopened.Verify(VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Verify() with block %d dead error = %v, want %v", block, err, ErrCorrupt)
		}
	}
}

// blankBlockDevice reads some blocks as erased, as flash that does not answer.
type blankBlockDevice struct {
	blkdev.BlockDevice
	blank map[int]bool
}

func (d blankBlockDevice) ReadAt(block, off int, dst []byte) error {
	if d.blank[block] {
		fillErased(dst, d.EraseValue())
		return nil
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

// TestBlankReadOfTheOnlyMaster reads the only current master node as blank
// before a write, and cuts power at every operation of it.
func TestBlankReadOfTheOnlyMaster(t *testing.T) {
	for _, current := range []int{masterBlockA, masterBlockB} {
		for op := 1; ; op++ {
			flash, store, ns := changedVolume(t)
			old := store.master
			old.Sequence--
			old.Region = 1 - old.Region
			if err := writeMaster(store.dev, masterBlockA+masterBlockB-current, old); err != nil {
				t.Fatalf("writeMaster() error = %v", err)
			}
			reopened := mountOK(t, store.dev)
			want := dump(t, reopened)
			reopened.dev = blankBlockDevice{store.dev, map[int]bool{current: true}}
			flash.CutPower(testflash.PowerCut{Op: op})
			err := reopened.PutMeta(ns, "admin", []byte("newer password"))
			cut := errors.Is(err, testflash.ErrPowerLost) || errors.Is(err, testflash.ErrInjected)
			if err == nil {
				want = dump(t, reopened)
			}
			flash.PowerOn()
			if got := dump(t, mountOK(t, store.dev)); !got.sameContent(want) {
				t.Fatalf("content after a cut at operation %d with block %d blank differs\ngot:%s\nwant:%s", op, current, got.describe(), want.describe())
			}
			if !cut {
				break
			}
		}
	}
}

// TestBlankSuperblocks reads both superblocks as blank. The write must not
// erase them.
func TestBlankSuperblocks(t *testing.T) {
	flash, store, ns := changedVolume(t)
	reopened := mountOK(t, store.dev)
	reopened.dev = blankBlockDevice{store.dev, map[int]bool{0: true, 1: true}}
	flash.CutPower(testflash.PowerCut{})
	if err := reopened.PutMeta(ns, "other", nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("PutMeta() error = %v, want %v", err, ErrCorrupt)
	}
	if n := flash.Ops(); n != 0 {
		t.Fatalf("PutMeta() did %d flash operations, want none", n)
	}
	reopened.dev = store.dev
	if err := reopened.PutMeta(ns, "other", nil); err != nil {
		t.Fatalf("PutMeta() after the superblocks read again error = %v", err)
	}
}

// TestCopyDamagedWhileMounted damages the current master node of a store that
// already checked its copies, and cuts power at every operation of the next
// compaction, which erases the other node.
func TestCopyDamagedWhileMounted(t *testing.T) {
	for op := 1; ; op++ {
		flash, store, _ := changedVolume(t)
		want := dump(t, store)
		corruptBlock(t, flash, store.masterSlot)
		flash.CutPower(testflash.PowerCut{Op: op})
		err := store.compact(1)
		flash.PowerOn()
		if got := dump(t, mountOK(t, store.dev)); !got.sameContent(want) {
			t.Fatalf("content after a cut at operation %d differs\ngot:%s\nwant:%s", op, got.describe(), want.describe())
		}
		if err == nil {
			return
		}
	}
}

// TestUnreadableCopyIsKept checks that a write neither goes ahead nor erases
// anything while a copy cannot be read, as it may be good.
func TestUnreadableCopyIsKept(t *testing.T) {
	for block := range journalStart {
		flash, store, ns := changedVolume(t)
		reopened := mountOK(t, store.dev)
		reopened.dev = failingReadDevice{store.dev, map[int]bool{block: true}}
		flash.CutPower(testflash.PowerCut{})
		if err := reopened.PutMeta(ns, "other", nil); !errors.Is(err, errTestIO) {
			t.Fatalf("PutMeta() with block %d unreadable error = %v, want %v", block, err, errTestIO)
		}
		if n := flash.Ops(); n != 0 {
			t.Fatalf("PutMeta() with block %d unreadable did %d flash operations, want none", block, n)
		}
		reopened.dev = store.dev
		if err := reopened.PutMeta(ns, "other", nil); err != nil {
			t.Fatalf("PutMeta() with block %d readable again error = %v", block, err)
		}
	}
}

// TestUpgradeCompletesMaster mounts a volume whose other master node is of the
// generation before, as versions that wrote one node per compaction left it.
func TestUpgradeCompletesMaster(t *testing.T) {
	for _, current := range []int{masterBlockA, masterBlockB} {
		flash, store, ns := changedVolume(t)
		want := dump(t, store)
		old := store.master
		old.Sequence--
		old.Region = 1 - old.Region
		other := masterBlockA + masterBlockB - current
		if err := writeMaster(store.dev, other, old); err != nil {
			t.Fatalf("writeMaster() error = %v", err)
		}
		upgraded := mountOK(t, store.dev)
		if got := dump(t, upgraded); !got.sameContent(want) {
			t.Fatalf("upgraded content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
		}
		if err := upgraded.PutMeta(ns, "other", nil); err != nil {
			t.Fatalf("PutMeta() error = %v", err)
		}
		want = dump(t, upgraded)
		corruptBlock(t, flash, current)
		if got := dump(t, mountOK(t, store.dev)); !got.sameContent(want) {
			t.Fatalf("content with block %d damaged differs\ngot:%s\nwant:%s", current, got.describe(), want.describe())
		}
	}
}

// TestDamageAfterCutCompaction cuts power at every operation of a write that
// compacts, twice in a row, and then damages a master node. The mount must
// fail or have the content of the completed writes, and never that of the
// other region. With one more write between the cut and the damage it must
// not fail either.
func TestDamageAfterCutCompaction(t *testing.T) {
	const ops = 9 // region, snapshot, both master nodes, the record
	for cut := range ops * ops * 2 * 2 {
		first, second := cut%ops+1, cut/ops%ops+1
		damaged, write := masterBlockA+cut/ops/ops%2, cut/ops/ops/2 == 1
		flash, dev := testdev.New(t)
		if err := Format(dev, FormatOptions{}); err != nil {
			t.Fatalf("Format() error = %v", err)
		}
		store := mountOK(t, dev)
		ns := createNamespace(t, store, "config")
		fillJournal(t, store, ns)
		old, err := store.GetMeta(ns, "key")
		if err != nil {
			t.Fatalf("GetMeta() error = %v", err)
		}
		stored := []string{string(old)}
		for i, op := range []int{first, second} {
			value := fmt.Sprintf("cut %d", i)
			flash.CutPower(testflash.PowerCut{Op: op, Keep: 20})
			err := store.PutMeta(ns, "key", []byte(value))
			flash.PowerOn()
			if err == nil {
				stored = []string{value}
			} else {
				stored = append(stored, value)
			}
			store = mountOK(t, dev)
			got, err := store.GetMeta(ns, "key")
			if err != nil || !slices.Contains(stored, string(got)) {
				t.Fatalf("cuts at %d, %d: GetMeta() = %q, %v, want one of %q", first, second, got, err, stored)
			}
			stored = []string{string(got)}
		}
		if write {
			if err := store.PutMeta(ns, "key", []byte("written")); err != nil {
				t.Fatalf("cuts at %d, %d: PutMeta() error = %v", first, second, err)
			}
			stored = []string{"written"}
		}
		corruptBlock(t, flash, damaged)
		store, err = Mount(dev, MountOptions{})
		if err != nil {
			if write || !errors.Is(err, ErrCorrupt) {
				t.Fatalf("cuts at %d, %d, block %d damaged, write %v: Mount() error = %v", first, second, damaged, write, err)
			}
			continue
		}
		if got, err := store.GetMeta(ns, "key"); err != nil || string(got) != stored[0] {
			t.Fatalf("cuts at %d, %d, block %d damaged, write %v: GetMeta() = %q, %v, want %q", first, second, damaged, write, got, err, stored[0])
		}
	}
}
