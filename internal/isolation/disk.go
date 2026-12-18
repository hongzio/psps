package isolation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hongzio/psps/internal/ext4"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// A krun isolation's disk limit is the size of its home volume's
// filesystem. The volume is a sparse file, so a limit sets nothing aside:
// the Mac holds what is written and takes back what is deleted (discard),
// and what an isolation does not use stays the Mac's. At the limit, writes
// in the VM fail as on a full disk (ENOSPC), which hurts nothing else;
// a Mac whose own disk fills fails every isolation's writes with I/O
// errors instead, which is what a limit keeps one isolation from doing.
//
// The VM's vm-init resizes the filesystem before mounting it
// (vmexec.PlanDisk): to grow, the file is made bigger first; to shrink,
// resize2fs moves what lies past the new end inside it, and what it
// leaves there is then given back to the Mac. The file itself is never
// cut shorter.

const (
	// MinDisk is the smallest limit: the agent CLIs and their caches need
	// a few gigabytes before any work is done.
	MinDisk = 4 << 30
	maxDisk = 64 << 40
	// krunPrepareMax is how long a VM readying its disks is waited for,
	// and kept from being ended: a resize moves what lies past the new
	// end, which takes minutes for tens of gigabytes.
	krunPrepareMax = 2 * time.Hour
	// shrinkRoom is what the Mac keeps free beyond what a shrink moves.
	shrinkRoom = 5 << 30
	// sizeSlack is how far from the size asked a resized filesystem may
	// be, as resize2fs works in block groups (128M of 4K blocks).
	sizeSlack = 256 << 20
)

// DiskBytes is the size a disk limit names, like 100G; "" and "0" are
// none, 0.
func DiskBytes(s string) (int64, error) {
	if s == "" || s == "0" {
		return 0, nil
	}
	m := memorySize.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("disk %q: give a size with its unit, like 100G or 1T", s)
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	shift := strings.Index("KMGTP", strings.ToUpper(m[2]))*10 + 10
	f := n * float64(uint64(1)<<shift)
	switch {
	case f < MinDisk:
		return 0, fmt.Errorf("disk %s: give 4G or more; the agent CLIs need a few gigabytes before any work", s)
	case f > maxDisk:
		return 0, fmt.Errorf("disk %s: give 64T or less", s)
	}
	return int64(f) &^ (4<<10 - 1), nil
}

// DiskError is a home volume the VM did not make the size asked for. The
// VM runs all the same, on the filesystem at the size it had.
type DiskError struct {
	Want, Have int64
	Problem    string
}

func (e *DiskError) Error() string {
	why := e.Problem
	if why == "" {
		why = "it says nothing of why"
	}
	return fmt.Sprintf("its home was not made %s, and stays %s: %s", gib(e.Want), gib(e.Have), why)
}

func gib(n int64) string {
	if n%(1<<30) == 0 {
		return strconv.FormatInt(n>>30, 10) + "G"
	}
	return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + "G"
}

// volumeSuper reads a krun volume's superblock, and the file's size.
func (k Krun) volumeSuper(volume string) (ext4.Super, int64, error) {
	f, err := os.Open(k.volume(volume))
	if err != nil {
		return ext4.Super{}, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ext4.Super{}, 0, err
	}
	sb, err := ext4.Read(f)
	return sb, fi.Size(), err
}

// homePlan is what name's VM will do to its home volume, as it is now,
// for a filesystem of want bytes (0: the whole volume).
func (k Krun) homePlan(name string, want int64) (vmexec.DiskPlan, error) {
	sb, size, err := k.volumeSuper(HomeVolume(name))
	if err != nil && !errors.Is(err, ext4.ErrNone) {
		return vmexec.DiskPlan{}, err
	}
	return vmexec.PlanDisk(sb, err, size, want)
}

// preparing says what name's VM is at while it readies its disks, and
// whether it is: one whose shim says nothing of its start never is.
func (k Krun) preparing(name string) (string, bool) {
	if !k.running(name) {
		return "", false
	}
	st, err := vmexec.Status(k.execSocket(name), 5*time.Second)
	if err != nil || st.Ready {
		return "", false
	}
	return st.Doing, true
}

