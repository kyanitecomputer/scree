package scree

import (
	"errors"
	"math"
	"testing"

	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/driver"
	"src.kyanite.computer/scree/internal/testdev"
)

func TestMountReadOnly(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store, err := Mount(dev, MountOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	if !store.readOnly {
		t.Fatalf("Mount() readOnly = false, want true")
	}
}

func TestFormatMount(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{JournalBlocks: 2})
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	if store.super.JournalBlocks != 2 {
		t.Fatalf("Mount() journal blocks = %d, want 2", store.super.JournalBlocks)
	}
	stats := store.Stats()
	if stats.TotalBlocks != 16 || stats.FreeBlocks != 10 {
		t.Fatalf("Stats() = %+v, want TotalBlocks 16 FreeBlocks 10", stats)
	}
}

func TestMountFallsBackToBackupMaster(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	if err := dev.EraseBlock(2); err != nil {
		t.Fatalf("EraseBlock(2) error = %v", err)
	}
	if _, err := Mount(dev, MountOptions{}); err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
}

func TestMountSuperblockStates(t *testing.T) {
	tests := []struct {
		name    string
		damage  func(t *testing.T, dev blkdev.BlockDevice)
		dev     func(blkdev.BlockDevice) blkdev.BlockDevice
		wantErr error // nil means the volume mounts
	}{
		{name: "blank", damage: func(t *testing.T, dev blkdev.BlockDevice) { eraseBlocks(t, dev, 0, 1, 2, 3) }, wantErr: ErrNotFormatted},
		{name: "primary erased", damage: func(t *testing.T, dev blkdev.BlockDevice) { eraseBlocks(t, dev, 0) }},
		{name: "primary erased, backup torn", damage: func(t *testing.T, dev blkdev.BlockDevice) {
			eraseBlocks(t, dev, 0)
			tearBlock(t, dev, 1, 20)
		}, wantErr: ErrNotFormatted},
		{name: "primary erased, backup torn in the version", damage: func(t *testing.T, dev blkdev.BlockDevice) {
			eraseBlocks(t, dev, 0)
			tearBlock(t, dev, 1, superOffsetVersion+2)
		}, wantErr: ErrNotFormatted},
		{name: "primary torn, backup erased", damage: func(t *testing.T, dev blkdev.BlockDevice) {
			tearBlock(t, dev, 0, 20)
			eraseBlocks(t, dev, 1)
		}, wantErr: ErrCorrupt},
		{name: "both torn", damage: func(t *testing.T, dev blkdev.BlockDevice) {
			tearBlock(t, dev, 0, 20)
			tearBlock(t, dev, 1, 20)
		}, wantErr: ErrCorrupt},
		{name: "primary erased, backup unreadable", damage: func(t *testing.T, dev blkdev.BlockDevice) { eraseBlocks(t, dev, 0) },
			dev: func(dev blkdev.BlockDevice) blkdev.BlockDevice { return failingReadDevice{dev, map[int]bool{1: true}} }, wantErr: errTestIO},
		{name: "masters erased", damage: func(t *testing.T, dev blkdev.BlockDevice) { eraseBlocks(t, dev, 2, 3) }, wantErr: ErrCorrupt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := newFormattedDevice(t, FormatOptions{})
			tt.damage(t, dev)
			if tt.dev != nil {
				dev = tt.dev(dev)
			}
			_, err := Mount(dev, MountOptions{})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Mount() error = %v, want %v", err, tt.wantErr)
			}
			if errors.Is(tt.wantErr, ErrCorrupt) && errors.Is(err, ErrNotFormatted) {
				t.Fatalf("Mount() error = %v is also %v", err, ErrNotFormatted)
			}
		})
	}
}

func eraseBlocks(t *testing.T, dev blkdev.BlockDevice, blocks ...int) {
	t.Helper()
	for _, block := range blocks {
		if err := dev.EraseBlock(block); err != nil {
			t.Fatalf("EraseBlock(%d) error = %v", block, err)
		}
	}
}

// tearBlock leaves only the first n bytes of the unit at the start of a
// block, as a program that lost power does.
func tearBlock(t *testing.T, dev blkdev.BlockDevice, block, n int) {
	t.Helper()
	unit := make([]byte, unitSize(dev.WriteSize()))
	if err := dev.ReadAt(block, 0, unit); err != nil {
		t.Fatalf("ReadAt(%d) error = %v", block, err)
	}
	fillErased(unit[n:], dev.EraseValue())
	eraseBlocks(t, dev, block)
	if err := dev.WriteAt(block, 0, unit); err != nil {
		t.Fatalf("WriteAt(%d) error = %v", block, err)
	}
}

