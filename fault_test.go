// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"errors"
	"fmt"
	"testing"

	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

// faultMode is how a faultDevice fails an operation.
type faultMode int

const (
	panicBefore faultMode = iota
	panicAfter
	// readBackError does the operation, but the next read fails.
	readBackError
)

// faultDevice fails its op-th program or erase.
type faultDevice struct {
	blkdev.BlockDevice
	mode     faultMode
	op       int
	failRead bool
}

var errReadBack = errors.New("read back failed")

func (d *faultDevice) do(op func() error) error {
	d.op--
	if d.op != 0 {
		return op()
	}
	if d.mode == panicBefore {
		panic(errPanic)
	}
	err := op()
	if d.mode == panicAfter {
		panic(errPanic)
	}
	d.failRead = true
	return err
}

func (d *faultDevice) EraseBlock(block int) error {
	return d.do(func() error { return d.BlockDevice.EraseBlock(block) })
}

func (d *faultDevice) WriteAt(block, off int, src []byte) error {
	return d.do(func() error { return d.BlockDevice.WriteAt(block, off, src) })
}

func (d *faultDevice) ReadAt(block, off int, dst []byte) error {
	if d.failRead {
		d.failRead = false
		return errReadBack
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

// storeCall is a call on namespace "a", which has the ID 1, and what it does
// to the model if it returns no error.
type storeCall struct {
	name  string
	call  func(*Store) error
	apply func(*model)
}

// storeCalls has each kind of call that changes a store, with arguments that
// undo, repeat or replace what another of them does.
func storeCalls() []storeCall {
	const ns = NamespaceID(1)
	inSpace := func(change func(*modelSpace)) func(*model) {
		return func(m *model) {
			if sp := m.spaces["a"]; sp != nil {
				change(sp)
			}
		}
	}
	purge := func(_ uint64, err error) error { return err }
	calls := []storeCall{
		{"delete", func(s *Store) error { return s.DeleteNamespace(ns) }, func(m *model) { delete(m.spaces, "a") }},
		{"append", func(s *Store) error {
			_, err := s.Append(ns, &Entry{Subject: "s", Payload: []byte("new"), Timestamp: 1})
			return err
		}, inSpace(func(sp *modelSpace) {
			sp.last++
			sp.entries[sp.last] = modelEntry{subject: "s", payload: "new"}
		})},
		{"remove", func(s *Store) error { return s.RemoveEntry(ns, 2) }, inSpace(func(sp *modelSpace) { delete(sp.entries, 2) })},
		{"purge", func(s *Store) error { return purge(s.Purge(ns)) }, inSpace(func(sp *modelSpace) { clear(sp.entries) })},
		{"erase", (*Store).EraseDeleted, func(*model) {}},
	}
	for _, name := range []string{"a", "b"} {
		calls = append(calls, storeCall{"create " + name, func(s *Store) error { _, err := s.CreateNamespace(name); return err }, func(m *model) {
			if m.spaces[name] == nil {
				m.spaces[name] = &modelSpace{id: NamespaceID(m.nextID), entries: map[uint64]modelEntry{}, meta: map[string]string{}}
				m.nextID++
			}
		}})
	}
	for _, key := range []string{"key", "new key"} {
		calls = append(calls, storeCall{"delete " + key, func(s *Store) error { return s.DeleteMeta(ns, key) },
			inSpace(func(sp *modelSpace) { delete(sp.meta, key) })})
		for _, value := range []string{"old", "new"} {
			calls = append(calls, storeCall{"put " + key + "=" + value, func(s *Store) error { return s.PutMeta(ns, key, []byte(value)) },
				inSpace(func(sp *modelSpace) { sp.meta[key] = value })})
		}
	}
	for _, seq := range []uint64{1, 3, 4} { // there are entries up to 3
		calls = append(calls,
			storeCall{fmt.Sprintf("purge up to %d", seq), func(s *Store) error { return purge(s.PurgeUpTo(ns, seq)) },
				inSpace(func(sp *modelSpace) { removeUpTo(sp, seq) })},
			storeCall{fmt.Sprintf("set last %d", seq), func(s *Store) error { return purge(s.SetLastSequence(ns, seq)) },
				inSpace(func(sp *modelSpace) { setLast(sp, seq) })})
	}
	return calls
}

// faultVolume returns a store with one namespace. If full, the next record
// finds no space and compacts.
func faultVolume(t *testing.T, full bool) (*faultDevice, *Store) {
	t.Helper()
	_, base := testdev.New(t)
	if err := Format(base, FormatOptions{JournalBlocks: tinyJournalBlocks}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	dev := &faultDevice{BlockDevice: base}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "a")
	for range 3 {
		if _, err := store.Append(ns, &Entry{Subject: "s", Payload: []byte("old"), Timestamp: 1}); err != nil {
			t.Fatalf("Append() error = %v", err)
		}
	}
	for i := 0; i == 0 || full && store.journal.freeUnits() > 0; i++ {
		if err := store.journal.append(metaRecord(t, ns, "key", "old")); err != nil {
			t.Fatalf("append() error = %v", err)
		}
	}
	store.applyMetaPut(ns, "key", []byte("old"))
	return dev, store
}

func metaRecord(t *testing.T, ns NamespaceID, key, value string) journalEntry {
	t.Helper()
	data, err := encodeMetaRecord(ns, key, []byte(value))
	if err != nil {
		t.Fatalf("encodeMetaRecord() error = %v", err)
	}
	return journalEntry{Type: recordMetaPut, Data: data}
}

// TestFaultThenCall fails each flash operation of each call, with a panic that
// is recovered or a failed read back, and makes each call after it. A remount
// must show what that one acknowledged, with or without the call that failed.
func TestFaultThenCall(t *testing.T) {
	calls := storeCalls()
	for _, mode := range []faultMode{panicBefore, panicAfter, readBackError} {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode=%d,full=%t", mode, full), func(t *testing.T) {
				t.Parallel()
				for _, first := range calls {
					for _, second := range calls {
						for op, fired := 1, true; fired; op++ {
							fired = faultThenCall(t, mode, full, op, first, second)
						}
					}
				}
			})
		}
	}
}

