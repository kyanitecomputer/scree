// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

// model is the expected content of a store: what the operations that
// completed must have left in it.
type model struct {
	nextID uint64
	spaces map[string]*modelSpace
}

type modelSpace struct {
	id      NamespaceID
	entries map[uint64]modelEntry
	last    uint64
	meta    map[string]string
}

type modelEntry struct {
	subject, payload string
}

func newModel() *model {
	return &model{nextID: 1, spaces: make(map[string]*modelSpace)}
}

func (m *model) clone() *model {
	c := &model{nextID: m.nextID, spaces: make(map[string]*modelSpace, len(m.spaces))}
	for name, sp := range m.spaces {
		cp := *sp
		cp.entries = maps.Clone(sp.entries)
		cp.meta = maps.Clone(sp.meta)
		c.spaces[name] = &cp
	}
	return c
}

// sameContent reports whether two models hold the same namespaces, entries
// and metadata. It ignores nextID, which a store does not report.
func (m *model) sameContent(other *model) bool {
	return reflect.DeepEqual(m.spaces, other.spaces)
}

// liveSeqs returns the sequences of the live entries, ascending.
func (sp *modelSpace) liveSeqs() []uint64 {
	return slices.Sorted(maps.Keys(sp.entries))
}

type opKind uint8

const (
	opCreate opKind = iota
	opDelete
	opAppend
	opPutMeta
	opDeleteMeta
	opRemove
	opPurge
	opPurgeUpTo
	opSetLast
	opEraseDeleted
	numOpKinds
)

// harnessJournalBlocks is the journal size of the stores of the power cut
// tests: two regions of 32 units. A scenario with a tiny journal of two
// regions of 16 units compacts every dozen operations.
const (
	harnessJournalBlocks = 4
	tinyJournalBlocks    = 2
)

// operation is a store operation with its arguments reduced to bytes, so a
// fuzzer can generate it. What it does depends on the content of the model.
type operation struct {
	kind  opKind
	space uint8
	a, b  uint8
}

var spaceNames = [...]string{"a", "b", "c"}

// resolve returns the store call of o in the state m, and the change it
// makes to the model. It returns a nil call if o does nothing in that state.
func (o operation) resolve(m *model) (call func(*Store) error, apply func(*model)) {
	name := spaceNames[int(o.space)%len(spaceNames)]
	sp := m.spaces[name]
	if o.kind != opCreate && sp == nil {
		return nil, nil
	}
	switch o.kind % numOpKinds {
	case opCreate:
		if sp != nil {
			return nil, nil
		}
		return func(s *Store) error { _, err := s.CreateNamespace(name); return err },
			func(m *model) {
				m.spaces[name] = &modelSpace{id: NamespaceID(m.nextID), entries: map[uint64]modelEntry{}, meta: map[string]string{}}
				m.nextID++
			}
	case opDelete:
		return func(s *Store) error { return s.DeleteNamespace(sp.id) },
			func(m *model) { delete(m.spaces, name) }
	case opAppend:
		entry := modelEntry{subject: fmt.Sprintf("s%d", o.a%3), payload: strings.Repeat(string('a'+rune(o.a%26)), int(o.b%64))}
		return func(s *Store) error {
				_, err := s.Append(sp.id, &Entry{Subject: entry.subject, Payload: []byte(entry.payload), Timestamp: 1})
				return err
			},
			func(m *model) {
				sp := m.spaces[name]
				sp.last++
				sp.entries[sp.last] = entry
			}
	case opPutMeta:
		key, value := fmt.Sprintf("k%d", o.a%4), strings.Repeat(string('A'+rune(o.a%26)), int(o.b%100))
		return func(s *Store) error { return s.PutMeta(sp.id, key, []byte(value)) },
			func(m *model) { m.spaces[name].meta[key] = value }
	case opDeleteMeta:
		key := fmt.Sprintf("k%d", o.a%4)
		if _, ok := sp.meta[key]; !ok {
			return nil, nil
		}
		return func(s *Store) error { return s.DeleteMeta(sp.id, key) },
			func(m *model) { delete(m.spaces[name].meta, key) }
	case opRemove:
		seqs := sp.liveSeqs()
		if len(seqs) == 0 {
			return nil, nil
		}
		seq := seqs[int(o.a)%len(seqs)]
		return func(s *Store) error { return s.RemoveEntry(sp.id, seq) },
			func(m *model) { delete(m.spaces[name].entries, seq) }
	case opPurge:
		if len(sp.entries) == 0 {
			return nil, nil
		}
		return func(s *Store) error { _, err := s.Purge(sp.id); return err },
			func(m *model) { clear(m.spaces[name].entries) }
	case opPurgeUpTo:
		seqs := sp.liveSeqs()
		if len(seqs) == 0 {
			return nil, nil
		}
		upTo := seqs[int(o.a)%len(seqs)]
		return func(s *Store) error { _, err := s.PurgeUpTo(sp.id, upTo); return err },
			func(m *model) { removeUpTo(m.spaces[name], upTo) }
	case opEraseDeleted:
		return (*Store).EraseDeleted, func(*model) {}
	default:
		last := uint64(o.a) % (sp.last + 1)
		if last == sp.last {
			return nil, nil
		}
		return func(s *Store) error { _, err := s.SetLastSequence(sp.id, last); return err },
			func(m *model) { setLast(m.spaces[name], last) }
	}
}

