package testflash

import (
	"errors"
	"math"
	"testing"

	"src.kyanite.computer/scree/driver"
)

func testGeometry() driver.Geometry {
	return driver.Geometry{TotalSize: 8192, EraseBlockSize: 4096, PageSize: 256, EraseValue: 0xff}
}

func TestNORReadWriteErase(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}

	src := make([]byte, 256)
	for i := range src {
		src[i] = 0xa5
	}
	if _, err := nor.WriteAt(src, 0); err != nil {
		t.Fatalf("WriteAt() error = %v", err)
	}

	dst := make([]byte, 256)
	if _, err := nor.ReadAt(dst, 0); err != nil {
		t.Fatalf("ReadAt() error = %v", err)
	}
	for i, b := range dst {
		if b != src[i] {
			t.Fatalf("ReadAt()[%d] = %#x, want %#x", i, b, src[i])
		}
	}

	if err := nor.EraseBlock(0); err != nil {
		t.Fatalf("EraseBlock() error = %v", err)
	}
	if count, err := nor.EraseCount(0); err != nil || count != 1 {
		t.Fatalf("EraseCount(0) = %d, %v, want 1, nil", count, err)
	}
}

func TestNORRejectsUnalignedWrite(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	if _, err := nor.WriteAt(make([]byte, 1), 0); !errors.Is(err, ErrUnaligned) {
		t.Fatalf("WriteAt() error = %v, want %v", err, ErrUnaligned)
	}
}

func TestNORRejectsWriteToProgrammedBits(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	first := make([]byte, 256)
	second := make([]byte, 256)
	for i := range first {
		first[i] = 0x00
		second[i] = 0xff
	}
	if _, err := nor.WriteAt(first, 0); err != nil {
		t.Fatalf("WriteAt(first) error = %v", err)
	}
	if _, err := nor.WriteAt(second, 0); !errors.Is(err, ErrNotErased) {
		t.Fatalf("WriteAt(second) error = %v, want %v", err, ErrNotErased)
	}
}

func TestNORRejectsOverflowingRange(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	if _, err := nor.ReadAt(make([]byte, 256), math.MaxInt64-128); !errors.Is(err, ErrOutOfRange) {
		t.Fatalf("ReadAt() error = %v, want %v", err, ErrOutOfRange)
	}
	if _, err := nor.WriteAt(make([]byte, 256), math.MaxInt64-128); !errors.Is(err, ErrOutOfRange) {
		t.Fatalf("WriteAt() error = %v, want %v", err, ErrOutOfRange)
	}
}

func TestNORTearAfterWrites(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	nor.TearAfterWrites(1, 16)
	src := make([]byte, 256)
	if _, err := nor.WriteAt(src, 0); err != nil {
		t.Fatalf("WriteAt(first) error = %v", err)
	}
	if _, err := nor.WriteAt(src, 256); !errors.Is(err, ErrInjected) {
		t.Fatalf("WriteAt(torn) error = %v, want %v", err, ErrInjected)
	}
	got := make([]byte, 256)
	if _, err := nor.ReadAt(got, 256); err != nil {
		t.Fatalf("ReadAt() error = %v", err)
	}
	for i, b := range got {
		want := byte(0xff)
		if i < 16 {
			want = 0
		}
		if b != want {
			t.Fatalf("ReadAt()[%d] = %#x, want %#x", i, b, want)
		}
	}
	nor.ClearFailures()
	if _, err := nor.WriteAt(src, 512); err != nil {
		t.Fatalf("WriteAt(after clear) error = %v", err)
	}
}

func TestNORProgramsAwayFromEraseValue(t *testing.T) {
	geometry := testGeometry()
	geometry.EraseValue = 0x00
	nor, err := NewNOR(geometry)
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	first := make([]byte, 256)
	for i := range first {
		first[i] = 0xf0
	}
	if _, err := nor.WriteAt(first, 0); err != nil {
		t.Fatalf("WriteAt(first) error = %v", err)
	}
	if _, err := nor.WriteAt(make([]byte, 256), 0); !errors.Is(err, ErrNotErased) {
		t.Fatalf("WriteAt(erased over programmed) error = %v, want %v", err, ErrNotErased)
	}
	second := make([]byte, 256)
	for i := range second {
		second[i] = 0xff
	}
	if _, err := nor.WriteAt(second, 0); err != nil {
		t.Fatalf("WriteAt(second) error = %v", err)
	}
	got := make([]byte, 256)
	if _, err := nor.ReadAt(got, 0); err != nil {
		t.Fatalf("ReadAt() error = %v", err)
	}
	if got[0] != 0xff {
		t.Fatalf("ReadAt()[0] = %#x, want 0xff", got[0])
	}
}

