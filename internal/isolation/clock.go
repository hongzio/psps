package isolation

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/hongzio/psps/internal/vmexec"
)

// SyncClock sets a krun isolation's clock to the Mac's when the two are
// more than vmexec.ClockSlack apart, and says how far ahead of the Mac's it
// was. A VM's clock stands still while the Mac sleeps, and wakes as far
// behind as the Mac slept. Container's VMs, and a krun VM that is not
// running, are left: it says 0.
func (c CLI) SyncClock(ctx context.Context, name string) (time.Duration, error) {
	if !IsKrun(name) || !c.Krun.running(name) {
		return 0, nil
	}
	off, err := vmexec.SetClock(c.Krun.execSocket(name), 5*time.Second)
	if !errors.Is(err, vmexec.ErrNoClock) {
		return off, err
	}
	// A shim from before Request.Clock: date(1), as root, until the
	// isolation's upgrade.
	out, err := c.RunAsRoot(ctx, name, "date", "-u", "+%s")
	if err != nil {
		return 0, err
	}
	vm, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("the VM's clock: %q", out)
	}
	off = time.Duration(vm-time.Now().Unix()) * time.Second
	if off.Abs() <= vmexec.ClockSlack {
		return off, nil
	}
	_, err = c.RunAsRoot(ctx, name, "date", "-u", "-s", "@"+strconv.FormatInt(time.Now().Unix(), 10))
	return off, err
}
