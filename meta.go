package scree

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
)

// PutMeta stores metadata for a namespace. It writes nothing if key already
// has the value data.
func (s *Store) PutMeta(ns NamespaceID, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if key == "" {
		return ErrInvalidArgument
	}
	if err := s.checkNamespace(ns); err != nil {
		return err
	}
	record, err := encodeMetaRecord(ns, key, data)
	if err != nil {
		return err
	}
	write := s.appendGrowing
	if old, ok := s.meta[ns][key]; ok {
		// After a failed write the flash may hold another value.
		if bytes.Equal(old, data) && !s.journal.torn {
			return nil
		}
		write = s.appendRecord
	}
	if err := write(recordMetaPut, record); err != nil {
		return err
	}
	s.applyMetaPut(ns, key, data)
	return nil
}

// GetMeta returns metadata for a namespace.
func (s *Store) GetMeta(ns NamespaceID, key string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.meta[ns] == nil {
		return nil, ErrNotFound
	}
	data, ok := s.meta[ns][key]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(data), nil
}

// MetaKeys returns the metadata keys stored in a namespace, sorted. It returns
// an empty slice (not an error) for an unknown or empty namespace.
func (s *Store) MetaKeys(ns NamespaceID) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}
	m := s.meta[ns]
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

// DeleteMeta removes metadata from a namespace. It writes nothing if there is
// no such key. The value stays on the flash until EraseDeleted.
func (s *Store) DeleteMeta(ns NamespaceID, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if key == "" {
		return ErrInvalidArgument
	}
	if err := s.checkNamespace(ns); err != nil {
		return err
	}
	// After a failed write the flash may hold a key that the store does not.
	if _, ok := s.meta[ns][key]; !ok && !s.journal.torn {
		return nil
	}
	record, err := encodeMetaRecord(ns, key, nil)
	if err != nil {
		return err
	}
	if err := s.appendRecord(recordMetaDelete, record); err != nil {
		return err
	}
	if s.meta[ns] != nil {
		delete(s.meta[ns], key)
	}
	return nil
}

func (s *Store) applyMetaPut(ns NamespaceID, key string, data []byte) {
	if s.meta[ns] == nil {
		s.meta[ns] = make(map[string][]byte)
	}
	s.meta[ns][key] = bytes.Clone(data)
}

func encodeMetaRecord(ns NamespaceID, key string, data []byte) ([]byte, error) {
	if len(key) > math.MaxUint16 || uint64(len(data)) > math.MaxUint32 {
		return nil, ErrInvalidArgument
	}
	record := make([]byte, 14+len(key)+len(data))
	binary.LittleEndian.PutUint64(record, uint64(ns))
	binary.LittleEndian.PutUint16(record[8:], uint16(len(key)))
	binary.LittleEndian.PutUint32(record[10:], uint32(len(data)))
	copy(record[14:], key)
	copy(record[14+len(key):], data)
	return record, nil
}

func decodeMetaRecord(record []byte) (NamespaceID, string, []byte, error) {
	if len(record) < 14 {
		return 0, "", nil, ErrCorrupt
	}
	keyLen := int(binary.LittleEndian.Uint16(record[8:]))
	dataLen := uint64(binary.LittleEndian.Uint32(record[10:]))
	if uint64(keyLen)+dataLen > uint64(len(record)-14) {
		return 0, "", nil, ErrCorrupt
	}
	end := 14 + keyLen + int(dataLen)
	key := string(record[14 : 14+keyLen])
	data := bytes.Clone(record[14+keyLen : end])
	return NamespaceID(binary.LittleEndian.Uint64(record)), key, data, nil
}
