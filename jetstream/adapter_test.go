package jetstream

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats-server/v2/server/gsl"
	"github.com/nats-io/nats.go"

	"src.kyanite.computer/scree"
	"src.kyanite.computer/scree/blkdev"
	"src.kyanite.computer/scree/internal/testdev"
)

func TestStreamStoreStoreLoad(t *testing.T) {
	store := newTestStreamStore(t)
	seq, ts, err := store.StoreMsg("foo", []byte("h"), []byte("hello"), 0)
	if err != nil {
		t.Fatalf("StoreMsg() error = %v", err)
	}
	if seq != 1 || ts == 0 {
		t.Fatalf("StoreMsg() = %d, %d, want seq 1 and timestamp", seq, ts)
	}

	msg, err := store.LoadMsg(seq, nil)
	if err != nil {
		t.Fatalf("LoadMsg() error = %v", err)
	}
	if msg.Subject() != "foo" || string(msg.Header()) != "h" || string(msg.Message()) != "hello" || msg.Sequence() != 1 {
		t.Fatalf("LoadMsg() = subject %q header %q message %q seq %d", msg.Subject(), msg.Header(), msg.Message(), msg.Sequence())
	}
}

func TestStreamStoreStateAfterRemove(t *testing.T) {
	store := newTestStreamStore(t)
	if _, _, err := store.StoreMsg("foo", nil, []byte("one"), 0); err != nil {
		t.Fatalf("StoreMsg(one) error = %v", err)
	}
	if _, _, err := store.StoreMsg("foo", nil, []byte("two"), 0); err != nil {
		t.Fatalf("StoreMsg(two) error = %v", err)
	}
	if ok, err := store.RemoveMsg(1); err != nil || !ok {
		t.Fatalf("RemoveMsg() = %v, %v, want true, nil", ok, err)
	}
	state := store.State()
	if state.Msgs != 1 || state.FirstSeq != 2 || state.LastSeq != 2 {
		t.Fatalf("State() = %+v, want one live message at seq 2", state)
	}
}

func TestStreamStoreConcurrentUse(t *testing.T) {
	store := newTestStreamStore(t)
	cs, err := store.ConsumerStore("c", time.Now(), &server.ConsumerConfig{})
	if err != nil {
		t.Fatalf("ConsumerStore() error = %v", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 10 {
				if _, _, err := store.StoreMsg("foo", nil, []byte("x"), 0); err != nil {
					t.Errorf("StoreMsg() error = %v", err)
					return
				}
				_ = cs.UpdateDelivered(uint64(i), uint64(i), 1, 0)
				_, _ = cs.State()
			}
		})
		wg.Go(func() {
			for range 10 {
				store.RegisterStorageUpdates(func(int64, int64, uint64, string) {})
				store.State()
			}
		})
	}
	wg.Wait()
	if state := store.State(); state.Msgs != 40 {
		t.Fatalf("State().Msgs = %d, want 40", state.Msgs)
	}
}

func newTestStreamStore(t *testing.T) *streamStore {
	t.Helper()
	dev := newTestDevice(t)
	if err := scree.Format(dev, scree.FormatOptions{JournalBlocks: 12}); err != nil {
		t.Fatalf("scree.Format() error = %v", err)
	}
	store, err := scree.Mount(dev, scree.MountOptions{})
	if err != nil {
		t.Fatalf("scree.Mount() error = %v", err)
	}
	ns, err := store.CreateNamespace("test")
	if err != nil {
		t.Fatalf("CreateNamespace() error = %v", err)
	}
	return &streamStore{storage: server.StorageType(1000), store: store, ns: ns}
}

func newTestDevice(t *testing.T) blkdev.BlockDevice {
	t.Helper()
	_, dev := testdev.New(t)
	return dev
}

