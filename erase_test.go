// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/driver"
	"src.kyanite.computer/scree/internal/testdev"
	"src.kyanite.computer/scree/internal/testflash"
)

// onFlash reports whether the flash holds data anywhere.
func onFlash(t *testing.T, dev blkdev.BlockDevice, data []byte) bool {
	t.Helper()
	buf := make([]byte, dev.BlockSize())
	for block := range dev.BlockCount() {
		if err := dev.ReadAt(block, 0, buf); err != nil {
			t.Fatalf("ReadAt(%d) error = %v", block, err)
		}
		if bytes.Contains(buf, data) {
			return true
		}
	}
	return false
}

// secretsVolume returns a store that replaced one secret and deleted another,
// with a compaction in between, so that either region holds one of them.
func secretsVolume(t *testing.T) (*testflash.NOR, *Store, [][]byte) {
	t.Helper()
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "keys")
	replaced, deleted := []byte("replaced secret"), []byte("deleted secret")
	if err := store.PutMeta(ns, "admin", replaced); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.PutMeta(ns, "admin", []byte("current secret")); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.compact(1); err != nil {
		t.Fatalf("compact() error = %v", err)
	}
	if err := store.PutMeta(ns, "former", deleted); err != nil {
		t.Fatalf("PutMeta() error = %v", err)
	}
	if err := store.DeleteMeta(ns, "former"); err != nil {
		t.Fatalf("DeleteMeta() error = %v", err)
	}
	secrets := [][]byte{replaced, deleted}
	for _, secret := range secrets {
		if !onFlash(t, dev, secret) {
			t.Fatalf("%q is not on the flash before EraseDeleted()", secret)
		}
	}
	return flash, store, secrets
}

