package scree

import (
	"math"
	"slices"
	"testing"
	"time"
)

func newTestLog(seqs ...uint64) *entryLog {
	l := newEntryLog()
	for _, seq := range seqs {
		l.add(StoredEntry{Sequence: seq})
	}
	return l
}

func logSeqs(l *entryLog) []uint64 {
	var seqs []uint64
	for entry := range l.ascending() {
		seqs = append(seqs, entry.Sequence)
	}
	return seqs
}

func TestEntryLogFirst(t *testing.T) {
	l := newTestLog(1, 2, 3, 4, 5)
	l.remove(2)
	l.remove(1)
	if l.first != 3 {
		t.Fatalf("first after removing 1 and 2 = %d, want 3", l.first)
	}
	if n := l.removeUpTo(4); n != 2 || l.first != 5 {
		t.Fatalf("removeUpTo(4) = %d, first %d, want 2, 5", n, l.first)
	}
	if n := l.removeUpTo(math.MaxUint64); n != 1 || l.first != 0 || l.last != 5 {
		t.Fatalf("removeUpTo(max) = %d, first %d, last %d, want 1, 0, 5", n, l.first, l.last)
	}
}

func TestEntryLogSparse(t *testing.T) {
	const far = uint64(1) << 60
	l := newTestLog(1, far, far+2)
	if got, want := logSeqs(l), []uint64{1, far, far + 2}; !slices.Equal(got, want) {
		t.Fatalf("ascending() = %v, want %v", got, want)
	}
	l.remove(1)
	if l.first != far {
		t.Fatalf("first after removing 1 = %d, want %d", l.first, far)
	}
	if n := l.removeUpTo(far); n != 1 || l.first != far+2 {
		t.Fatalf("removeUpTo(%d) = %d, first %d, want 1, %d", far, n, l.first, far+2)
	}
}

func TestEntryLogNil(t *testing.T) {
	var l *entryLog
	if l.len() != 0 || l.firstSeq() != 0 || l.lastSeq() != 0 || l.removeUpTo(10) != 0 {
		t.Fatal("nil log is not empty")
	}
	if _, ok := l.get(1); ok {
		t.Fatal("nil log has an entry")
	}
	l.remove(1)
	if seqs := logSeqs(l); len(seqs) != 0 {
		t.Fatalf("ascending() of nil log = %v, want none", seqs)
	}
}

// TestEntryLogHighestSequence walks entries up to the highest sequence, which
// a counter cannot pass.
func TestEntryLogHighestSequence(t *testing.T) {
	seqs := []uint64{math.MaxUint64 - 1, math.MaxUint64}
	var got []uint64
	for entry := range newTestLog(seqs...).ascending() {
		got = append(got, entry.Sequence)
		if len(got) > len(seqs) {
			break
		}
	}
	if !slices.Equal(got, seqs) {
		t.Fatalf("ascending() = %v, want %v", got, seqs)
	}

	// Without an entry at the end the loop has nothing to stop it.
	l := newTestLog(math.MaxUint64 - 1)
	l.setLast(math.MaxUint64)
	done := make(chan []uint64, 1)
	go func() { done <- logSeqs(l) }()
	select {
	case got := <-done:
		if !slices.Equal(got, seqs[:1]) {
			t.Fatalf("ascending() = %v, want %v", got, seqs[:1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ascending() does not end")
	}
}

func TestEntryLogBetween(t *testing.T) {
	const far = uint64(1) << 60
	l := newTestLog(3, 4, 6, far, far+1, math.MaxUint64)
	tests := []struct {
		first, last uint64
		want        []uint64
	}{
		{first: 0, last: math.MaxUint64, want: []uint64{3, 4, 6, far, far + 1, math.MaxUint64}},
		{first: 4, last: far, want: []uint64{4, 6, far}},
		{first: 5, last: 5},
		{first: 7, last: far - 1},
		{first: 6, last: 4},
		{first: 0, last: 0},
		{first: math.MaxUint64, last: math.MaxUint64, want: []uint64{math.MaxUint64}},
	}
	for _, tt := range tests {
		for _, backward := range []bool{false, true} {
			want := slices.Clone(tt.want)
			if backward {
				slices.Reverse(want)
			}
			var got []uint64
			for entry := range l.between(tt.first, tt.last, backward) {
				got = append(got, entry.Sequence)
			}
			if !slices.Equal(got, want) {
				t.Errorf("between(%d, %d, backward %v) = %v, want %v", tt.first, tt.last, backward, got, want)
			}
		}
	}
}