func TestStreamStoreDelete(t *testing.T) {
	dev := newTestDevice(t)
	if err := scree.Format(dev, scree.FormatOptions{}); err != nil {
		t.Fatalf("scree.Format() error = %v", err)
	}
	store, err := scree.Mount(dev, scree.MountOptions{})
	if err != nil {
		t.Fatalf("scree.Mount() error = %v", err)
	}
	ns, err := streamNamespace(store, &server.StreamConfig{Name: "TEST"})
	if err != nil {
		t.Fatalf("streamNamespace() error = %v", err)
	}
	ss := &streamStore{storage: server.StorageType(1000), store: store, ns: ns}
	if _, _, err := ss.StoreMsg("foo", nil, []byte("x"), 0); err != nil {
		t.Fatalf("StoreMsg() error = %v", err)
	}
	if err := ss.Delete(true); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := ss.Stop(); err != nil {
		t.Fatalf("Stop() after Delete error = %v", err)
	}
	reopened, err := scree.Mount(dev, scree.MountOptions{})
	if err != nil {
		t.Fatalf("scree.Mount() reopened error = %v", err)
	}
	if _, ok, _ := reopened.LookupNamespace("TEST"); ok {
		t.Fatal("namespace TEST still exists after Delete")
	}
}

func TestStreamStoreRawAndSkip(t *testing.T) {
	store := newTestStreamStore(t)
	if err := store.StoreRawMsg("foo", nil, []byte("one"), 2, 1, 0, false); !errors.Is(err, server.ErrSequenceMismatch) {
		t.Fatalf("StoreRawMsg(2) error = %v, want %v", err, server.ErrSequenceMismatch)
	}
	if state := store.State(); state.LastSeq != 0 {
		t.Fatalf("StoreRawMsg(2) stored a message: %+v", state)
	}
	if err := store.StoreRawMsg("foo", nil, []byte("one"), 1, 1, 0, false); err != nil {
		t.Fatalf("StoreRawMsg(1) error = %v", err)
	}
	if seq, err := store.SkipMsg(2); err != nil || seq != 2 {
		t.Fatalf("SkipMsg(2) = %d, %v, want 2, nil", seq, err)
	}
	if _, err := store.SkipMsg(5); !errors.Is(err, server.ErrSequenceMismatch) {
		t.Fatalf("SkipMsg(5) error = %v, want %v", err, server.ErrSequenceMismatch)
	}
	if err := store.SkipMsgs(3, 3); err != nil {
		t.Fatalf("SkipMsgs(3, 3) error = %v", err)
	}
	if seq, err := store.SkipMsg(0); err != nil || seq != 6 {
		t.Fatalf("SkipMsg(0) = %d, %v, want 6, nil", seq, err)
	}
	seq, _, err := store.StoreMsg("foo", nil, []byte("two"), 0)
	if err != nil || seq != 7 {
		t.Fatalf("StoreMsg() = %d, %v, want 7, nil", seq, err)
	}
	if state := store.State(); state.Msgs != 2 || state.FirstSeq != 1 || state.LastSeq != 7 {
		t.Fatalf("State() = %+v, want 2 messages from 1 to 7", state)
	}
}

// storeTestMsgs stores a message on each subject, in order.
func storeTestMsgs(t *testing.T, store *streamStore, subjects ...string) {
	t.Helper()
	for _, subject := range subjects {
		if _, _, err := store.StoreMsg(subject, nil, []byte("x"), 0); err != nil {
			t.Fatalf("StoreMsg(%q) error = %v", subject, err)
		}
	}
}

