package scree

import (
	"fmt"
	"sync"
	"testing"
)

func TestConcurrentUse(t *testing.T) {
	dev := newFormattedDevice(t, FormatOptions{JournalBlocks: 12})
	store, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() error = %v", err)
	}
	ns := createNamespace(t, store, "test")
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range 15 {
				if _, err := store.Append(ns, &Entry{Subject: fmt.Sprint(w)}); err != nil {
					t.Errorf("Append() error = %v", err)
					return
				}
				if err := store.PutMeta(ns, fmt.Sprint(w), []byte{byte(i)}); err != nil {
					t.Errorf("PutMeta() error = %v", err)
					return
				}
			}
		})
		wg.Go(func() {
			for range 20 {
				_, _ = store.FirstSequence(ns)
				_, _ = store.LoadEntryBySubject(ns, fmt.Sprint(w), 1)
				_, _ = store.MetaKeys(ns)
				_, _ = store.ListNamespaces()
			}
		})
	}
	wg.Wait()
	if last, err := store.LastSequence(ns); err != nil || last != 60 {
		t.Fatalf("LastSequence() = %d, %v, want 60, nil", last, err)
	}
	reopened, err := Mount(dev, MountOptions{})
	if err != nil {
		t.Fatalf("Mount() reopened error = %v", err)
	}
	if last, err := reopened.LastSequence(ns); err != nil || last != 60 {
		t.Fatalf("LastSequence() after remount = %d, %v, want 60, nil", last, err)
	}
}