// awaitResize waits for name's VM to have readied its disks, and says
// whether its home came out want bytes.
func (k Krun) awaitResize(ctx context.Context, name string, want int64) error {
	deadline := time.Now().Add(krunPrepareMax)
	for {
		st, err := vmexec.Status(k.execSocket(name), 5*time.Second)
		if err == nil && st.Ready {
			for _, d := range st.Disks {
				if d.Dir != AgentHome {
					continue
				}
				if diff := d.Size - want; d.Problem != "" || diff >= sizeSlack || -diff >= sizeSlack {
					return &DiskError{Want: want, Have: d.Size, Problem: d.Problem}
				}
			}
			return nil
		}
		if !k.running(name) {
			return fmt.Errorf("its VM ended while readying its disks: %s", tail(k.consoleLog(name), 1500))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its VM is still readying its disks after %s (%s)", krunPrepareMax, st.Doing)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// DiskUsage is a krun isolation's home volume: Size is its filesystem's,
// the most it holds; Used is what the Mac holds of it.
type DiskUsage struct {
	Size int64 `json:"size"`
	Used int64 `json:"used"`
}

// DiskUsage is container's home volume, read on the Mac; false for an
// isolation of container's, whose volumes container keeps.
func (c CLI) DiskUsage(container string) (DiskUsage, bool) {
	if !IsKrun(container) {
		return DiskUsage{}, false
	}
	f, err := os.Open(c.Krun.volume(HomeVolume(container)))
	if err != nil {
		return DiskUsage{}, false
	}
	defer f.Close()
	var u DiskUsage
	if fi, err := f.Stat(); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			u.Used = st.Blocks * 512
		}
	}
	if sb, err := ext4.Read(f); err == nil {
		u.Size = sb.Size()
	}
	return u, true
}

// Preparing says what container's VM is at while it readies its disks,
// and whether it is: commands wait for it, and it is not to be ended.
func (c CLI) Preparing(container string) (string, bool) {
	if !IsKrun(container) {
		return "", false
	}
	return c.Krun.preparing(container)
}

// shrinkScript prints, for the filesystem at $2 shrunk to $1 bytes, its
// block size, the bytes it holds, the fewest blocks resize2fs can shrink
// it to and the blocks in use past the new end, which resize2fs moves
// inside it first. The last are counted from the groups past the end, as
// dumpe2fs says them.
const shrinkScript = `d=$(awk -v m="$2" '$2==m {print $1}' /proc/mounts)
[ -n "$d" ] || { echo "$2 is not mounted" >&2; exit 1; }
bs=$(dumpe2fs -h "$d" 2>/dev/null | awk -F: '/^Block size/ {print $2+0}')
used=$(df -B1 --output=used "$2" | tail -1)
min=$(resize2fs -P "$d" 2>/dev/null | awk -F: '/minimum size/ {print $2+0}')
past=$(dumpe2fs "$d" 2>/dev/null | awk -v T=$(($1 / bs)) '
/^Group [0-9]+:/ { s = $0; sub(/.*Blocks /, "", s); sub(/\].*/, "", s); split(s, r, "-"); lo = r[1] + 0; hi = r[2] + 0 }
/ free blocks, / { if (lo >= T) p += (hi - lo + 1) - ($1 + 0) }
END { print p + 0 }')
echo $bs $used $min $past`

// CheckDisk says why container's home cannot be made want bytes (0: its
// volume's own size), before anything is torn down for it. A resize needs
// an image whose shim makes one (psps iso upgrade); a shrink needs room:
// what the home holds must fit with some to spare, resize2fs must agree,
// and the Mac must have room for what is moved, which it holds twice
// until the shrink lets go of where it was. Shrinking is checked in the
// running VM.
func (c CLI) CheckDisk(ctx context.Context, container, image string, want int64) error {
	if !IsKrun(container) {
		return errors.New("a disk limit is for krun isolations only; psps iso migrate moves one to krun")
	}
	k := c.Krun
	sb, size, err := k.volumeSuper(HomeVolume(container))
	if errors.Is(err, ext4.ErrNone) || errors.Is(err, os.ErrNotExist) {
		return nil // made at that size when the VM first starts
	}
	if err != nil {
		return err
	}
	device := max(size, want)
	if want <= 0 {
		device = max(size, krunVolumeSize)
	}
	plan, err := vmexec.PlanDisk(sb, nil, device, want)
	if err != nil || !plan.Resize {
		return err
	}
	var img krunImage
	if b, err := os.ReadFile(k.imageConfig(image)); err == nil {
		json.Unmarshal(b, &img)
	}
	if !shimproto.AtLeast(img.Shim, shimproto.DiskVersion) {
		return fmt.Errorf("its image (%s) cannot resize a disk: psps iso upgrade first, which moves it onto one that can", image)
	}
	if !plan.Shrink {
		return nil
	}
	out, err := c.RunAsRoot(ctx, container, "sh", "-c", shrinkScript, "psps-disk", strconv.FormatInt(plan.Size, 10), AgentHome)
	if err != nil {
		if out == "" {
			out = err.Error()
		}
		return fmt.Errorf("looking at its home before shrinking it: %s", out)
	}
	var bs, used, least, past int64
	if n, _ := fmt.Sscan(out, &bs, &used, &least, &past); n != 4 || bs <= 0 {
		return fmt.Errorf("looking at its home before shrinking it: unexpected %q", strings.TrimSpace(out))
	}
	free := int64(-1)
	var fs unix.Statfs_t
	if err := unix.Statfs(k.Dir, &fs); err == nil {
		free = int64(fs.Bavail) * int64(fs.Bsize)
	}
	return shrinkProblem(plan.Size, used, least*bs, past*bs, free)
}

// shrinkProblem says why a home holding used bytes cannot be shrunk to
// want: what it holds must leave a tenth free, resize2fs must make it no
// smaller than least, and the Mac (free bytes; -1 unknown) must have room
// for what is moved, held twice until the shrink lets go of where it was.
func shrinkProblem(want, used, least, moved, free int64) error {
	switch {
	case used > want*9/10:
		return fmt.Errorf("its home and /tmp hold %s, too much for %s: delete some first, or give it more", gib(used), gib(want))
	case least > want:
		return fmt.Errorf("its home and /tmp hold %s, and resize2fs makes it no smaller than %s: give it that or more", gib(used), gib(least))
	case free >= 0 && moved+shrinkRoom > free:
		return fmt.Errorf("shrinking it moves about %s inside its volume before letting go of where it was, and the Mac has %s free: free some first", gib(moved), gib(free))
	}
	return nil
}