func TestStreamStorePurgeCompactTruncate(t *testing.T) {
	store := newTestStreamStore(t)
	var msgs, bytes int64
	store.RegisterStorageUpdates(func(m, b int64, _ uint64, _ string) { msgs += m; bytes += b })
	storeTestMsgs(t, store, "a", "b", "a", "b", "a")

	if n, err := store.Compact(3); err != nil || n != 2 {
		t.Fatalf("Compact(3) = %d, %v, want 2, nil", n, err)
	}
	if err := store.Truncate(4); err != nil {
		t.Fatalf("Truncate(4) error = %v", err)
	}
	if state := store.State(); state.Msgs != 2 || state.FirstSeq != 3 || state.LastSeq != 4 {
		t.Fatalf("State() after Compact(3) and Truncate(4) = %+v, want 3 to 4", state)
	}
	if msgs != 2 || bytes != 2 {
		t.Fatalf("updates = %d messages, %d bytes, want 2, 2", msgs, bytes)
	}
	if n, err := store.Purge(); err != nil || n != 2 {
		t.Fatalf("Purge() = %d, %v, want 2, nil", n, err)
	}
	if n, err := store.Compact(10); err != nil || n != 0 {
		t.Fatalf("Compact(10) = %d, %v, want 0, nil", n, err)
	}
	if seq, _, err := store.StoreMsg("a", nil, nil, 0); err != nil || seq != 10 {
		t.Fatalf("StoreMsg() after Compact(10) = %d, %v, want 10, nil", seq, err)
	}
	if msgs != 1 {
		t.Fatalf("updates = %d messages, want 1", msgs)
	}
}

func TestStreamStorePurgeEx(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a.1", "b", "a.2", "a.1", "b", "a.3")

	if n, err := store.PurgeEx("a.*", 0, 1); err != nil || n != 3 {
		t.Fatalf("PurgeEx(a.*, keep 1) = %d, %v, want 3, nil", n, err)
	}
	if n, err := store.PurgeEx("b", 5, 0); err != nil || n != 1 {
		t.Fatalf("PurgeEx(b, below 5) = %d, %v, want 1, nil", n, err)
	}
	var seqs []uint64
	for entry := range store.entries(0, math.MaxUint64) {
		seqs = append(seqs, entry.Sequence)
	}
	if !slices.Equal(seqs, []uint64{5, 6}) {
		t.Fatalf("sequences after PurgeEx = %v, want [5 6]", seqs)
	}
}

func TestStreamStoreLoadByFilter(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a.1", "b", "a.2", "c")

	sm, seq, err := store.LoadNextMsg("a.*", true, 2, nil)
	if err != nil || seq != 3 || sm.Subject() != "a.2" {
		t.Fatalf("LoadNextMsg(a.*, 2) = %q, %d, %v, want a.2, 3, nil", sm.Subject(), seq, err)
	}
	if _, seq, err := store.LoadNextMsg("a.*", true, 4, nil); !errors.Is(err, server.ErrStoreEOF) || seq != 4 {
		t.Fatalf("LoadNextMsg(a.*, 4) = %d, %v, want 4, %v", seq, err, server.ErrStoreEOF)
	}
	sm, seq, err = store.LoadPrevMsg("a.*", true, 2, nil)
	if err != nil || seq != 1 || sm.Subject() != "a.1" {
		t.Fatalf("LoadPrevMsg(a.*, 2) = %q, %d, %v, want a.1, 1, nil", sm.Subject(), seq, err)
	}
	if sm, err := store.LoadLastMsg("a.>", nil); err != nil || sm.Sequence() != 3 {
		t.Fatalf("LoadLastMsg(a.>) = %v, %v, want sequence 3", sm, err)
	}

	sl := gsl.NewSimpleSublist()
	if err := sl.Insert("c", struct{}{}); err != nil {
		t.Fatalf("Insert() error = %v", err)
	}
	if err := sl.Insert("b", struct{}{}); err != nil {
		t.Fatalf("Insert() error = %v", err)
	}
	if _, seq, err := store.LoadNextMsgMulti(sl, 3, nil); err != nil || seq != 4 {
		t.Fatalf("LoadNextMsgMulti(3) = %d, %v, want 4, nil", seq, err)
	}
	if _, seq, err := store.LoadPrevMsgMulti(sl, 3, nil); err != nil || seq != 2 {
		t.Fatalf("LoadPrevMsgMulti(3) = %d, %v, want 2, nil", seq, err)
	}
}

