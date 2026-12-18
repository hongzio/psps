package vmexec

import (
	"errors"

	"github.com/hongzio/psps/internal/ext4"
)

// InitStatus is how a VM's start goes (Request.Status). vm-init readies
// its disks before anything else, which can take minutes when one is
// resized, and runs no command until they are: a VM that answers but is
// not Ready is busy, not stuck, and is not to be killed for it.
type InitStatus struct {
	Ready bool `json:"ready"`
	// Doing is what it is at while not Ready, for people.
	Doing string `json:"doing,omitempty"`
	// Disks is how each disk turned out, once it has.
	Disks []DiskStatus `json:"disks,omitempty"`
}

// DiskStatus is one disk as vm-init left it.
type DiskStatus struct {
	Dir string `json:"dir"`
	// Size is its filesystem's, in bytes.
	Size int64 `json:"size"`
	// Problem is what went wrong with it, for people: a check that left
	// errors, or a resize that did not happen. It is mounted all the same.
	Problem string `json:"problem,omitempty"`
}

// DiskPlan is what vm-init does to a disk before mounting it.
type DiskPlan struct {
	// Format: it has no filesystem; one of Size bytes is made (0: the
	// whole disk).
	Format bool
	// Check: it was not left clean, so e2fsck -p looks at it first.
	Check bool
	// Resize: resize2fs makes it Size bytes, after the full e2fsck it
	// needs. Shrink: to less than it was; what lies past Size is then
	// given back to the Mac (discard).
	Resize, Shrink bool
	Size           int64
}

// PlanDisk is what to do to a disk of device bytes whose superblock is sb
// (sbErr ext4.ErrNone: it has none yet) for a filesystem of want bytes (0:
// the whole disk). A size within one block group of the one it has is the
// one it has, as resize2fs works in whole groups: asked again, it would
// resize at every start.
func PlanDisk(sb ext4.Super, sbErr error, device, want int64) (DiskPlan, error) {
	target := want
	if target <= 0 || target > device {
		target = device
	}
	if errors.Is(sbErr, ext4.ErrNone) {
		p := DiskPlan{Format: true}
		if target < device {
			p.Size = target &^ 4095
		}
		return p, nil
	}
	if sbErr != nil {
		return DiskPlan{}, sbErr
	}
	p := DiskPlan{Check: !sb.Clean()}
	target -= target % sb.BlockSize
	slack := max(sb.GroupBytes(), sb.BlockSize)
	if d := target - sb.Size(); d >= slack || -d >= slack {
		p.Resize, p.Shrink, p.Size = true, d < 0, target
	}
	return p, nil
}