func removeUpTo(sp *modelSpace, seq uint64) {
	for cur := range sp.entries {
		if cur <= seq {
			delete(sp.entries, cur)
		}
	}
}

func setLast(sp *modelSpace, seq uint64) {
	for cur := range sp.entries {
		if cur > seq {
			delete(sp.entries, cur)
		}
	}
	sp.last = seq
}

// dump reads the content of a store into a model.
func dump(t testing.TB, s *Store) *model {
	t.Helper()
	m := newModel()
	namespaces, err := s.ListNamespaces()
	if err != nil {
		t.Fatalf("ListNamespaces() error = %v", err)
	}
	for _, ns := range namespaces {
		sp := &modelSpace{id: ns.ID, entries: map[uint64]modelEntry{}, meta: map[string]string{}}
		m.spaces[ns.Name] = sp
		if last, err := s.LastSequence(ns.ID); err == nil {
			sp.last = last
		}
		if log := s.logs[ns.ID]; log != nil {
			for seq := range log.entries {
				e, err := s.LoadEntry(ns.ID, seq)
				if err != nil {
					t.Fatalf("LoadEntry(%d) error = %v", seq, err)
				}
				sp.entries[seq] = modelEntry{subject: e.Subject, payload: string(e.Payload)}
			}
		}
		keys, err := s.MetaKeys(ns.ID)
		if err != nil {
			t.Fatalf("MetaKeys() error = %v", err)
		}
		for _, key := range keys {
			value, err := s.GetMeta(ns.ID, key)
			if err != nil {
				t.Fatalf("GetMeta(%q) error = %v", key, err)
			}
			sp.meta[key] = string(value)
		}
	}
	return m
}

// describe renders a model for a failure message.
func (m *model) describe() string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(m.spaces)) {
		sp := m.spaces[name]
		fmt.Fprintf(&b, "\n  %s id=%d last=%d entries=%v meta=%v", name, sp.id, sp.last, sp.entries, sp.meta)
	}
	return b.String()
}

func mountOK(t testing.TB, dev blkdev.BlockDevice) *Store {
	t.Helper()
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	return store
}