func TestStreamStoreSubjectState(t *testing.T) {
	store := newTestStreamStore(t)
	if seqs, err := store.AllLastSeqs(); err != nil || seqs != nil {
		t.Fatalf("AllLastSeqs() of an empty stream = %v, %v, want nil, nil", seqs, err)
	}
	storeTestMsgs(t, store, "a.1", "b", "a.2", "a.1", "b")

	if seqs, err := store.AllLastSeqs(); err != nil || !slices.Equal(seqs, []uint64{3, 4, 5}) {
		t.Fatalf("AllLastSeqs() = %v, %v, want [3 4 5], nil", seqs, err)
	}
	if seqs, err := store.MultiLastSeqs([]string{"a.*"}, 3, 0); err != nil || !slices.Equal(seqs, []uint64{1, 3}) {
		t.Fatalf("MultiLastSeqs(a.*, 3) = %v, %v, want [1 3], nil", seqs, err)
	}
	if _, err := store.MultiLastSeqs([]string{">"}, 0, 2); !errors.Is(err, server.ErrTooManyResults) {
		t.Fatalf("MultiLastSeqs(>, max 2) error = %v, want %v", err, server.ErrTooManyResults)
	}
	state, err := store.FilteredState(2, "a.*")
	if err != nil || state.Msgs != 2 || state.First != 3 || state.Last != 4 {
		t.Fatalf("FilteredState(2, a.*) = %+v, %v, want 2 messages from 3 to 4", state, err)
	}
	if totals := store.SubjectsTotals("a.*"); len(totals) != 2 || totals["a.1"] != 2 || totals["a.2"] != 1 {
		t.Fatalf("SubjectsTotals(a.*) = %v, want a.1: 2, a.2: 1", totals)
	}
	if states := store.SubjectsState(">"); len(states) != 3 || states["b"].First != 2 || states["b"].Last != 5 {
		t.Fatalf("SubjectsState(>) = %v, want b from 2 to 5", states)
	}
	if total, last, err := store.NumPending(2, "a.*", false); err != nil || total != 2 || last != 5 {
		t.Fatalf("NumPending(2, a.*) = %d, %d, %v, want 2, 5, nil", total, last, err)
	}
	if total, _, err := store.NumPending(1, ">", true); err != nil || total != 3 {
		t.Fatalf("NumPending(1, >, last per subject) = %d, %v, want 3, nil", total, err)
	}
}

func TestStreamStoreGetSeqFromTime(t *testing.T) {
	store := newTestStreamStore(t)
	for i, ts := range []int64{10, 20, 30} {
		if err := store.StoreRawMsg("a", nil, nil, uint64(i+1), ts, 0, false); err != nil {
			t.Fatalf("StoreRawMsg() error = %v", err)
		}
	}
	for ts, want := range map[int64]uint64{5: 1, 20: 2, 25: 3, 31: 4} {
		if got := store.GetSeqFromTime(time.Unix(0, ts)); got != want {
			t.Fatalf("GetSeqFromTime(%d) = %d, want %d", ts, got, want)
		}
	}
}

func TestStreamStoreFastStateResets(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a", "b", "a", "c")
	if _, err := store.RemoveMsg(2); err != nil {
		t.Fatalf("RemoveMsg(2) error = %v", err)
	}
	if _, err := store.RemoveMsg(4); err != nil {
		t.Fatalf("RemoveMsg(4) error = %v", err)
	}
	st := server.StreamState{Msgs: 100, Bytes: 100, FirstTime: time.Unix(1, 0), NumDeleted: 7}
	store.FastState(&st)
	if st.Msgs != 2 || st.Bytes != 2 || st.FirstSeq != 1 || st.LastSeq != 4 || st.NumDeleted != 2 || st.NumSubjects != 1 {
		t.Fatalf("FastState() = %+v, want 2 messages of 1 subject from 1 to 4, 2 deleted", st)
	}
	if state := store.State(); !slices.Equal(state.Deleted, []uint64{2, 4}) {
		t.Fatalf("State().Deleted = %v, want [2 4]", state.Deleted)
	}
	if _, err := store.Purge(); err != nil {
		t.Fatalf("Purge() error = %v", err)
	}
	store.FastState(&st)
	if st.Msgs != 0 || st.Bytes != 0 || st.FirstSeq != 5 || st.LastSeq != 4 || !st.FirstTime.IsZero() {
		t.Fatalf("FastState() after Purge = %+v, want empty from 5", st)
	}
}

