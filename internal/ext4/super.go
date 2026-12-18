// Package ext4 reads what psps needs to know of an ext4 filesystem from its
// superblock: how big it is and whether it was left clean. It reads a disk
// image as readily as a block device, so the Mac knows a krun volume's
// filesystem without any e2fsprogs of its own.
package ext4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ErrNone is a disk with no ext4 filesystem on it.
var ErrNone = errors.New("no ext4 filesystem")

// Super is what psps reads of a superblock.
type Super struct {
	BlockSize      int64
	Blocks         uint64
	BlocksPerGroup uint32
	State          uint16
	Compat         uint32
	Incompat       uint32
	ErrorCount     uint32
}

// Superblock fields (the kernel's struct ext4_super_block).
const (
	offBlocksLo      = 0x04
	offLogBlockSize  = 0x18
	offBlocksPerGrp  = 0x20
	offMagic         = 0x38
	offState         = 0x3A
	offFeatureCompat = 0x5C
	offFeatureIncomp = 0x60
	offBlocksHi      = 0x150
	offErrorCount    = 0x194

	magic = 0xEF53

	stateValid  = 0x1 // cleanly unmounted
	stateErrors = 0x2 // errors detected

	compatHasJournal = 0x4
	incompat64Bit    = 0x80
)

// Read reads the superblock of the filesystem r holds: the 1024 bytes at
// 1024. A disk that has none, all zeroes or anything else, is ErrNone.
func Read(r io.ReaderAt) (Super, error) {
	b := make([]byte, 1024)
	if _, err := r.ReadAt(b, 1024); err != nil {
		if errors.Is(err, io.EOF) {
			return Super{}, ErrNone
		}
		return Super{}, err
	}
	le := binary.LittleEndian
	if le.Uint16(b[offMagic:]) != magic {
		return Super{}, ErrNone
	}
	log := le.Uint32(b[offLogBlockSize:])
	if log > 6 { // 64K blocks at most
		return Super{}, fmt.Errorf("ext4: block size 2^(10+%d) is not one", log)
	}
	s := Super{
		BlockSize:      1024 << log,
		Blocks:         uint64(le.Uint32(b[offBlocksLo:])),
		BlocksPerGroup: le.Uint32(b[offBlocksPerGrp:]),
		State:          le.Uint16(b[offState:]),
		Compat:         le.Uint32(b[offFeatureCompat:]),
		Incompat:       le.Uint32(b[offFeatureIncomp:]),
		ErrorCount:     le.Uint32(b[offErrorCount:]),
	}
	if s.Incompat&incompat64Bit != 0 {
		s.Blocks |= uint64(le.Uint32(b[offBlocksHi:])) << 32
	}
	return s, nil
}

// Size is the filesystem's size in bytes.
func (s Super) Size() int64 { return int64(s.Blocks) * s.BlockSize }

// Journal is whether it has a journal. One that has none is left "not
// clean" by any mount until it is unmounted again.
func (s Super) Journal() bool { return s.Compat&compatHasJournal != 0 }

// Errors is whether the kernel saw errors on it that no e2fsck has fixed.
func (s Super) Errors() bool { return s.State&stateErrors != 0 || s.ErrorCount > 0 }

// Clean is whether it was unmounted cleanly, or for one with a journal
// whether the journal can make it so: a journaled filesystem is checked
// only when it has errors.
func (s Super) Clean() bool {
	if s.Errors() {
		return false
	}
	return s.Journal() || s.State&stateValid != 0
}

// GroupBytes is the size of one block group, the unit resize2fs drops or
// adds: a size within one of another is the same size to it.
func (s Super) GroupBytes() int64 { return int64(s.BlocksPerGroup) * s.BlockSize }
