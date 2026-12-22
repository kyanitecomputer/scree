// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scree

import (
	"bytes"
	"testing"

	"src.kyanite.computer/scree/blkdev"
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