func TestEraseDeleted(t *testing.T) {
	_, store, secrets := secretsVolume(t)
	want := dump(t, store)
	if err := store.EraseDeleted(); err != nil {
		t.Fatalf("EraseDeleted() error = %v", err)
	}
	for _, secret := range secrets {
		if onFlash(t, store.dev, secret) {
			t.Fatalf("%q is still on the flash", secret)
		}
	}
	reopened := mountOK(t, store.dev)
	if got := dump(t, reopened); !got.sameContent(want) {
		t.Fatalf("content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
	if err := reopened.Verify(VerifyOptions{CheckData: true}); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
}

// TestEraseDeletedInterrupted fails each flash operation of EraseDeleted. It
// must report that, keep the content, and finish when called again.
func TestEraseDeletedInterrupted(t *testing.T) {
	for _, cut := range []testflash.PowerCut{{Keep: 100}, {Keep: 5, Transient: true}, {Ignored: true}} {
		for op := 1; ; op++ {
			flash, store, secrets := secretsVolume(t)
			want := dump(t, store)
			cut.Op = op
			flash.CutPower(cut)
			err := store.EraseDeleted()
			if !flash.Fired() {
				break
			}
			// An ignored erase of a block that was erased anyway goes unnoticed.
			if err == nil && (!cut.Ignored || onFlash(t, store.dev, secrets[0]) || onFlash(t, store.dev, secrets[1])) {
				t.Fatalf("cut %+v: EraseDeleted() error = nil", cut)
			}
			flash.PowerOn()
			store = mountOK(t, store.dev)
			if got := dump(t, store); !got.sameContent(want) {
				t.Fatalf("cut %+v: content differs\ngot:%s\nwant:%s", cut, got.describe(), want.describe())
			}
			if err := store.EraseDeleted(); err != nil {
				t.Fatalf("cut %+v: EraseDeleted() again error = %v", cut, err)
			}
			for _, secret := range secrets {
				if onFlash(t, store.dev, secret) {
					t.Fatalf("cut %+v: %q is still on the flash", cut, secret)
				}
			}
		}
	}
}

// TestEraseDeletedAfterFailedCommit lets a compaction report a failed commit
// although its master node is on the flash and names the other region, then
// cuts the power at each flash operation of EraseDeleted, which erases that
// region first.
func TestEraseDeletedAfterFailedCommit(t *testing.T) {
	for op := 1; ; op++ {
		flash, store, _ := secretsVolume(t)
		if err := store.EraseDeleted(); err != nil {
			t.Fatalf("EraseDeleted() error = %v", err)
		}
		want := dump(t, store)
		records, err := store.snapshot()
		if err != nil {
			t.Fatalf("snapshot() error = %v", err)
		}
		// The other region is blank, so the records come first, then the erase
		// and the program of the master node. That lacks its last, unused byte.
		flash.CutPower(testflash.PowerCut{Op: len(records) + 2, Keep: 255, Transient: true})
		if err := store.compact(0); err == nil {
			t.Fatal("compact() error = nil, want that of the commit")
		}
		if m, _, err := mountMaster(store.dev); err != nil || m.Region == store.master.Region {
			t.Fatalf("mountMaster() = %+v, %v, want the node of the failed commit", m, err)
		}
		flash.CutPower(testflash.PowerCut{Op: op})
		if err := store.EraseDeleted(); err == nil != !flash.Fired() {
			t.Fatalf("cut at %d: EraseDeleted() error = %v", op, err)
		}
		fired := flash.Fired()
		flash.PowerOn()
		if got := dump(t, mountOK(t, store.dev)); !got.sameContent(want) {
			t.Fatalf("cut at %d: content differs\ngot:%s\nwant:%s", op, got.describe(), want.describe())
		}
		if !fired {
			return
		}
	}
}

// faultThenCut runs ops until the fault makes one fail, then EraseDeleted with
// the power cut at its cutOp-th flash operation, and checks that the volume
// holds what the store acknowledged.
func faultThenCut(t *testing.T, ops []operation, fault testflash.PowerCut, cutOp int) (faulted, cut bool) {
	t.Helper()
	flash, dev := testdev.New(t)
	if err := Format(dev, FormatOptions{JournalBlocks: tinyJournalBlocks}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	want := newModel()
	flash.CutPower(fault)
	for _, o := range ops {
		call, apply := o.resolve(want)
		if call == nil {
			continue
		}
		err := call(store)
		if errors.Is(err, ErrNoSpace) {
			continue
		}
		if err != nil {
			break
		}
		apply(want)
	}
	faulted = flash.Fired()
	flash.CutPower(testflash.PowerCut{Op: cutOp, Keep: 100})
	if err := store.EraseDeleted(); err != nil && !flash.Fired() {
		t.Fatalf("fault %+v: EraseDeleted() error = %v", fault, err)
	}
	cut = flash.Fired()
	flash.PowerOn()
	if got := dump(t, mountOK(t, dev)); !got.sameContent(want) {
		t.Fatalf("fault %+v, then a cut at %d: content differs\ngot:%s\nwant:%s", fault, cutOp, got.describe(), want.describe())
	}
	return faulted, cut
}

// TestEraseDeletedFaultThenCut combines a fault at each flash operation of a
// scenario with a power cut at each one of the EraseDeleted that follows.
func TestEraseDeletedFaultThenCut(t *testing.T) {
	erase := operation{kind: opEraseDeleted}
	for name, ops := range map[string][]operation{
		"random 1": append(randomOps(1, 8), erase),
		"random 2": append(randomOps(2, 8), erase),
		"churn":    append(churnOps(18), erase),
	} {
		for _, fault := range []testflash.PowerCut{{Keep: 13, Transient: true}, {Keep: 255, Transient: true}, {Ignored: true}} {
			t.Run(fmt.Sprintf("%s/keep=%d,ignored=%t", name, fault.Keep, fault.Ignored), func(t *testing.T) {
				for faulted := true; faulted; {
					fault.Op++
					for op, cut := 1, true; cut; op++ {
						faulted, cut = faultThenCut(t, ops, fault, op)
					}
				}
			})
		}
	}
}

// TestEraseDeletedNotBlank fails an erase of a region that was blank. The next
// compaction must not take it for blank still.
func TestEraseDeletedNotBlank(t *testing.T) {
	for op := 1; op <= harnessJournalBlocks/2; op++ {
		flash, dev := testdev.New(t)
		if err := Format(dev, FormatOptions{JournalBlocks: harnessJournalBlocks}); err != nil {
			t.Fatalf("Format() error = %v", err)
		}
		store := mountOK(t, dev)
		if err := store.EraseDeleted(); err != nil || !store.spareBlank {
			t.Fatalf("EraseDeleted() error = %v, spareBlank = %t", err, store.spareBlank)
		}
		flash.CutPower(testflash.PowerCut{Op: op, Keep: 100, Transient: true})
		if err := store.EraseDeleted(); err == nil || store.spareBlank {
			t.Errorf("erase %d failed: EraseDeleted() error = %v, spareBlank = %t", op, err, store.spareBlank)
		}
	}
}

// slowDevice erases as slowly as to let others wait, and counts it.
type slowDevice struct {
	blkdev.BlockDevice
	erases atomic.Int64
	// onErase, if set, runs before each erase, with the store locked.
	onErase func(n int64)
}

func (d *slowDevice) EraseBlock(block int) error {
	n := d.erases.Add(1)
	if d.onErase != nil {
		d.onErase(n)
	}
	time.Sleep(3 * time.Millisecond)
	return d.BlockDevice.EraseBlock(block)
}

func slowVolume(t *testing.T) (*slowDevice, *Store, NamespaceID) {
	t.Helper()
	flash, err := testflash.NewNOR(driver.Geometry{TotalSize: 24 * 4096, EraseBlockSize: 4096, PageSize: 256, EraseValue: 0xff})
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	base, err := blkdev.NewNOR(flash)
	if err != nil {
		t.Fatalf("blkdev.NewNOR() error = %v", err)
	}
	dev := &slowDevice{BlockDevice: base}
	if err := Format(base, FormatOptions{JournalBlocks: 20}); err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	store := mountOK(t, dev)
	ns := createNamespace(t, store, "keys")
	for _, val := range []string{"replaced secret", "current secret"} {
		if err := store.PutMeta(ns, "admin", []byte(val)); err != nil {
			t.Fatalf("PutMeta() error = %v", err)
		}
	}
	return dev, store, ns
}

func checkErasedVolume(t *testing.T, dev *slowDevice, store *Store) {
	t.Helper()
	if onFlash(t, dev, []byte("replaced secret")) {
		t.Error("the replaced secret is still on the flash")
	}
	want := dump(t, store)
	if got := dump(t, mountOK(t, dev)); !got.sameContent(want) {
		t.Errorf("content differs\ngot:%s\nwant:%s", got.describe(), want.describe())
	}
}

// TestEraseDeletedInSteps writes and reads while EraseDeleted runs, and counts
// the erases before which a write got in. With the store locked for a region
// at a time there would be a handful.
func TestEraseDeletedInSteps(t *testing.T) {
	dev, store, ns := slowVolume(t)
	done := make(chan error, 1)
	go func() { done <- store.EraseDeleted() }()
	var written int64
	writes := 0
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("EraseDeleted() error = %v", err)
			}
			running = false
		default:
		}
		// One write per erase, or the writer fills the journal and compacts it.
		if n := dev.erases.Load(); n != written {
			written = n
			writes++
			if err := store.PutMeta(ns, "meanwhile", fmt.Append(nil, writes)); err != nil {
				t.Fatalf("PutMeta() error = %v", err)
			}
		} else if _, err := store.GetMeta(ns, "admin"); err != nil {
			t.Fatalf("GetMeta() error = %v", err)
		}
	}
	if total := dev.erases.Load(); writes < 8 || total < 22 {
		t.Errorf("%d writes got in between %d erases, want at least 8 and 22", writes, total)
	}
	checkErasedVolume(t, dev, store)
}

