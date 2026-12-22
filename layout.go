package scree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"

	"src.kyanite.computer/scree/blkdev"
)

const (
	superMagic        = "SCREE\x00\x01\x00"
	superVersion      = uint32(2)
	minBlockCount     = 8
	defaultJournalLEB = 4

	// journalStart is the first journal block, after the two superblocks
	// and the two master nodes.
	journalStart = 4

	superOffsetMagic         = 0
	superOffsetVersion       = 8
	superOffsetBlockSize     = 12
	superOffsetBlockCount    = 16
	superOffsetWriteSize     = 20
	superOffsetJournalStart  = 24
	superOffsetJournalBlocks = 28
	superOffsetFlags         = 32
	superOffsetCRC           = 36
	superSize                = 40

	superFlagAuth = uint32(1 << 0)
)

// errErased reports a superblock that was never written. It is a form of
// ErrCorrupt, which Mount turns into ErrNotFormatted if the backup is bad too.
var errErased = fmt.Errorf("superblock is erased: %w", ErrCorrupt)

type superblock struct {
	BlockSize     uint32
	BlockCount    uint32
	WriteSize     uint32
	JournalStart  uint32
	JournalBlocks uint32
	Flags         uint32
}

// regionBlocks returns the size of a journal region: the journal area holds
// two, and a block that does not fit in both goes unused.
func (sb superblock) regionBlocks() int {
	return int(sb.JournalBlocks) / 2
}

// unitSize returns the size superblocks, master nodes and journal records are
// written in: the smallest multiple of the write size that holds a superblock.
func unitSize(writeSize int) int {
	return (superSize + writeSize - 1) / writeSize * writeSize
}

// programUnit programs an erased unit with buf and reads it back, since NOR
// flash ignores a program without an error if write enable or block protection
// is wrong. The error is nil if the unit holds buf, whatever the device said of
// the write. got is what the unit holds, or nil if it cannot be read.
func programUnit(dev blkdev.BlockDevice, block, off int, buf []byte) (got []byte, err error) {
	err = dev.WriteAt(block, off, buf)
	got = make([]byte, len(buf))
	if readErr := dev.ReadAt(block, off, got); readErr != nil {
		return nil, errors.Join(err, fmt.Errorf("read back: %w", readErr))
	}
	if bytes.Equal(got, buf) {
		return got, nil
	}
	if err == nil {
		err = fmt.Errorf("%w: block %d offset %d", errNotWritten, block, off)
	}
	return got, err
}

// checkUnitSize rejects devices whose erase blocks cannot hold a unit.
func checkUnitSize(dev blkdev.BlockDevice) error {
	if unitSize(dev.WriteSize()) > dev.BlockSize() {
		return ErrUnsupportedFormat
	}
	return nil
}

func newSuperblock(dev blkdev.BlockDevice, opts FormatOptions) (superblock, error) {
	if err := checkUnitSize(dev); err != nil {
		return superblock{}, err
	}
	if dev.BlockCount() < minBlockCount || uint64(dev.BlockCount()) > math.MaxUint32 || uint64(dev.BlockSize()) > math.MaxUint32 {
		return superblock{}, ErrUnsupportedFormat
	}
	journalBlocks := opts.JournalBlocks
	if journalBlocks == 0 {
		journalBlocks = defaultJournalLEB
	}
	if journalBlocks < 2 || journalBlocks > dev.BlockCount()-journalStart {
		return superblock{}, ErrUnsupportedFormat
	}
	var flags uint32
	if opts.EnableAuth {
		return superblock{}, fmt.Errorf("%w: authenticated volumes are not implemented", ErrUnsupportedFormat)
	}
	return superblock{
		BlockSize:     uint32(dev.BlockSize()),
		BlockCount:    uint32(dev.BlockCount()),
		WriteSize:     uint32(dev.WriteSize()),
		JournalStart:  journalStart,
		JournalBlocks: uint32(journalBlocks),
		Flags:         flags,
	}, nil
}

func writeSuperblock(dev blkdev.BlockDevice, block int, sb superblock) error {
	if err := dev.EraseBlock(block); err != nil {
		return err
	}
	return programSuperblock(dev, block, sb)
}

