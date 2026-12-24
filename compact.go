// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"encoding/binary"
	"maps"
	"runtime"
	"slices"
)

// appendRecord appends a record to the journal. If the free space is down to
// what the type of record may not use, it first compacts the journal, which
// frees the space of everything the live state no longer needs. It also
// compacts instead of appending after a torn unit, so that replay can tell a
// damaged record from a write that was cut short.
func (s *Store) appendRecord(typ recordType, data []byte) error {
	record := journalEntry{Type: typ, Data: data}
	if err := s.journal.check(record); err != nil {
		return err
	}
	if err := s.restoreCopies(); err != nil {
		return err
	}
	reserve := reservedUnits(typ, s.journal.capacityUnits())
	if s.journal.freeUnits() > reserve && !s.journal.torn {
		return s.journal.append(record)
	}
	if err := s.compact(reserve); err != nil {
		return err
	}
	return s.journal.append(record)
}

// reservedUnits returns how many units of a journal of capacity units a
// record of type typ may not take. A record that removes data may take any,
// so that a full store can always free space. One that adds data leaves an
// eighth.
func reservedUnits(typ recordType, capacity int) int {
	switch typ {
	case recordEntryRemove, recordNamespaceDelete, recordMetaDelete, recordNamespacePurge,
		recordNamespacePurgeUpTo, recordSetLastSequence:
		return 0
	}
	return max(1, capacity/8)
}

// appendGrowing appends a record that adds to the live state instead of
// replacing a part of it. It refuses more live records than leave a compaction
// a sixteenth of the journal to free: up to the limit of the space alone, each
// write to a nearly full store would compact, and erase half the flash.
func (s *Store) appendGrowing(typ recordType, data []byte) error {
	capacity := s.journal.capacityUnits()
	if s.liveRecords() >= capacity-reservedUnits(typ, capacity)-max(1, capacity/16) {
		return ErrNoSpace
	}
	return s.appendRecord(typ, data)
}

// liveRecords returns how many records snapshot returns.
func (s *Store) liveRecords() int {
	n := len(s.namespaces)
	if _, ok := s.namespaces[s.nextNS-1]; !ok && s.nextNS > 1 {
		n++
	}
	for id := range s.namespaces {
		log := s.logs[id]
		n += len(s.meta[id]) + log.len()
		if _, ok := log.get(log.lastSeq()); !ok && log.lastSeq() > 0 {
			n++
		}
	}
	return n
}

// compact moves the live state into the other journal region and makes that
// the journal, with reserve units and one more free. The old region stays
// valid until the master node commit, so a power loss or failure up to there
// leaves the journal as it was. An error after the commit comes from the
// second copy of the master node, which the next change writes again.
func (s *Store) compact(reserve int) error {
	// The commit erases one master node, so check that the other still reads.
	s.copied = false
	if err := s.restoreCopies(); err != nil {
		return err
	}
	records, err := s.snapshot()
	if err != nil {
		return err
	}
	if len(records)+reserve+1 > s.journal.capacityUnits() {
		return ErrNoSpace
	}
	next := openJournal(s.dev, s.super, 1-int(s.master.Region))
	blank := s.spareBlank
	s.spareBlank = false
	s.spareUses++
	if !blank {
		if err := next.erase(); err != nil {
			return err
		}
	}
	for _, record := range records {
		if err := next.append(record); err != nil {
			return err
		}
	}
	// A block whose erase was ignored still holds records from before the
	// last compaction, which replay would take for new ones.
	if err := next.checkErased(); err != nil {
		return err
	}
	if err := s.dev.Sync(); err != nil {
		return err
	}
	master := s.master
	master.Sequence++
	master.Region = 1 - master.Region
	s.copied = false
	slot, err := commitMaster(s.dev, s.masterSlot, master)
	if err != nil {
		return err
	}
	s.journal, s.master, s.masterSlot = next, master, slot
	return s.restoreCopies()
}

// EraseDeleted erases from the flash what the store no longer holds, such as
// deleted keys and replaced passwords. Without it a removed or replaced value
// stays readable on the flash until the journal has compacted twice, which may
// take months. It erases the unused region, compacts the journal into it and
// erases the region the journal was in. That takes some tens of milliseconds
// per erase block of NOR flash, more for large ones.
//
// The store stays usable meanwhile: other calls wait for an erase block, or for
// the compaction, which erases both master nodes. Only if they compact
// the journal three times during the erase of a region, they wait for a whole
// one. What they remove may be left on the flash, for the next EraseDeleted.
// Close ends it with ErrClosed after the current block.
//
// After an error or a loss of power old values may be left, and the caller has
// to call it again.
func (s *Store) EraseDeleted() error {
	s.eraseMu.Lock()
	defer s.eraseMu.Unlock()
	if err := s.eraseSpare(); err != nil {
		return err
	}
	if err := s.compactForErase(); err != nil {
		return err
	}
	return s.eraseSpare()
}