// TestEraseDeletedCompactedMeanwhile lets others compact between the steps of
// EraseDeleted, once at each of them and at every one.
func TestEraseDeletedCompactedMeanwhile(t *testing.T) {
	for at := range int64(25) {
		dev, store, _ := slowVolume(t)
		var others sync.WaitGroup
		var inCompact atomic.Bool
		dev.onErase = func(n int64) {
			if at > 0 && n != at || inCompact.Load() {
				return
			}
			others.Go(func() {
				store.mu.Lock()
				defer store.mu.Unlock()
				inCompact.Store(true)
				defer inCompact.Store(false)
				if err := store.compact(0); err != nil {
					t.Errorf("compact() error = %v", err)
				}
			})
		}
		if err := store.EraseDeleted(); err != nil {
			t.Fatalf("compaction at erase %d: EraseDeleted() error = %v", at, err)
		}
		others.Wait()
		dev.onErase = nil
		checkErasedVolume(t, dev, store)
		if t.Failed() {
			t.Fatalf("compaction at erase %d", at)
		}
	}
}

// TestEraseDeletedPanic panics in each erase, as a flash driver may. Whoever
// recovers must find a store that is not locked and can finish the erase.
func TestEraseDeletedPanic(t *testing.T) {
	for at := int64(1); at <= 22; at++ {
		dev, store, _ := slowVolume(t)
		dev.onErase = func(n int64) {
			if n == at {
				panic("flash driver")
			}
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("erase %d did not panic", at)
				}
			}()
			_ = store.EraseDeleted()
		}()
		if !store.eraseMu.TryLock() || !store.mu.TryLock() {
			t.Fatalf("the store is locked after a panic in erase %d", at)
		}
		store.mu.Unlock()
		store.eraseMu.Unlock()
		if err := store.EraseDeleted(); err != nil {
			t.Fatalf("EraseDeleted() after a panic in erase %d error = %v", at, err)
		}
		checkErasedVolume(t, dev, store)
	}
}
