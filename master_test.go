// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"

	"src.kyanite.computer/scree/blkdev"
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