func (s *Store) compactForErase() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.eraseAllowed(); err != nil {
		return err
	}
	return s.compact(0)
}

func (s *Store) eraseAllowed() error {
	if s.closed {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	return nil
}

// eraseSpareTries is how often eraseSpare lets the compactions of others get in
// its way before it keeps them out.
const eraseSpareTries = 3

// eraseSpare erases the region the journal is not in, one block at a time with
// the store unlocked in between. Nothing reads that region: after a loss of
// power the next compaction erases it again. If one uses the region meanwhile,
// eraseSpare starts over. s.eraseMu must be held.
func (s *Store) eraseSpare() error {
	for range eraseSpareTries {
		if done, err := s.eraseSpareInSteps(); done || err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.super.regionBlocks() {
		if err := s.eraseSpareBlock(i); err != nil {
			return err
		}
	}
	return nil
}

// eraseSpareInSteps reports whether it erased the whole region.
func (s *Store) eraseSpareInSteps() (done bool, err error) {
	var uses uint64
	for i := range s.super.regionBlocks() {
		if ok, err := s.eraseSpareStep(i, &uses); !ok || err != nil {
			return false, err
		}
		// On a single core the one who waits for the lock gets it only if it runs.
		runtime.Gosched()
	}
	return true, nil
}

// eraseSpareStep erases block i with the store locked. It reports false if a
// compaction used the region since block 0, for which it sets uses. The unlock
// is deferred so that a panic of the flash driver does not leave a store that
// blocks every call after the caller recovered.
func (s *Store) eraseSpareStep(i int, uses *uint64) (ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i == 0 {
		*uses = s.spareUses
	}
	if s.spareUses != *uses {
		return false, nil
	}
	return true, s.eraseSpareBlock(i)
}

// eraseSpareBlock erases block i of the spare region. After the last one the
// region is blank, provided the ones before were erased since a compaction last
// used it. s.mu must be held.
func (s *Store) eraseSpareBlock(i int) error {
	if err := s.eraseAllowed(); err != nil {
		return err
	}
	// After a failed commit the newest master node may name the spare region.
	if err := s.restoreCopies(); err != nil {
		return err
	}
	s.spareBlank = false
	spare := openJournal(s.dev, s.super, 1-int(s.master.Region))
	if err := spare.eraseBlock(i); err != nil {
		return err
	}
	if i < spare.blocks-1 {
		return nil
	}
	if err := s.dev.Sync(); err != nil {
		return err
	}
	s.spareBlank = true
	return nil
}

// snapshot returns the records that rebuild the live state: the namespaces,
// each followed by its metadata and entries, and what is needed to go on
// numbering namespaces and entries where the store left off.
func (s *Store) snapshot() ([]journalEntry, error) {
	var records []journalEntry
	ids := slices.Sorted(maps.Keys(s.namespaces))
	for _, id := range ids {
		data, err := encodeNamespaceRecord(id, s.namespaces[id])
		if err != nil {
			return nil, err
		}
		records = append(records, journalEntry{Type: recordNamespaceCreate, Data: data})
	}
	var highest NamespaceID
	if len(ids) > 0 {
		highest = ids[len(ids)-1]
	}
	if s.nextNS > highest+1 {
		data := binary.LittleEndian.AppendUint64(nil, uint64(s.nextNS))
		records = append(records, journalEntry{Type: recordNextNamespace, Data: data})
	}
	for _, id := range ids {
		namespaceRecords, err := s.snapshotNamespace(id)
		if err != nil {
			return nil, err
		}
		records = append(records, namespaceRecords...)
	}
	return records, nil
}

// snapshotNamespace returns the records of the metadata and entries of a
// namespace, and of the last sequence if it is past the last entry.
func (s *Store) snapshotNamespace(id NamespaceID) ([]journalEntry, error) {
	var records []journalEntry
	for _, key := range slices.Sorted(maps.Keys(s.meta[id])) {
		data, err := encodeMetaRecord(id, key, s.meta[id][key])
		if err != nil {
			return nil, err
		}
		records = append(records, journalEntry{Type: recordMetaPut, Data: data})
	}
	log := s.logs[id]
	var last uint64
	for entry := range log.ascending() {
		data, err := encodeEntryRecord(entryRecord{Namespace: id, StoredEntry: entry})
		if err != nil {
			return nil, err
		}
		records = append(records, journalEntry{Type: recordEntry, Data: data})
		last = entry.Sequence
	}
	if log.lastSeq() > last {
		data := encodeNamespaceSequence(id, log.lastSeq())
		records = append(records, journalEntry{Type: recordSetLastSequence, Data: data})
	}
	return records, nil
}