func TestAuthenticationIsRefused(t *testing.T) {
	if err := Format(newDevice(t), FormatOptions{EnableAuth: true}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Format(EnableAuth) error = %v, want %v", err, ErrUnsupportedFormat)
	}
	dev := newFormattedDevice(t, FormatOptions{})
	sb, err := readSuperblock(dev, 0)
	if err != nil {
		t.Fatalf("readSuperblock() error = %v", err)
	}
	sb.Flags |= superFlagAuth
	for block := range 2 {
		if err := writeSuperblock(dev, block, sb); err != nil {
			t.Fatalf("writeSuperblock(%d) error = %v", block, err)
		}
	}
	for _, opts := range []MountOptions{
		{AuthFailureMode: AuthStrict, AuthKey: []byte("key")},
		{AuthFailureMode: AuthReportOnly},
	} {
		if _, err := Mount(dev, opts); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("Mount(%+v) error = %v, want %v", opts, err, ErrUnsupportedFormat)
		}
	}
}

func TestNilDevice(t *testing.T) {
	if err := Format(nil, FormatOptions{}); !errors.Is(err, blkdev.ErrInvalidGeometry) {
		t.Fatalf("Format(nil) error = %v, want %v", err, blkdev.ErrInvalidGeometry)
	}
	if _, err := Mount(nil, MountOptions{}); !errors.Is(err, blkdev.ErrInvalidGeometry) {
		t.Fatalf("Mount(nil) error = %v, want %v", err, blkdev.ErrInvalidGeometry)
	}
}

func newDevice(t *testing.T) blkdev.BlockDevice {
	t.Helper()
	_, dev := testdev.New(t)
	return dev
}

func newFormattedDevice(t *testing.T, opts FormatOptions) blkdev.BlockDevice {
	t.Helper()
	dev := newDevice(t)
	if err := Format(dev, opts); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	return dev
}

func TestSmallWriteSize(t *testing.T) {
	for _, pageSize := range []int{1, 8, 32} {
		geometry := testdev.Geometry
		geometry.PageSize = pageSize
		_, dev := testdev.NewGeometry(t, geometry)
		if err := Format(dev, FormatOptions{}); err != nil {
			t.Fatalf("Format(page %d) error = %v", pageSize, err)
		}
		store, err := Mount(dev, MountOptions{})
		if err != nil {
			t.Fatalf("Mount(page %d) error = %v", pageSize, err)
		}
		id, err := store.CreateNamespace("a")
		if err != nil {
			t.Fatalf("CreateNamespace(page %d) error = %v", pageSize, err)
		}
		reopened, err := Mount(dev, MountOptions{})
		if err != nil {
			t.Fatalf("Mount(page %d) reopened error = %v", pageSize, err)
		}
		if got, ok, _ := reopened.LookupNamespace("a"); !ok || got != id {
			t.Fatalf("LookupNamespace(page %d) = %d, %v, want %d, true", pageSize, got, ok, id)
		}
	}
}

