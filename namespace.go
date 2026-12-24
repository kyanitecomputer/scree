package scree

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"
)

// NamespaceID identifies a Scree namespace.
type NamespaceID uint64

// NamespaceEntry describes a namespace.
type NamespaceEntry struct {
	ID   NamespaceID
	Name string
}

// CreateNamespace creates a named namespace. It returns the one of that name if
// there is one.
func (s *Store) CreateNamespace(name string) (NamespaceID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	if s.readOnly {
		return 0, ErrReadOnly
	}
	if name == "" {
		return 0, ErrInvalidArgument
	}
	if id, ok := s.nsByName[name]; ok {
		if !s.journal.failed {
			return id, nil
		}
		// After a failed delete the flash may no longer hold the namespace. A
		// compaction writes it again, and fits where a new record may not.
		if err := s.compact(0); err != nil {
			return 0, err
		}
		return id, nil
	}
	id := s.nextNS
	data, err := encodeNamespaceRecord(id, name)
	if err != nil {
		return 0, err
	}
	if err := s.appendGrowing(recordNamespaceCreate, data); err != nil {
		return 0, err
	}
	s.applyNamespaceCreate(id, name)
	return id, nil
}

// LookupNamespace returns the namespace ID for name.
func (s *Store) LookupNamespace(name string) (NamespaceID, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, false, ErrClosed
	}
	id, ok := s.nsByName[name]
	return id, ok, nil
}

// ListNamespaces returns all namespaces ordered by ID.
func (s *Store) ListNamespaces() ([]NamespaceEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}
	entries := make([]NamespaceEntry, 0, len(s.namespaces))
	for id, name := range s.namespaces {
		entries = append(entries, NamespaceEntry{ID: id, Name: name})
	}
	slices.SortFunc(entries, func(a, b NamespaceEntry) int { return cmp.Compare(a.ID, b.ID) })
	return entries, nil
}

// DeleteNamespace deletes a namespace and its in-memory entries.
func (s *Store) DeleteNamespace(id NamespaceID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if _, ok := s.namespaces[id]; !ok {
		return ErrNotFound
	}
	data := make([]byte, 8)
	binary.LittleEndian.PutUint64(data, uint64(id))
	if err := s.appendRecord(recordNamespaceDelete, data); err != nil {
		return err
	}
	s.applyNamespaceDelete(id)
	return nil
}

// checkNamespace returns ErrNotFound if ns does not exist.
func (s *Store) checkNamespace(ns NamespaceID) error {
	if _, ok := s.namespaces[ns]; !ok {
		return ErrNotFound
	}
	return nil
}

func (s *Store) applyNamespaceCreate(id NamespaceID, name string) {
	s.namespaces[id] = name
	s.nsByName[name] = id
	if id >= s.nextNS {
		s.nextNS = id + 1
	}
}

func (s *Store) applyNamespaceDelete(id NamespaceID) {
	name := s.namespaces[id]
	delete(s.namespaces, id)
	delete(s.nsByName, name)
	delete(s.logs, id)
	delete(s.meta, id)
}

func encodeNamespaceRecord(id NamespaceID, name string) ([]byte, error) {
	if len(name) > math.MaxUint16 {
		return nil, ErrInvalidArgument
	}
	data := make([]byte, 10+len(name))
	binary.LittleEndian.PutUint64(data, uint64(id))
	binary.LittleEndian.PutUint16(data[8:], uint16(len(name)))
	copy(data[10:], name)
	return data, nil
}

func decodeNamespaceRecord(data []byte) (NamespaceID, string, error) {
	if len(data) < 10 {
		return 0, "", ErrCorrupt
	}
	nameLen := int(binary.LittleEndian.Uint16(data[8:]))
	if 10+nameLen > len(data) {
		return 0, "", ErrCorrupt
	}
	return NamespaceID(binary.LittleEndian.Uint64(data)), string(data[10 : 10+nameLen]), nil
}
