package scree

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"src.kyanite.computer/scree/blkdev"
)

const (
	journalMagic = uint16(0x5c5e)

	journalOffsetMagic  = 0
	journalOffsetType   = 2
	journalOffsetLength = 4
	journalOffsetCRC    = 8
	journalOffsetData   = 12
)

type journal struct {
	dev       blkdev.BlockDevice
	start     int
	blocks    int
	writeUnit int
	nextUnit  int
	// torn tells that the last unit before nextUnit holds no valid record, or
	// that a failed write left a unit in an unknown state.
	torn bool
	// failed tells that the last append failed. Its record may be on the flash
	// all the same, without the store knowing; after a mount it knows.
	failed bool
}

// recordType identifies the kind of a journal record. The values are part of
// the on-flash format.
type recordType uint16

const (
	recordEntry              recordType = 1
	recordNamespaceCreate    recordType = 2
	recordNamespaceDelete    recordType = 3
	recordMetaPut            recordType = 4
	recordMetaDelete         recordType = 5
	recordEntryRemove        recordType = 6
	recordNamespacePurge     recordType = 7
	recordNamespacePurgeUpTo recordType = 8
	recordSetLastSequence    recordType = 9
	recordNextNamespace      recordType = 10
)

type journalEntry struct {
	Type recordType
	Data []byte
}

// openJournal returns the journal in one of the two regions of sb. It
// appends only after replay found the end of the journal, or erase cleared
// the region.
func openJournal(dev blkdev.BlockDevice, sb superblock, region int) *journal {
	return &journal{
		dev:       dev,
		start:     int(sb.JournalStart) + region*sb.regionBlocks(),
		blocks:    sb.regionBlocks(),
		writeUnit: unitSize(dev.WriteSize()),
	}
}

// erase erases the region, which empties the journal.
func (j *journal) erase() error {
	for i := range j.blocks {
		if err := j.dev.EraseBlock(j.start + i); err != nil {
			return err
		}
	}
	j.nextUnit = 0
	j.torn = false
	return nil
}

// eraseBlock erases block i of the region and reports ErrCorrupt if it is not
// erased then.
func (j *journal) eraseBlock(i int) error {
	if err := j.dev.EraseBlock(j.start + i); err != nil {
		return err
	}
	units := j.dev.BlockSize() / j.writeUnit
	return j.checkErasedUnits(i*units, (i+1)*units)
}

func (j *journal) append(entry journalEntry) error {
	if err := j.check(entry); err != nil {
		return err
	}
	if j.nextUnit >= j.capacityUnits() {
		return ErrNoSpace
	}
	buf := make([]byte, j.writeUnit)
	fillErased(buf, j.dev.EraseValue())
	binary.LittleEndian.PutUint16(buf[journalOffsetMagic:], journalMagic)
	binary.LittleEndian.PutUint16(buf[journalOffsetType:], uint16(entry.Type))
	binary.LittleEndian.PutUint32(buf[journalOffsetLength:], uint32(len(entry.Data)))
	copy(buf[journalOffsetData:], entry.Data)
	binary.LittleEndian.PutUint32(buf[journalOffsetCRC:], journalCRC(buf, len(entry.Data)))
	block, off := j.location(j.nextUnit)
	// Stay set if the flash driver panics, which may be after the program.
	j.torn, j.failed = true, true
	got, err := programUnit(j.dev, block, off, buf)
	// Also after a read back that is erased: it may have been the read that
	// went wrong.
	j.torn, j.failed = err != nil, err != nil
	if err == nil || got != nil && !isErased(got, j.dev.EraseValue()) {
		// The unit cannot be programmed again before the block is erased. One
		// that is still erased is used again, as replay stops at the first.
		j.nextUnit++
	}
	return err
}

// check returns ErrInvalidArgument for a record that does not fit in a unit.
func (j *journal) check(entry journalEntry) error {
	if len(entry.Data) > j.writeUnit-journalOffsetData {
		return fmt.Errorf("%w: record of %d bytes exceeds the journal unit", ErrInvalidArgument, len(entry.Data))
	}
	return nil
}

// freeUnits returns how many units the journal has left to append to.
func (j *journal) freeUnits() int {
	return j.capacityUnits() - j.nextUnit
}

