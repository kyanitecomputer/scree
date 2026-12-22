// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package testflash

import "errors"

// ErrPowerLost reports an operation on flash that lost power. Every
// operation fails with it until PowerOn.
var ErrPowerLost = errors.New("testflash: power lost")

// PowerCut describes a loss of power in the middle of a program or erase
// operation.
type PowerCut struct {
	// Op is the program or erase operation to cut, counted from 1 after
	// CutPower.
	Op int

	// Keep is the number of bytes the operation finishes before power is
	// lost. It is taken modulo the length of the operation plus one, so
	// any value selects a point from nothing done to everything done.
	Keep int

	// Torn leaves the byte after the kept ones half done: only the low
	// four bits of it are programmed or erased.
	Torn bool

	// Transient makes the operation fail with ErrInjected while the flash
	// keeps power, as a bus error does.
	Transient bool

	// Ignored makes the operation do nothing and report success, as NOR
	// flash does without write enable or with block protection.
	Ignored bool
}

// tornMask selects the bits of a half programmed or erased byte.
const tornMask = 0x0f

// CutPower arms a power cut: the cut.Op-th program or erase operation from
// now on is cut short, and the flash then fails every operation with
// ErrPowerLost until PowerOn. With cut.Transient only that operation fails,
// and with cut.Ignored none does.
func (n *NOR) CutPower(cut PowerCut) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ops = 0
	n.cut = &cut
	n.lost = false
	n.fired = false
}

// PowerOn restores power after a cut. The contents are what the cut left.
func (n *NOR) PowerOn() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cut = nil
	n.lost = false
}

// PowerLost reports whether the flash lost power and has not been powered on.
func (n *NOR) PowerLost() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lost
}

// Fired reports whether the armed cut has happened.
func (n *NOR) Fired() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.fired
}

// Ops returns the number of program and erase operations since CutPower.
func (n *NOR) Ops() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ops
}

// startOp counts a program or erase operation of size bytes. It returns how
// many bytes of it happen and, if the operation is cut, the error it fails
// with.
func (n *NOR) startOp(size int) (keep int, torn bool, cutErr error) {
	n.ops++
	if n.cut == nil || n.ops != n.cut.Op {
		return size, false, nil
	}
	n.fired = true
	if n.cut.Ignored {
		return 0, false, nil
	}
	cutErr = ErrInjected
	if !n.cut.Transient {
		n.lost = true
		cutErr = ErrPowerLost
	}
	return n.cut.Keep % (size + 1), n.cut.Torn, cutErr
}

// programByte returns old after programming the bits of b selected by mask.
func (n *NOR) programByte(old, b, mask byte) byte {
	erased := n.geometry.EraseValue
	programmed := erased ^ (old ^ erased | b ^ erased)
	return old&^mask | programmed&mask
}