// runCut runs ops on a new store whose flash fails as cut says. After a
// power loss it checks that the store mounts with the content of the
// completed operations, or with that of the operation in flight too. After a
// transient or ignored failure the store must go on as if the failed operation had not
// been called, and a remount shows the same. In both cases the store must
// keep working. It reports whether the failure happened.
func runCut(t testing.TB, journalBlocks int, ops []operation, cut testflash.PowerCut) (fired bool) {
	t.Helper()
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{JournalBlocks: journalBlocks}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	flash.CutPower(cut)

	want := newModel()
	var inFlight *model // the content if the operation cut by a power loss took effect
	failed := false
	for i, o := range ops {
		call, apply := o.resolve(want)
		if call == nil {
			continue
		}
		err := call(store)
		switch {
		case flash.PowerLost():
			inFlight = want.clone()
			apply(inFlight)
		case errors.Is(err, ErrNoSpace):
			// The store is full and refuses the operation, which changes nothing.
		case err != nil && (cut.Transient || cut.Ignored) && !failed:
			failed = true
		case err != nil:
			t.Fatalf("cut %+v: operation %d %+v error = %v", cut, i, o, err)
		default:
			apply(want)
		}
		if inFlight != nil {
			break
		}
	}
	if !flash.Fired() {
		return false
	}
	if failed {
		if got := dump(t, store); !got.sameContent(want) {
			t.Fatalf("cut %+v: content after a failed operation differs\ngot:%s\nwant:%s", cut, got.describe(), want.describe())
		}
	}

	flash.PowerOn()
	store = mountOK(t, dev)
	if n := store.Stats().DamagedRecords; n != 0 {
		t.Fatalf("cut %+v: Mount() found %d damaged records, want the cut told from damage", cut, n)
	}
	got := dump(t, store)
	switch {
	case got.sameContent(want):
	case inFlight != nil && got.sameContent(inFlight):
		want = inFlight
	default:
		t.Fatalf("cut %+v: remounted content is neither the completed nor the in-flight operations\ngot:%s\nwant:%s",
			cut, got.describe(), want.describe())
	}

	resume(t, store, want)
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	store = mountOK(t, dev)
	if stats := store.Stats(); stats.DamagedRecords != 0 {
		t.Fatalf("cut %+v: Mount() after resuming found %d damaged records", cut, stats.DamagedRecords)
	}
	got = dump(t, store)
	if !got.sameContent(want) {
		t.Fatalf("cut %+v: content after resuming and remounting differs\ngot:%s\nwant:%s", cut, got.describe(), want.describe())
	}
	return true
}

// resume runs more operations on a recovered store, which must accept them
// unless it is full, and updates want. It creates a namespace, whose ID
// shows that IDs of deleted namespaces are not reused.
func resume(t testing.TB, store *Store, want *model) {
	t.Helper()
	fresh := &modelSpace{id: NamespaceID(want.nextID), entries: map[uint64]modelEntry{}, meta: map[string]string{}}
	id, err := store.CreateNamespace("fresh")
	if errors.Is(err, ErrNoSpace) {
		return
	}
	if err != nil || id != fresh.id {
		t.Fatalf("CreateNamespace() = %d, %v after recovery, want %d", id, err, fresh.id)
	}
	want.spaces["fresh"] = fresh
	want.nextID++
	tail := []operation{
		{kind: opCreate, space: 2}, {kind: opAppend, space: 2, a: 1, b: 9}, {kind: opPutMeta, space: 2, a: 1, b: 5},
		{kind: opAppend, space: 0, a: 4, b: 30}, {kind: opAppend, space: 1, a: 5, b: 7},
	}
	for _, o := range tail {
		call, apply := o.resolve(want)
		if call == nil {
			continue
		}
		err := call(store)
		if errors.Is(err, ErrNoSpace) {
			continue
		}
		if err != nil {
			t.Fatalf("operation %+v after recovery error = %v", o, err)
		}
		apply(want)
	}
}

// randomKinds weights the operations of randomOps towards the common ones.
var randomKinds = []opKind{
	opAppend, opAppend, opAppend, opAppend, opAppend, opPutMeta, opPutMeta, opPutMeta, opRemove, opRemove,
	opCreate, opCreate, opDeleteMeta, opPurge, opPurgeUpTo, opSetLast, opDelete,
}

// randomOps returns n operations drawn from seed, after one that creates
// each namespace.
func randomOps(seed uint64, n int) []operation {
	rng := rand.New(rand.NewPCG(seed, seed))
	ops := make([]operation, 0, n+len(spaceNames))
	for i := range spaceNames {
		ops = append(ops, operation{kind: opCreate, space: uint8(i)})
	}
	for range n {
		kind := randomKinds[rng.IntN(len(randomKinds))]
		ops = append(ops, operation{kind: kind, space: uint8(rng.IntN(len(spaceNames))), a: uint8(rng.IntN(256)), b: uint8(rng.IntN(256))})
	}
	return ops
}