func TestConsumerStateIsCopied(t *testing.T) {
	store := newTestStreamStore(t)
	cs, err := store.ConsumerStore("c", time.Now(), &server.ConsumerConfig{})
	if err != nil {
		t.Fatalf("ConsumerStore() error = %v", err)
	}
	in := &server.ConsumerState{
		Pending:     map[uint64]*server.Pending{1: {Sequence: 1, Timestamp: 1}},
		Redelivered: map[uint64]uint64{1: 2},
	}
	if err := cs.ForceUpdate(in); err != nil {
		t.Fatalf("ForceUpdate() error = %v", err)
	}
	in.Pending[1].Timestamp = 99
	in.Redelivered[1] = 99
	out, err := cs.State()
	if err != nil {
		t.Fatalf("State() error = %v", err)
	}
	if out.Pending[1].Timestamp != 1 || out.Redelivered[1] != 2 {
		t.Fatalf("State() = %+v, changed with the caller's state", out)
	}
	out.Pending[2] = &server.Pending{}
	if again, _ := cs.State(); len(again.Pending) != 1 {
		t.Fatalf("State() has %d pending, changed with a returned state", len(again.Pending))
	}
}

func TestStreamStoreSnapshotFails(t *testing.T) {
	if _, err := newTestStreamStore(t).Snapshot(time.Second, true, true); err == nil {
		t.Fatal("Snapshot() succeeded")
	}
}

func TestStreamStoreEraseMsg(t *testing.T) {
	dev := newTestDevice(t)
	if err := scree.Format(dev, scree.FormatOptions{}); err != nil {
		t.Fatalf("scree.Format() error = %v", err)
	}
	screeStore, err := scree.Mount(dev, scree.MountOptions{})
	if err != nil {
		t.Fatalf("scree.Mount() error = %v", err)
	}
	ns, err := screeStore.CreateNamespace("test")
	if err != nil {
		t.Fatalf("CreateNamespace() error = %v", err)
	}
	store := &streamStore{storage: server.StorageType(1000), store: screeStore, ns: ns}
	secret := []byte("secret payload")
	if _, _, err := store.StoreMsg("foo", nil, secret, 0); err != nil {
		t.Fatalf("StoreMsg() error = %v", err)
	}
	if removed, err := store.EraseMsg(1); err != nil || !removed {
		t.Fatalf("EraseMsg() = %v, %v, want true, nil", removed, err)
	}
	buf := make([]byte, dev.BlockSize())
	for block := range dev.BlockCount() {
		if err := dev.ReadAt(block, 0, buf); err != nil {
			t.Fatalf("ReadAt(%d) error = %v", block, err)
		}
		if bytes.Contains(buf, secret) {
			t.Fatalf("block %d still holds the erased message", block)
		}
	}
}

// TestStreamStoreEraseMsgClosed closes the store before the erase, which the
// server has to recognize.
func TestStreamStoreEraseMsgClosed(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a")
	store.RegisterStorageRemoveMsg(func(uint64) {
		if err := store.Stop(); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
	})
	if removed, err := store.EraseMsg(1); !removed || !errors.Is(err, server.ErrStoreClosed) {
		t.Fatalf("EraseMsg() = %v, %v, want true, %v", removed, err, server.ErrStoreClosed)
	}
}