// replay reads the journal up to its first erased unit, where the next
// append goes. It returns the records of the units before and the number of
// them that hold no valid record: a write that power loss or an error cut
// short leaves such a unit, which is skipped.
func (j *journal) replay() (entries []journalEntry, bad int, err error) {
	buf := make([]byte, j.writeUnit)
	unit := 0
	for ; unit < j.capacityUnits(); unit++ {
		block, off := j.location(unit)
		if err := j.dev.ReadAt(block, off, buf); err != nil {
			return nil, 0, err
		}
		if isErased(buf, j.dev.EraseValue()) {
			break
		}
		entry, ok := j.decodeUnit(buf)
		j.torn = !ok
		if !ok {
			bad++
			continue
		}
		entries = append(entries, entry)
	}
	j.nextUnit = unit
	return entries, bad, nil
}

// checkErased reports ErrCorrupt if a unit after the end of the journal is
// programmed.
func (j *journal) checkErased() error {
	return j.checkErasedUnits(j.nextUnit, j.capacityUnits())
}

func (j *journal) checkErasedUnits(from, to int) error {
	buf := make([]byte, j.writeUnit)
	for unit := from; unit < to; unit++ {
		block, off := j.location(unit)
		if err := j.dev.ReadAt(block, off, buf); err != nil {
			return err
		}
		if !isErased(buf, j.dev.EraseValue()) {
			return fmt.Errorf("%w: journal unit %d is programmed after the end of the journal", ErrCorrupt, unit)
		}
	}
	return nil
}

// checkEnd reports ErrCorrupt if a unit after the end of the journal holds a
// record: the read that ended the journal was wrong then. Anything else there,
// a stray bit or what a cut write left, only makes the next write compact, so
// that no record is appended over it.
func (j *journal) checkEnd() error {
	buf := make([]byte, j.writeUnit)
	for unit := j.nextUnit; unit < j.capacityUnits(); unit++ {
		block, off := j.location(unit)
		if err := j.dev.ReadAt(block, off, buf); err != nil {
			return err
		}
		if isErased(buf, j.dev.EraseValue()) {
			continue
		}
		if _, ok := j.decodeUnit(buf); ok {
			return fmt.Errorf("%w: journal unit %d is in use after the end of the journal", ErrCorrupt, unit)
		}
		j.torn = true
	}
	return nil
}

// decodeUnit returns the record of a programmed unit, if it holds a valid one.
func (j *journal) decodeUnit(buf []byte) (journalEntry, bool) {
	if binary.LittleEndian.Uint16(buf[journalOffsetMagic:]) != journalMagic {
		return journalEntry{}, false
	}
	length32 := binary.LittleEndian.Uint32(buf[journalOffsetLength:])
	if uint64(length32) > uint64(j.writeUnit-journalOffsetData) {
		return journalEntry{}, false
	}
	length := int(length32)
	if journalCRC(buf, length) != binary.LittleEndian.Uint32(buf[journalOffsetCRC:]) {
		return journalEntry{}, false
	}
	data := make([]byte, length)
	copy(data, buf[journalOffsetData:journalOffsetData+length])
	return journalEntry{Type: recordType(binary.LittleEndian.Uint16(buf[journalOffsetType:])), Data: data}, true
}

var zeroCRC [journalOffsetData - journalOffsetCRC]byte

// journalCRC returns the CRC of a unit's record from its type to the end of
// its data, with the CRC field taken as zero.
func journalCRC(buf []byte, length int) uint32 {
	crc := crc32.Update(0, crc32.IEEETable, buf[journalOffsetType:journalOffsetCRC])
	crc = crc32.Update(crc, crc32.IEEETable, zeroCRC[:])
	return crc32.Update(crc, crc32.IEEETable, buf[journalOffsetData:journalOffsetData+length])
}

func (j *journal) capacityUnits() int {
	return j.blocks * (j.dev.BlockSize() / j.writeUnit)
}

func (j *journal) location(unit int) (block int, off int) {
	unitsPerBlock := j.dev.BlockSize() / j.writeUnit
	return j.start + unit/unitsPerBlock, (unit % unitsPerBlock) * j.writeUnit
}

func fillErased(buf []byte, erased byte) {
	for i := range buf {
		buf[i] = erased
	}
}

func isErased(buf []byte, erased byte) bool {
	for _, b := range buf {
		if b != erased {
			return false
		}
	}
	return true
}