func TestPowerCutProgram(t *testing.T) {
	tests := []struct {
		name    string
		cut     PowerCut
		wantErr error
		// wantKept is how many leading bytes read 0x00, wantNext the
		// value of the byte after them.
		wantKept int
		wantNext byte
	}{
		{name: "nothing", cut: PowerCut{Op: 1, Keep: 0}, wantErr: ErrPowerLost, wantKept: 0, wantNext: 0xff},
		{name: "prefix", cut: PowerCut{Op: 1, Keep: 100}, wantErr: ErrPowerLost, wantKept: 100, wantNext: 0xff},
		{name: "half a byte", cut: PowerCut{Op: 1, Keep: 100, Torn: true}, wantErr: ErrPowerLost, wantKept: 100, wantNext: 0xf0},
		{name: "all", cut: PowerCut{Op: 1, Keep: 256}, wantErr: ErrPowerLost, wantKept: 256},
		{name: "keep wraps", cut: PowerCut{Op: 1, Keep: 257 + 5}, wantErr: ErrPowerLost, wantKept: 5, wantNext: 0xff},
		{name: "transient", cut: PowerCut{Op: 1, Keep: 3, Transient: true}, wantErr: ErrInjected, wantKept: 3, wantNext: 0xff},
		{name: "later operation", cut: PowerCut{Op: 2, Keep: 3}, wantKept: 256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nor, err := NewNOR(testGeometry())
			if err != nil {
				t.Fatalf("NewNOR() error = %v", err)
			}
			nor.CutPower(tt.cut)
			_, err = nor.WriteAt(make([]byte, 256), 0)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("WriteAt() error = %v, want %v", err, tt.wantErr)
			}
			nor.PowerOn()
			got := make([]byte, 257)
			if _, err := nor.ReadAt(got, 0); err != nil {
				t.Fatalf("ReadAt() error = %v", err)
			}
			for i, b := range got[:tt.wantKept] {
				if b != 0x00 {
					t.Fatalf("byte %d = %#x, want 0x00", i, b)
				}
			}
			if tt.wantKept < 256 && got[tt.wantKept] != tt.wantNext {
				t.Fatalf("byte %d = %#x, want %#x", tt.wantKept, got[tt.wantKept], tt.wantNext)
			}
		})
	}
}

func TestPowerCutErase(t *testing.T) {
	tests := []struct {
		name string
		cut  PowerCut
		// wantErased is how many leading bytes read 0xff, wantNext the
		// value of the byte after them. The block held 0x00 before.
		wantErased int
		wantNext   byte
	}{
		{name: "nothing", cut: PowerCut{Op: 2, Keep: 0}, wantErased: 0, wantNext: 0x00},
		{name: "prefix", cut: PowerCut{Op: 2, Keep: 100}, wantErased: 100, wantNext: 0x00},
		{name: "half a byte", cut: PowerCut{Op: 2, Keep: 100, Torn: true}, wantErased: 100, wantNext: 0x0f},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nor, err := NewNOR(testGeometry())
			if err != nil {
				t.Fatalf("NewNOR() error = %v", err)
			}
			nor.CutPower(tt.cut)
			if _, err := nor.WriteAt(make([]byte, 256), 0); err != nil {
				t.Fatalf("WriteAt() error = %v", err)
			}
			if err := nor.EraseBlock(0); !errors.Is(err, ErrPowerLost) {
				t.Fatalf("EraseBlock() error = %v, want %v", err, ErrPowerLost)
			}
			nor.PowerOn()
			got := make([]byte, 256)
			if _, err := nor.ReadAt(got, 0); err != nil {
				t.Fatalf("ReadAt() error = %v", err)
			}
			for i, b := range got[:tt.wantErased] {
				if b != 0xff {
					t.Fatalf("byte %d = %#x, want 0xff", i, b)
				}
			}
			if got[tt.wantErased] != tt.wantNext {
				t.Fatalf("byte %d = %#x, want %#x", tt.wantErased, got[tt.wantErased], tt.wantNext)
			}
		})
	}
}

func TestPowerLostUntilPowerOn(t *testing.T) {
	nor, err := NewNOR(testGeometry())
	if err != nil {
		t.Fatalf("NewNOR() error = %v", err)
	}
	nor.CutPower(PowerCut{Op: 1})
	if err := nor.EraseBlock(0); !errors.Is(err, ErrPowerLost) {
		t.Fatalf("EraseBlock() error = %v, want %v", err, ErrPowerLost)
	}
	if !nor.PowerLost() || !nor.Fired() {
		t.Fatalf("PowerLost() = %v, Fired() = %v, want true, true", nor.PowerLost(), nor.Fired())
	}
	if _, err := nor.ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrPowerLost) {
		t.Fatalf("ReadAt() error = %v, want %v", err, ErrPowerLost)
	}
	if _, err := nor.WriteAt(make([]byte, 256), 0); !errors.Is(err, ErrPowerLost) {
		t.Fatalf("WriteAt() error = %v, want %v", err, ErrPowerLost)
	}
	nor.PowerOn()
	if err := nor.EraseBlock(0); err != nil {
		t.Fatalf("EraseBlock() after PowerOn error = %v", err)
	}
	if got := nor.Ops(); got != 2 {
		t.Fatalf("Ops() = %d, want 2", got)
	}
}
