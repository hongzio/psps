package vmexec

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/hongzio/psps/internal/ext4"
)

// super is the superblock of a filesystem of size bytes in 4K blocks and
// 128M groups, clean or not, as ext4.Read reads one.
func super(t *testing.T, size int64, clean, journal bool) ext4.Super {
	t.Helper()
	b := make([]byte, 4096)
	sb := b[1024:2048]
	le := binary.LittleEndian
	blocks := uint64(size / 4096)
	le.PutUint32(sb[0x04:], uint32(blocks))
	le.PutUint32(sb[0x150:], uint32(blocks>>32))
	le.PutUint32(sb[0x18:], 2)
	le.PutUint32(sb[0x20:], 32768)
	le.PutUint16(sb[0x38:], 0xEF53)
	le.PutUint32(sb[0x60:], 0x80)
	if clean {
		le.PutUint16(sb[0x3A:], 1)
	}
	if journal {
		le.PutUint32(sb[0x5C:], 4)
	}
	s, err := ext4.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const g = int64(1) << 30

func TestPlanDisk(t *testing.T) {
	for _, c := range []struct {
		name         string
		fs           int64 // 0: a blank disk
		clean        bool
		device, want int64
		plan         DiskPlan
	}{
		{"blank, no limit", 0, false, 256 * g, 0, DiskPlan{Format: true}},
		{"blank, limit is the disk", 0, false, 100 * g, 100 * g, DiskPlan{Format: true}},
		{"blank, limit under the disk", 0, false, 256 * g, 100 * g, DiskPlan{Format: true, Size: 100 * g}},
		{"at size", 256 * g, true, 256 * g, 0, DiskPlan{}},
		{"not clean", 256 * g, false, 256 * g, 0, DiskPlan{Check: true}},
		{"shrink", 512 * g, true, 512 * g, 100 * g, DiskPlan{Resize: true, Shrink: true, Size: 100 * g}},
		{"shrink, not clean", 512 * g, false, 512 * g, 100 * g, DiskPlan{Check: true, Resize: true, Shrink: true, Size: 100 * g}},
		{"grow to a bigger disk", 100 * g, true, 150 * g, 150 * g, DiskPlan{Resize: true, Size: 150 * g}},
		// No limit any more: the filesystem fills the disk again.
		{"limit lifted", 100 * g, true, 256 * g, 0, DiskPlan{Resize: true, Size: 256 * g}},
		// A disk the Mac did not make bigger: as big as it is.
		{"want past the disk", 100 * g, true, 100 * g, 150 * g, DiskPlan{}},
		// resize2fs drops a last group too small to keep: within a group
		// of the size asked is the size asked, or it resizes every start.
		{"within a group", 100*g - 100<<20, true, 256 * g, 100 * g, DiskPlan{}},
		{"a group off", 100*g - 128<<20, true, 256 * g, 100 * g, DiskPlan{Resize: true, Size: 100 * g}},
	} {
		var sb ext4.Super
		sbErr := ext4.ErrNone
		if c.fs > 0 {
			sb, sbErr = super(t, c.fs, c.clean, false), nil
		}
		got, err := PlanDisk(sb, sbErr, c.device, c.want)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.plan {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.plan)
		}
	}
	// A filesystem with a journal left mid-way is made clean by it.
	got, _ := PlanDisk(super(t, 256*g, false, true), nil, 256*g, 0)
	if got.Check {
		t.Errorf("journal: %+v", got)
	}
}
