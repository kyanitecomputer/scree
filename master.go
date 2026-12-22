package scree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"src.kyanite.computer/scree/blkdev"
)

const (
	masterMagic = "SCREEM\x01\x00"

	masterOffsetMagic      = 0
	masterOffsetSequence   = 8
	masterOffsetFreeStart  = 16
	masterOffsetFreeBlocks = 20
	masterOffsetRegion     = 24
	masterOffsetCRC        = 28

	// masterBlocks are the blocks of the two master nodes.
	masterBlockA = 2
	masterBlockB = 3
)

// masterNode is the commit point of the volume. The node with the higher
// sequence is current; the other is the one the next commit overwrites.
type masterNode struct {
	Sequence   uint64
	FreeStart  uint32
	FreeBlocks uint32
	// Region is the half of the journal area that holds the live journal.
	Region uint32
}

func newMasterNode(sb superblock) masterNode {
	start := sb.JournalStart + sb.JournalBlocks
	return masterNode{FreeStart: start, FreeBlocks: sb.BlockCount - start}
}

func writeMaster(dev blkdev.BlockDevice, block int, m masterNode) error {
	buf := make([]byte, unitSize(dev.WriteSize()))
	copy(buf[masterOffsetMagic:], masterMagic)
	binary.LittleEndian.PutUint64(buf[masterOffsetSequence:], m.Sequence)
	binary.LittleEndian.PutUint32(buf[masterOffsetFreeStart:], m.FreeStart)
	binary.LittleEndian.PutUint32(buf[masterOffsetFreeBlocks:], m.FreeBlocks)
	binary.LittleEndian.PutUint32(buf[masterOffsetRegion:], m.Region)
	binary.LittleEndian.PutUint32(buf[masterOffsetCRC:], crc32.ChecksumIEEE(buf[:masterOffsetCRC]))
	if err := dev.EraseBlock(block); err != nil {
		return err
	}
	return dev.WriteAt(block, 0, buf)
}

func readMaster(dev blkdev.BlockDevice, block int) (masterNode, error) {
	buf := make([]byte, unitSize(dev.WriteSize()))
	if err := dev.ReadAt(block, 0, buf); err != nil {
		return masterNode{}, err
	}
	if string(buf[masterOffsetMagic:masterOffsetMagic+len(masterMagic)]) != masterMagic {
		return masterNode{}, ErrCorrupt
	}
	gotCRC := binary.LittleEndian.Uint32(buf[masterOffsetCRC:])
	if gotCRC != crc32.ChecksumIEEE(buf[:masterOffsetCRC]) {
		return masterNode{}, ErrCorrupt
	}
	return masterNode{
		Sequence:   binary.LittleEndian.Uint64(buf[masterOffsetSequence:]),
		FreeStart:  binary.LittleEndian.Uint32(buf[masterOffsetFreeStart:]),
		FreeBlocks: binary.LittleEndian.Uint32(buf[masterOffsetFreeBlocks:]),
		Region:     binary.LittleEndian.Uint32(buf[masterOffsetRegion:]),
	}, nil
}

// mountMaster returns the current master node and the block it is in. It uses
// one node alone only if the other holds no valid one: a node that could not
// be read may be the current one, and the other then names an old journal.
func mountMaster(dev blkdev.BlockDevice) (masterNode, int, error) {
	a, errA := readMaster(dev, masterBlockA)
	if errA != nil && !errors.Is(errA, ErrCorrupt) {
		return masterNode{}, 0, fmt.Errorf("primary master: %w", errA)
	}
	b, errB := readMaster(dev, masterBlockB)
	if errB != nil && !errors.Is(errB, ErrCorrupt) {
		return masterNode{}, 0, fmt.Errorf("backup master: %w", errB)
	}
	switch {
	case errA == nil && errB == nil && b.Sequence > a.Sequence:
		return b, masterBlockB, nil
	case errA == nil:
		return a, masterBlockA, nil
	case errB == nil:
		return b, masterBlockB, nil
	}
	return masterNode{}, 0, fmt.Errorf("primary master: %w; backup master: %w", errA, errB)
}

// commitMaster makes m the current master node by writing it over the other
// node. A power loss during the write leaves the node that was current, and
// the write is complete when its CRC reads back valid. It returns the block
// of the new node.
func commitMaster(dev blkdev.BlockDevice, current int, m masterNode) (int, error) {
	block := masterBlockA + masterBlockB - current
	err := writeMaster(dev, block, m)
	if err == nil {
		return block, nil
	}
	got, readErr := readMaster(dev, block)
	switch {
	case readErr == nil && got == m:
		return block, nil
	case readErr != nil && !errors.Is(readErr, ErrCorrupt):
		return current, fmt.Errorf("%w: %w; read back: %w", errUnverified, err, readErr)
	}
	return current, err
}

func validateMaster(sb superblock, m masterNode) error {
	if m.Region > 1 {
		return ErrCorrupt
	}
	if m.FreeStart != sb.JournalStart+sb.JournalBlocks {
		return ErrCorrupt
	}
	if uint64(m.FreeStart)+uint64(m.FreeBlocks) != uint64(sb.BlockCount) {
		return ErrCorrupt
	}
	return nil
}