// programSuperblock writes sb to an erased block.
func programSuperblock(dev blkdev.BlockDevice, block int, sb superblock) error {
	buf := make([]byte, unitSize(dev.WriteSize()))
	copy(buf[superOffsetMagic:], superMagic)
	binary.LittleEndian.PutUint32(buf[superOffsetVersion:], superVersion)
	binary.LittleEndian.PutUint32(buf[superOffsetBlockSize:], sb.BlockSize)
	binary.LittleEndian.PutUint32(buf[superOffsetBlockCount:], sb.BlockCount)
	binary.LittleEndian.PutUint32(buf[superOffsetWriteSize:], sb.WriteSize)
	binary.LittleEndian.PutUint32(buf[superOffsetJournalStart:], sb.JournalStart)
	binary.LittleEndian.PutUint32(buf[superOffsetJournalBlocks:], sb.JournalBlocks)
	binary.LittleEndian.PutUint32(buf[superOffsetFlags:], sb.Flags)
	binary.LittleEndian.PutUint32(buf[superOffsetCRC:], crc32.ChecksumIEEE(buf[:superOffsetCRC]))
	_, err := programUnit(dev, block, 0, buf)
	return err
}

func readSuperblock(dev blkdev.BlockDevice, block int) (superblock, error) {
	buf := make([]byte, unitSize(dev.WriteSize()))
	if err := dev.ReadAt(block, 0, buf); err != nil {
		return superblock{}, err
	}
	if isErased(buf, dev.EraseValue()) {
		return superblock{}, errErased
	}
	if string(buf[superOffsetMagic:superOffsetMagic+len(superMagic)]) != superMagic {
		return superblock{}, ErrCorrupt
	}
	gotCRC := binary.LittleEndian.Uint32(buf[superOffsetCRC:])
	if gotCRC != crc32.ChecksumIEEE(buf[:superOffsetCRC]) {
		return superblock{}, ErrCorrupt
	}
	if binary.LittleEndian.Uint32(buf[superOffsetVersion:]) != superVersion {
		return superblock{}, ErrUnsupportedFormat
	}
	sb := superblock{
		BlockSize:     binary.LittleEndian.Uint32(buf[superOffsetBlockSize:]),
		BlockCount:    binary.LittleEndian.Uint32(buf[superOffsetBlockCount:]),
		WriteSize:     binary.LittleEndian.Uint32(buf[superOffsetWriteSize:]),
		JournalStart:  binary.LittleEndian.Uint32(buf[superOffsetJournalStart:]),
		JournalBlocks: binary.LittleEndian.Uint32(buf[superOffsetJournalBlocks:]),
		Flags:         binary.LittleEndian.Uint32(buf[superOffsetFlags:]),
	}
	if uint64(sb.BlockSize) != uint64(dev.BlockSize()) || uint64(sb.BlockCount) != uint64(dev.BlockCount()) || uint64(sb.WriteSize) != uint64(dev.WriteSize()) {
		return superblock{}, ErrUnsupportedFormat
	}
	if sb.JournalStart < journalStart || sb.JournalBlocks < 2 || uint64(sb.JournalStart)+uint64(sb.JournalBlocks) > uint64(sb.BlockCount) {
		return superblock{}, ErrCorrupt
	}
	return sb, nil
}

// mountSuperblock returns the superblock. Both copies are the same from one
// Format to the next, so the backup stands in for a primary of any error.
func mountSuperblock(dev blkdev.BlockDevice) (superblock, error) {
	sb, err := readSuperblock(dev, 0)
	if err == nil {
		return sb, nil
	}
	backup, backupErr := readSuperblock(dev, 1)
	if backupErr == nil {
		return backup, nil
	}
	if errors.Is(err, errErased) && errors.Is(backupErr, ErrCorrupt) {
		return superblock{}, ErrNotFormatted
	}
	// A copy that could not be read may be valid, whatever the other holds.
	if !errors.Is(err, ErrCorrupt) {
		return superblock{}, fmt.Errorf("primary superblock: %w", err)
	}
	if !errors.Is(backupErr, ErrCorrupt) {
		return superblock{}, fmt.Errorf("backup superblock: %w", backupErr)
	}
	return superblock{}, fmt.Errorf("primary superblock: %w; backup superblock: %w", err, backupErr)
}