// churnOps returns n operations that replace metadata and append and remove
// entries, so that the journal fills up with records the live state no
// longer needs.
func churnOps(n int) []operation {
	ops := []operation{{kind: opCreate, space: 0}, {kind: opCreate, space: 1}}
	for i := range n {
		a, b := uint8(i), uint8(i)
		switch i % 3 {
		case 0:
			ops = append(ops, operation{kind: opPutMeta, space: uint8(i / 3 % 2), a: a, b: b})
		case 1:
			ops = append(ops, operation{kind: opAppend, space: 0, a: a, b: b})
		case 2:
			ops = append(ops, operation{kind: opRemove, space: 0})
		}
	}
	return ops
}

// cutVariants are the points inside an operation at which a test cuts power,
// with and without a half programmed byte after them, with a failure that
// leaves the power on, and with one that the flash does not report. They reach into the 12 byte record header, past it,
// and the end of programs and of erases.
var cutVariants = []testflash.PowerCut{
	{Keep: 0}, {Keep: 1}, {Keep: 12}, {Keep: 13}, {Keep: 100}, {Keep: 255}, {Keep: 2048}, {Keep: 4095},
	{Keep: 0, Torn: true}, {Keep: 11, Torn: true}, {Keep: 12, Torn: true}, {Keep: 200, Torn: true}, {Keep: 4000, Torn: true},
	{Keep: 0, Transient: true}, {Keep: 13, Transient: true}, {Keep: 255, Transient: true},
	{Keep: 4095, Transient: true}, {Keep: 100, Torn: true, Transient: true},
	{Ignored: true},
}

// countCompactions runs ops on a store without failures and returns how often
// it compacted its journal.
func countCompactions(t *testing.T, journalBlocks int, ops []operation) uint64 {
	t.Helper()
	_, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{JournalBlocks: journalBlocks}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	want := newModel()
	for _, o := range ops {
		call, apply := o.resolve(want)
		if call == nil {
			continue
		}
		if err := call(store); err == nil {
			apply(want)
		} else if !errors.Is(err, ErrNoSpace) {
			t.Fatalf("operation %+v error = %v", o, err)
		}
	}
	return store.master.Sequence
}

func TestPowerCut(t *testing.T) {
	scenarios := []struct {
		name          string
		journalBlocks int
		ops           []operation
		compactions   uint64
	}{
		{name: "script", journalBlocks: harnessJournalBlocks, ops: []operation{
			{kind: opCreate, space: 0}, {kind: opCreate, space: 1},
			{kind: opAppend, space: 0, a: 1, b: 20}, {kind: opAppend, space: 0, a: 2, b: 40},
			{kind: opPutMeta, space: 1, a: 1, b: 50}, {kind: opAppend, space: 1, a: 3, b: 10},
			{kind: opRemove, space: 0, a: 0}, {kind: opPutMeta, space: 1, a: 1, b: 60},
			{kind: opPurgeUpTo, space: 0, a: 0}, {kind: opEraseDeleted, space: 0}, {kind: opSetLast, space: 1, a: 0},
			{kind: opDeleteMeta, space: 1, a: 1}, {kind: opDelete, space: 0},
		}},
		{name: "random 1", journalBlocks: harnessJournalBlocks, ops: randomOps(1, 40)},
		{name: "random 2", journalBlocks: harnessJournalBlocks, ops: randomOps(2, 40)},
		{name: "random 3", journalBlocks: harnessJournalBlocks, ops: randomOps(3, 120)},
		{name: "churn", journalBlocks: tinyJournalBlocks, ops: churnOps(36), compactions: 2},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			if got := countCompactions(t, sc.journalBlocks, sc.ops); got < sc.compactions {
				t.Fatalf("scenario compacts %d times, want at least %d", got, sc.compactions)
			}
			for op := 1; ; op++ {
				fired := false
				for _, v := range cutVariants {
					v.Op = op
					fired = runCut(t, sc.journalBlocks, sc.ops, v)
				}
				if !fired {
					t.Logf("cut at each of %d flash operations", op-1)
					return
				}
			}
		})
	}
}