// TestStreamStoreSequenceGap skips more sequences than a loop could count.
func TestStreamStoreSequenceGap(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a", "b")
	const gap = uint64(1) << 60
	if err := store.SkipMsgs(3, gap); err != nil {
		t.Fatalf("SkipMsgs() error = %v", err)
	}
	storeTestMsgs(t, store, "a")
	const last = gap + 3
	done := make(chan struct{})
	go func() {
		defer close(done)
		state := store.State()
		if state.Msgs != 3 || state.LastSeq != last || uint64(state.NumDeleted) != min(gap, math.MaxInt) {
			t.Errorf("State() = %d messages up to %d, %d deleted, want 3, %d, %d", state.Msgs, state.LastSeq, state.NumDeleted, last, gap)
		}
		if n := len(state.Deleted); n != maxDeleted || state.Deleted[0] != 3 || state.Deleted[n-1] != maxDeleted+2 {
			t.Errorf("State().Deleted has %d sequences, want the first %d", n, maxDeleted)
		}
		if _, seq, err := store.LoadNextMsg("a", false, 2, nil); err != nil || seq != last {
			t.Errorf("LoadNextMsg(2) = %d, %v, want %d, nil", seq, err, last)
		}
		if _, seq, err := store.LoadPrevMsg("b", false, last, nil); err != nil || seq != 2 {
			t.Errorf("LoadPrevMsg(%d) = %d, %v, want 2, nil", last, seq, err)
		}
		if sm, err := store.LoadLastMsg("b", nil); err != nil || sm.Sequence() != 2 {
			t.Errorf("LoadLastMsg(b) = %v, %v, want sequence 2", sm, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the store counts through the gap")
	}
}

func TestStreamStoreSkipPastLastSequence(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a", "b")
	for _, num := range []uint64{math.MaxUint64 - 2, math.MaxUint64} {
		if err := store.SkipMsgs(3, num); err == nil {
			t.Fatalf("SkipMsgs(%d) that leaves no sequence error = nil", num)
		}
	}
	if err := store.SkipMsgs(3, math.MaxUint64-3); err != nil {
		t.Fatalf("SkipMsgs() that leaves one sequence error = %v", err)
	}
	if _, err := store.SkipMsg(0); err == nil {
		t.Fatal("SkipMsg() of the highest sequence error = nil")
	}
	storeTestMsgs(t, store, "c")
	if _, err := store.SkipMsg(0); err == nil {
		t.Fatal("SkipMsg() after the highest sequence error = nil")
	}
	if state := store.State(); state.Msgs != 3 || state.LastSeq != math.MaxUint64 {
		t.Fatalf("State() = %d messages up to %d, want 3 up to the highest", state.Msgs, state.LastSeq)
	}
}

func TestStreamStoreClosedIsNotMissing(t *testing.T) {
	store := newTestStreamStore(t)
	storeTestMsgs(t, store, "a")
	if _, err := store.LoadMsg(2, nil); !errors.Is(err, server.ErrStoreMsgNotFound) {
		t.Fatalf("LoadMsg(2) error = %v, want %v", err, server.ErrStoreMsgNotFound)
	}
	if err := store.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	calls := map[string]func() error{
		"LoadMsg":       func() error { _, err := store.LoadMsg(1, nil); return err },
		"LoadNextMsg":   func() error { _, _, err := store.LoadNextMsg("a", false, 1, nil); return err },
		"LoadPrevMsg":   func() error { _, _, err := store.LoadPrevMsg("a", false, 1, nil); return err },
		"LoadLastMsg":   func() error { _, err := store.LoadLastMsg("a", nil); return err },
		"SubjectForSeq": func() error { _, err := store.SubjectForSeq(1); return err },
		"RemoveMsg":     func() error { _, err := store.RemoveMsg(1); return err },
		"StoreMsg":      func() error { _, _, err := store.StoreMsg("a", nil, nil, 0); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, server.ErrStoreClosed) {
			t.Errorf("%s() of a closed store error = %v, want %v", name, err, server.ErrStoreClosed)
		}
	}
}

func TestStreamStoreRefusesTTL(t *testing.T) {
	const storage = server.StorageType(1001)
	called := false
	err := Register(storage, "scree-ttl", func(server.StreamStoreConfig) (Options, error) {
		called = true
		return Options{}, errors.New("unexpected")
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	cfg := &server.StreamConfig{Name: "TTL", AllowMsgTTL: true}
	if err := newTestStreamStore(t).UpdateConfig(cfg); err == nil {
		t.Fatal("UpdateConfig() with TTL error = nil")
	}
	nc, err := nats.Connect(runTestServer(t).ClientURL())
	if err != nil {
		t.Fatalf("nats.Connect() error = %v", err)
	}
	defer nc.Close()
	err = createStream(t, nc, "TTL", `{"name":"TTL","subjects":["ttl"],"storage":"scree-ttl","allow_msg_ttl":true}`)
	if err == nil {
		t.Fatal("stream create with TTL error = nil")
	}
	if called {
		t.Fatal("the provider was asked for a device, which it may format")
	}
}

func TestStreamStoreFastStateDoesNotCopy(t *testing.T) {
	store := newTestStreamStore(t)
	for range 40 {
		if _, _, err := store.StoreMsg("a", []byte("h"), []byte("payload"), 0); err != nil {
			t.Fatalf("StoreMsg() error = %v", err)
		}
	}
	var st server.StreamState
	if n := testing.AllocsPerRun(10, func() { store.FastState(&st) }); n >= 40 {
		t.Fatalf("FastState() of 40 messages allocates %v times", n)
	}
}

func TestConsumerAckFloor(t *testing.T) {
	type ack struct {
		seq      uint64
		explicit bool
		floor    uint64
	}
	tests := []struct {
		name   string
		policy server.AckPolicy
		acks   []ack
	}{
		{name: "explicit, out of order", policy: server.AckExplicit, acks: []ack{{seq: 3, floor: 0}, {seq: 1, floor: 1}, {seq: 2, floor: 3}, {seq: 4, floor: 4}}},
		{name: "all", policy: server.AckAll, acks: []ack{{seq: 3, floor: 3}, {seq: 4, floor: 4}}},
		{name: "all, deleted message", policy: server.AckAll, acks: []ack{{seq: 3, explicit: true, floor: 0}, {seq: 2, floor: 3}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs, err := newTestStreamStore(t).ConsumerStore("c", time.Now(), &server.ConsumerConfig{AckPolicy: tt.policy})
			if err != nil {
				t.Fatalf("ConsumerStore() error = %v", err)
			}
			for seq := uint64(1); seq <= 4; seq++ {
				if err := cs.UpdateDelivered(seq, seq, 1, 1); err != nil {
					t.Fatalf("UpdateDelivered(%d) error = %v", seq, err)
				}
			}
			for _, a := range tt.acks {
				if err := cs.UpdateAcks(a.seq, a.seq, a.explicit); err != nil {
					t.Fatalf("UpdateAcks(%d) error = %v", a.seq, err)
				}
				state, err := cs.State()
				if err != nil {
					t.Fatalf("State() error = %v", err)
				}
				if state.AckFloor.Stream != a.floor || state.AckFloor.Consumer != a.floor {
					t.Fatalf("ack floor after %d = %+v, want %d", a.seq, state.AckFloor, a.floor)
				}
			}
		})
	}
}

func TestConsumerRedelivery(t *testing.T) {
	cs, err := newTestStreamStore(t).ConsumerStore("c", time.Now(), &server.ConsumerConfig{AckPolicy: server.AckExplicit, MaxDeliver: 2})
	if err != nil {
		t.Fatalf("ConsumerStore() error = %v", err)
	}
	// Message 1 is delivered twice and again past the limit, message 2 once.
	for i, d := range []struct{ sseq, dc uint64 }{{1, 1}, {1, 2}, {2, 1}, {1, 3}} {
		if err := cs.UpdateDelivered(uint64(i+1), d.sseq, d.dc, 1); err != nil {
			t.Fatalf("UpdateDelivered(%+v) error = %v", d, err)
		}
	}
	state, err := cs.State()
	if err != nil {
		t.Fatalf("State() error = %v", err)
	}
	if len(state.Pending) != 1 || state.Pending[2] == nil || state.Redelivered[1] != 2 {
		t.Fatalf("State() = %+v, want message 2 pending and 1 redelivered twice", state)
	}
	cs.RemoveRedeliveredBelow(2)
	if state, _ := cs.State(); len(state.Redelivered) != 0 {
		t.Fatalf("Redelivered = %v after RemoveRedeliveredBelow(2), want none", state.Redelivered)
	}
}