var errPanic = errors.New("flash driver panicked")

// recovered returns the error of call, or errPanic if the device panicked in it. Any
// other panic goes on.
func recovered(call func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); !ok || !errors.Is(e, errPanic) {
				panic(r)
			}
			err = errPanic
		}
	}()
	return call()
}

func faultThenCall(t *testing.T, mode faultMode, full bool, op int, first, second storeCall) (fired bool) {
	t.Helper()
	dev, store := faultVolume(t, full)
	without := dump(t, store)
	without.nextID = 2
	with := without.clone()
	first.apply(with)

	dev.mode, dev.op = mode, op
	_ = recovered(func() error { return first.call(store) })
	if dev.op > 0 {
		return false
	}
	dev.failRead = false
	switch err := second.call(store); {
	case err == nil:
		second.apply(without)
		second.apply(with)
	case !errors.Is(err, ErrNotFound):
		t.Errorf("%q failed at operation %d, then %q: error = %v", first.name, op, second.name, err)
	}
	reopened := mountOK(t, dev)
	if got := dump(t, reopened); !got.sameContent(without) && !got.sameContent(with) {
		t.Errorf("%q failed at operation %d, then %q: content differs\ngot:%s\nwant:%s\nor:%s",
			first.name, op, second.name, got.describe(), without.describe(), with.describe())
	}
	if n := reopened.Stats().DamagedRecords; n != 0 {
		t.Errorf("%q failed at operation %d, then %q: %d damaged records", first.name, op, second.name, n)
	}
	return true
}

// TestCreateNamespaceAfterTornMount opens a namespace, as every boot does,
// after a write cut short by a power loss: that must not compact.
func TestCreateNamespaceAfterTornMount(t *testing.T) {
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "a")
	flash.CutPower(testflash.PowerCut{Op: 1, Keep: 13})
	if err := store.PutMeta(ns, "key", []byte("torn")); err == nil {
		t.Fatal("PutMeta() error = nil")
	}
	flash.PowerOn()
	store = mountOK(t, dev)
	if !store.Stats().TornRecord {
		t.Fatal("Mount() found no torn record")
	}
	before := flash.Ops()
	if got, err := store.CreateNamespace("a"); err != nil || got != ns || flash.Ops() != before {
		t.Errorf("CreateNamespace() = %d, %v after %d flash operations, want %d, nil after none", got, err, flash.Ops()-before, ns)
	}
}

// TestCreateNamespaceFull opens a namespace after a call that failed in a store
// with room for a compaction, but not for the reserve of a new record.
func TestCreateNamespaceFull(t *testing.T) {
	const units = 16
	for _, tt := range []struct {
		name string
		live int // records before the call that fails
		call func(*Store) error
	}{
		{"delete", units - 1, func(s *Store) error { return s.DeleteNamespace(3) }},
		{"last free unit", units - 1, func(s *Store) error { _, err := s.SetLastSequence(3, 1); return err }},
		{"nothing free", units, func(s *Store) error { return s.DeleteNamespace(3) }},
	} {
		for _, mode := range []faultMode{panicBefore, panicAfter, readBackError} {
			t.Run(fmt.Sprintf("%s/mode=%d", tt.name, mode), func(t *testing.T) {
				_, base := testdev.New(t)
				if err := Format(base, FormatOptions{JournalBlocks: tinyJournalBlocks}); err != nil {
					t.Fatalf("Format() error = %v", err)
				}
				dev := &faultDevice{BlockDevice: base, mode: mode}
				store := mountOK(t, dev)
				for i := range 13 {
					createNamespace(t, store, fmt.Sprint(i+1))
				}
				for ns := NamespaceID(4); store.liveRecords() < tt.live; ns++ {
					if _, err := store.SetLastSequence(ns, 1); err != nil {
						t.Fatalf("SetLastSequence() error = %v", err)
					}
				}
				want := dump(t, store)
				dev.op = 1
				if err := recovered(func() error { return tt.call(store) }); err == nil {
					t.Fatal("the call did not fail")
				}
				dev.op, dev.failRead = 0, false
				if id, err := store.CreateNamespace("3"); err != nil || id != 3 {
					t.Fatalf("CreateNamespace() = %d, %v, want 3, nil", id, err)
				}
				if got := dump(t, mountOK(t, dev)); !got.sameContent(want) {
					t.Errorf("content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
				}
			})
		}
	}
}
