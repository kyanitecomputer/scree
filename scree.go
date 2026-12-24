package scree

import (
	"fmt"
	"sync"

	"src.kyanite.computer/scree/blkdev"
)

// Store is a mounted Scree volume. Its methods may be called concurrently.
type Store struct {
	eraseMu    sync.Mutex // held by EraseDeleted, taken before mu
	mu         sync.RWMutex
	dev        blkdev.BlockDevice
	super      superblock
	master     masterNode
	masterSlot int
	// copied tells that both superblocks and both master nodes are current.
	copied bool
	// spareBlank tells that the region the journal is not in is erased.
	spareBlank bool
	// spareUses counts the compactions that began to use that region.
	spareUses  uint64
	journal    *journal
	namespaces map[NamespaceID]string
	nsByName   map[string]NamespaceID
	nextNS     NamespaceID
	logs       map[NamespaceID]*entryLog
	meta       map[NamespaceID]map[string][]byte
	damaged    int
	torn       bool
	readOnly   bool
	closed     bool
}

// Format initializes a Scree volume on a block device, which destroys the
// volume it held. A power loss during Format leaves either that volume or
// none: the superblocks go first and come last, and without one Mount
// reports ErrNotFormatted.
func Format(dev blkdev.BlockDevice, opts FormatOptions) error {
	if err := blkdev.Validate(dev); err != nil {
		return err
	}
	sb, err := newSuperblock(dev, opts)
	if err != nil {
		return err
	}
	for block := range 2 {
		if err := dev.EraseBlock(block); err != nil {
			return err
		}
	}
	for block := int(sb.JournalStart); block < int(sb.JournalStart+sb.JournalBlocks); block++ {
		if err := dev.EraseBlock(block); err != nil {
			return err
		}
	}
	master := newMasterNode(sb)
	for _, block := range []int{masterBlockA, masterBlockB} {
		if err := writeMaster(dev, block, master); err != nil {
			return err
		}
	}
	for _, block := range []int{1, 0} {
		if err := programSuperblock(dev, block, sb); err != nil {
			return err
		}
	}
	return dev.Sync()
}

// Mount opens an existing Scree volume on a block device. It reports
// ErrNotFormatted for a device without one and ErrCorrupt for a volume whose
// content is damaged, and never writes to the device. An error of the device
// is neither of the two, and Mount may be called again.
func Mount(dev blkdev.BlockDevice, opts MountOptions) (*Store, error) {
	if err := blkdev.Validate(dev); err != nil {
		return nil, err
	}
	if err := checkUnitSize(dev); err != nil {
		return nil, err
	}
	sb, err := mountSuperblock(dev)
	if err != nil {
		return nil, err
	}
	if sb.Flags&superFlagAuth != 0 {
		return nil, fmt.Errorf("%w: authenticated volumes are not implemented", ErrUnsupportedFormat)
	}
	// Once more after an error, as a read that failed or came back blank may
	// have been a passing fault.
	for range 2 {
		var store *Store
		if store, err = mountJournal(dev, sb); err == nil {
			store.readOnly = opts.ReadOnly
			return store, nil
		}
	}
	return nil, err
}

// mountJournal returns the store with the content of the journal. Flash that
// does not answer for a moment reads as erased, which ends the journal early,
// and the next compaction would lose the records after that for good. Such a
// spell either lasts until the master nodes are read again or is over when
// the end of the journal is.
func mountJournal(dev blkdev.BlockDevice, sb superblock) (*Store, error) {
	master, slot, err := mountMaster(dev)
	if err != nil {
		return nil, err
	}
	if err := validateMaster(sb, master); err != nil {
		return nil, err
	}
	store := newStore(dev, sb, master, slot)
	if err := store.replayEntries(); err != nil {
		return nil, err
	}
	again, _, err := mountMaster(dev)
	if err != nil {
		return nil, err
	}
	if again != master {
		return nil, fmt.Errorf("%w: the master node changed during the mount", ErrCorrupt)
	}
	if err := store.journal.checkEnd(); err != nil {
		return nil, err
	}
	store.torn = store.journal.torn
	return store, nil
}

func newStore(dev blkdev.BlockDevice, sb superblock, master masterNode, slot int) *Store {
	return &Store{
		dev:        dev,
		super:      sb,
		master:     master,
		masterSlot: slot,
		journal:    openJournal(dev, sb, int(master.Region)),
		namespaces: make(map[NamespaceID]string),
		nsByName:   make(map[string]NamespaceID),
		nextNS:     1,
		logs:       make(map[NamespaceID]*entryLog),
		meta:       make(map[NamespaceID]map[string][]byte),
	}
}

// Stats returns storage statistics. They need no error and stay available
// after Close.
func (s *Store) Stats() StoreStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return StoreStats{
		TotalBlocks:      int(s.super.BlockCount),
		FreeBlocks:       int(s.master.FreeBlocks),
		JournalUnits:     s.journal.capacityUnits(),
		JournalUsedUnits: s.journal.nextUnit,
		Compactions:      s.master.Sequence,
		DamagedRecords:   s.damaged,
		TornRecord:       s.torn,
	}
}

// StoreStats describes storage usage.
type StoreStats struct {
	// TotalBlocks and FreeBlocks come from the layout fixed at format time.
	TotalBlocks int
	FreeBlocks  int

	// JournalUnits is how many records the live journal region holds when
	// full, JournalUsedUnits how many it holds now. A write that finds the
	// region nearly full compacts the journal into the other one.
	JournalUnits     int
	JournalUsedUnits int

	// Compactions is how often the journal moved to the other region since
	// the volume was formatted.
	Compactions uint64

	// DamagedRecords is how many records Mount found damaged and skipped.
	// Each is a lost change: data that is gone or, if it was a removal, back.
	// The next compaction erases the evidence, so a caller should log it. A
	// volume last written by a version that appended after a write cut short
	// counts those writes too, until it compacts.
	DamagedRecords int

	// TornRecord tells that Mount found no valid record in the last unit of
	// the journal. That is what a write cut short by power loss leaves, which
	// loses nothing that was stored; damage to the last record looks the same,
	// and so does a stray bit in the unused part of the journal.
	TornRecord bool
}

// Close syncs the device and closes the store, whose methods then return
// ErrClosed. The device stays open; it belongs to the caller.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.closed = true
	if s.readOnly {
		return nil
	}
	return s.dev.Sync()
}