// formatCut formats a device, which holds a volume if populated, and loses
// power as cut says. Afterwards the device must hold the old volume intact,
// a new empty one, or no volume, which Mount reports as ErrNotFormatted and
// never as corruption. It reports whether the power was cut.
func formatCut(t *testing.T, populated bool, cut testflash.PowerCut) (fired bool) {
	t.Helper()
	flash, dev := testdev.New(t)
	old := newModel()
	if populated {
		if err := Format(dev, FormatOptions{}); err != nil {
			t.Fatalf("Format() error = %v", err)
		}
		store := mountOK(t, dev)
		for _, o := range randomOps(7, 10) {
			if call, apply := o.resolve(old); call != nil {
				if err := call(store); err != nil {
					t.Fatalf("operation %+v error = %v", o, err)
				}
				apply(old)
			}
		}
	}
	flash.CutPower(cut)
	err := Format(dev, FormatOptions{})
	if !flash.Fired() {
		return false
	}
	if err == nil {
		t.Fatalf("cut %+v: Format() error = nil", cut)
	}
	flash.PowerOn()

	store, err := Mount(dev, MountOptions{})
	switch {
	case err == nil:
		if got := dump(t, store); !got.sameContent(old) && !got.sameContent(newModel()) {
			t.Fatalf("cut %+v: mounted content is neither the old nor an empty volume\ngot:%s", cut, got.describe())
		}
		return true
	case !errors.Is(err, ErrNotFormatted):
		t.Fatalf("cut %+v: Mount() error = %v, want nil or %v", cut, err, ErrNotFormatted)
	}
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("cut %+v: Format() again error = %v", cut, err)
	}
	if got := dump(t, mountOK(t, dev)); !got.sameContent(newModel()) {
		t.Fatalf("cut %+v: a formatted volume is not empty\ngot:%s", cut, got.describe())
	}
	return true
}

func TestFormatPowerCut(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(fmt.Sprintf("populated=%v", populated), func(t *testing.T) {
			for op := 1; ; op++ {
				fired := false
				for _, v := range cutVariants {
					if v.Ignored {
						continue // see TestFormatReportsIgnoredPrograms
					}
					v.Op = op
					fired = formatCut(t, populated, v)
				}
				if !fired {
					return
				}
			}
		})
	}
}

func TestFormatReportsIgnoredPrograms(t *testing.T) {
	// After the erases of the superblocks and the journal come the erase and
	// the program of each master node, and the programs of the superblocks.
	for _, op := range []int{8, 10, 11, 12} {
		flash, dev := testdev.New(t)
		flash.CutPower(testflash.PowerCut{Op: op, Ignored: true})
		if err := Format(dev, FormatOptions{}); !errors.Is(err, errNotWritten) {
			t.Fatalf("Format() with operation %d ignored error = %v, want %v", op, err, errNotWritten)
		}
	}
}

func FuzzPowerCut(f *testing.F) {
	f.Add([]byte{3, 0, 12, 1, 0, 0, 0, 0, 0, 2, 5, 9, 0, 2, 6, 7, 0})
	f.Add([]byte{40, 0, 0, 0, 0, 0, 0, 0, 0, 2, 1, 5, 5, 2, 1, 5, 5})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 4 {
			return
		}
		cut := testflash.PowerCut{Op: 1 + int(data[0])%600, Keep: int(data[1]) | int(data[2])<<8, Torn: data[3]&1 != 0, Transient: data[3]&2 != 0, Ignored: data[3]&8 != 0}
		var ops []operation
		for rest := data[4:]; len(rest) >= 4 && len(ops) < 300; rest = rest[4:] {
			ops = append(ops, operation{kind: opKind(rest[0]) % numOpKinds, space: rest[1], a: rest[2], b: rest[3]})
		}
		journalBlocks := harnessJournalBlocks
		if data[3]&4 != 0 {
			journalBlocks = tinyJournalBlocks
		}
		runCut(t, journalBlocks, ops, cut)
	})
}
