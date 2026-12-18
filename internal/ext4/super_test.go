package ext4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// image is a disk whose superblock says what is given.
func image(blocksLo, blocksHi uint32, log uint32, state uint16, compat, incompat, errs uint32) *bytes.Reader {
	b := make([]byte, 4096)
	sb := b[1024:2048]
	le := binary.LittleEndian
	le.PutUint32(sb[offBlocksLo:], blocksLo)
	le.PutUint32(sb[offLogBlockSize:], log)
	le.PutUint32(sb[offBlocksPerGrp:], 32768)
	le.PutUint16(sb[offMagic:], magic)
	le.PutUint16(sb[offState:], state)
	le.PutUint32(sb[offFeatureCompat:], compat)
	le.PutUint32(sb[offFeatureIncomp:], incompat)
	le.PutUint32(sb[offBlocksHi:], blocksHi)
	le.PutUint32(sb[offErrorCount:], errs)
	return bytes.NewReader(b)
}

func TestRead(t *testing.T) {
	// 512G of 4K blocks: 2^27 blocks, which fits the low word.
	s, err := Read(image(1<<27, 0, 2, stateValid, 0, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if s.BlockSize != 4096 || s.Size() != 512<<30 || s.GroupBytes() != 128<<20 {
		t.Fatalf("got %+v size %d", s, s.Size())
	}
	if s.Journal() || !s.Clean() || s.Errors() {
		t.Fatalf("a clean filesystem without a journal: %+v", s)
	}

	// 64bit: the high word counts, and only then.
	s, _ = Read(image(0, 1, 2, stateValid, 0, incompat64Bit, 0))
	if s.Size() != (1<<32)*4096 {
		t.Fatalf("64bit size %d", s.Size())
	}
	s, _ = Read(image(0, 1, 2, stateValid, 0, 0, 0))
	if s.Blocks != 0 {
		t.Fatalf("without 64bit the high word is not the size's: %d", s.Blocks)
	}
}

func TestClean(t *testing.T) {
	for _, c := range []struct {
		name               string
		state              uint16
		compat, errs       uint32
		clean, errors, jnl bool
	}{
		// Mounted, or never unmounted, without a journal: checked.
		{"no journal, not clean", 0, 0, 0, false, false, false},
		{"no journal, clean", stateValid, 0, 0, true, false, false},
		// A journal makes an unclean stop clean again by itself.
		{"journal, not clean", 0, compatHasJournal, 0, true, false, true},
		{"journal, errors", stateValid | stateErrors, compatHasJournal, 0, false, true, true},
		// The kernel counts errors it saw even when the state says clean.
		{"error count", stateValid, compatHasJournal, 3, false, true, true},
	} {
		s, err := Read(image(1<<20, 0, 2, c.state, c.compat, 0, c.errs))
		if err != nil {
			t.Fatal(err)
		}
		if s.Clean() != c.clean || s.Errors() != c.errors || s.Journal() != c.jnl {
			t.Errorf("%s: clean %v errors %v journal %v", c.name, s.Clean(), s.Errors(), s.Journal())
		}
	}
}

func TestReadNone(t *testing.T) {
	if _, err := Read(bytes.NewReader(make([]byte, 4096))); !errors.Is(err, ErrNone) {
		t.Fatalf("a blank disk: %v", err)
	}
	if _, err := Read(bytes.NewReader(make([]byte, 100))); !errors.Is(err, ErrNone) {
		t.Fatalf("a disk too small for one: %v", err)
	}
}