func TestBlockSmallerThanUnit(t *testing.T) {
	_, dev := testdev.NewGeometry(t, driver.Geometry{TotalSize: 16 * 32, EraseBlockSize: 32, PageSize: 32, EraseValue: 0xff})
	if err := Format(dev, FormatOptions{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Format() error = %v, want %v", err, ErrUnsupportedFormat)
	}
	if _, err := Mount(dev, MountOptions{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Mount() error = %v, want %v", err, ErrUnsupportedFormat)
	}
}

func TestFormatRejectsJournalLargerThanDevice(t *testing.T) {
	for _, blocks := range []int{-1, 1, 13, math.MaxInt} {
		if err := Format(newDevice(t), FormatOptions{JournalBlocks: blocks}); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("Format(JournalBlocks %d) error = %v, want %v", blocks, err, ErrUnsupportedFormat)
		}
	}
	if err := Format(newDevice(t), FormatOptions{JournalBlocks: 12}); err != nil {
		t.Fatalf("Format(JournalBlocks 12) error = %v", err)
	}
}

func TestMountRejectsJournalOutsideDevice(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	sb, err := readSuperblock(dev, 0)
	if err != nil {
		t.Fatalf("readSuperblock() error = %v", err)
	}
	sb.JournalBlocks = math.MaxUint32
	for block := range 2 {
		if err := writeSuperblock(dev, block, sb); err != nil {
			t.Fatalf("writeSuperblock(%d) error = %v", block, err)
		}
	}
	if _, err := Mount(dev, MountOptions{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Mount() error = %v, want %v", err, ErrCorrupt)
	}
}

var errTestIO = errors.New("test I/O error")

// failingReadDevice fails reads of the blocks in fail.
type failingReadDevice struct {
	blkdev.BlockDevice
	fail map[int]bool
}

func (d failingReadDevice) ReadAt(block int, off int, dst []byte) error {
	if d.fail[block] {
		return errTestIO
	}
	return d.BlockDevice.ReadAt(block, off, dst)
}

func TestMountReportsReadErrors(t *testing.T) {
	tests := []struct {
		name   string
		erased []int
		fail   []int
		wantOK bool
	}{
		{name: "primary superblock", fail: []int{0}, wantOK: true},
		{name: "both superblocks", fail: []int{0, 1}},
		{name: "primary superblock, backup erased", erased: []int{1}, fail: []int{0}},
		{name: "backup superblock, primary erased", erased: []int{0}, fail: []int{1}},
		{name: "primary master", fail: []int{masterBlockA}},
		{name: "backup master", fail: []int{masterBlockB}},
		{name: "backup master, primary erased", erased: []int{masterBlockA}, fail: []int{masterBlockB}},
		{name: "journal", fail: []int{journalStart}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := newFormattedDevice(t, FormatOptions{})
			eraseBlocks(t, dev, tt.erased...)
			fail := make(map[int]bool)
			for _, block := range tt.fail {
				fail[block] = true
			}
			_, err := Mount(failingReadDevice{dev, fail}, MountOptions{})
			if tt.wantOK {
				if err != nil {
					t.Fatalf("Mount() error = %v", err)
				}
				return
			}
			// Either of the others would let a caller give up on the volume.
			if !errors.Is(err, errTestIO) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrNotFormatted) {
				t.Fatalf("Mount() error = %v, want only %v", err, errTestIO)
			}
			mountOK(t, dev)
		})
	}
}

// TestReadErrorDoesNotRestoreOldState reads a volume whose master nodes name
// journals with different content while either of the nodes is unreadable.
func TestReadErrorDoesNotRestoreOldState(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{})
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "accounts")
	for _, key := range []string{"admin", "former"} {
		if err := store.PutMeta(ns, key, []byte("old password")); err != nil {
			t.Fatalf("PutMeta(%s) error = %v", key, err)
		}
	}
	if err := store.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}
	if err := store.PutMeta(ns, "admin", []byte("new password")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.DeleteMeta(ns, "former"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	want := dump(t, store)
	for block := range journalStart {
		got, err := Mount(failingReadDevice{dev, map[int]bool{block: true}}, MountOptions{})
		if err != nil {
			if !errors.Is(err, errTestIO) {
				t.Fatalf("Mount() with block %d unreadable error = %v, want %v", block, err, errTestIO)
			}
			continue
		}
		if state := dump(t, got); !state.sameContent(want) {
			t.Fatalf("Mount() with block %d unreadable gave old content\ngot:%s\nwant:%s", block, state.describe(), want.describe())
		}
	}
	if got := dump(t, mountOK(t, dev)); !got.sameContent(want) {
		t.Fatalf("content differs after the read errors\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
}

func createNamespace(t *testing.T, store *Store, name string) NamespaceID {
	t.Helper()
	ns, err := store.CreateNamespace(name)
	if err != nil {
		t.Fatalf("CreateNamespace(%q) error = %v", name, err)
	}
	return ns
}

// syncCountingDevice counts the syncs of its device.
type syncCountingDevice struct {
	blkdev.BlockDevice
	syncs *int
}

func (d syncCountingDevice) Sync() error {
	*d.syncs++
	return d.BlockDevice.Sync()
}

func TestClose(t *testing.T) {
	var syncs int
	dev := syncCountingDevice{newFormattedDevice(t, FormatOptions{}), &syncs}
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	ns := createNamespace(t, store, "test")
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if syncs != 1 {
		t.Fatalf("Close() synced %d times, want 1", syncs)
	}
	if err := store.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Close() again error = %v, want %v", err, ErrClosed)
	}
	if _, err := store.Append(ns, &Entry{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append() after Close error = %v, want %v", err, ErrClosed)
	}
	if _, _, err := store.LookupNamespace("test"); !errors.Is(err, ErrClosed) {
		t.Fatalf("LookupNamespace() after Close error = %v, want %v", err, ErrClosed)
	}
	if _, err := Mount(dev, MountOptions{}); err != nil {
		t.Fatalf("Mount() after Close error = %v", err)
	}
}
