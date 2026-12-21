package shareproxy

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

// A shared folder's disk is read to tell which disk it is (readDisk), and
// that read can wait on someone: macOS holds a read of a removable volume
// until it is answered on the Mac whether psps may, which a build of psps it
// has not seen is asked again, and a disk that stopped answering holds it
// for good. Whatever needs the folder waits with it (an isolation's files,
// its VM's mounts) under its isolation's lock: there is no time limit, since
// the answer is the operator's to give. A read still under way after
// PendingAfter is shown, to be answered on the Mac or skipped: then what
// waits goes on without the folder, until the read ends.

// PendingAfter is how long a read runs before it is shown; tests shorten it.
var PendingAfter = 2 * time.Second

// Check is a read of a folder's disk under way, as shown.
type Check struct {
	ID      string
	Dir     string
	Since   time.Time
	Skipped bool
}

// Checks are the reads of disks under way, one per folder however many ask
// for it. Waiting is told of one once it has run PendingAfter, and Ended of
// one that ended after it was shown or skipped; either may be nil. They are
// called with no lock held.
type Checks struct {
	Waiting func(Check)
	Ended   func(Check)

	mu    sync.Mutex
	n     int
	byDir map[string]*check
}

type check struct {
	Check
	shown bool
	ended bool
	d     disk
	done  chan struct{}
	skip  chan struct{}
}

// SkippedError is a folder whose disk was not checked: its check was
// skipped while it waited, and the folder is shared again once it ends.
type SkippedError struct{ Dir string }

func (e SkippedError) Error() string {
	return fmt.Sprintf("the check of its disk was skipped while it waited on the Mac; %s is shared again once that check ends", e.Dir)
}

// run is read's answer for dir, from the read under way for it or a new
// one; or SkippedError, if it is skipped before it ends.
func (c *Checks) run(dir string, read func() disk) (disk, error) {
	c.mu.Lock()
	k := c.byDir[dir]
	if k == nil {
		c.n++
		k = &check{Check: Check{ID: strconv.Itoa(c.n), Dir: dir, Since: time.Now()}, done: make(chan struct{}), skip: make(chan struct{})}
		if c.byDir == nil {
			c.byDir = map[string]*check{}
		}
		c.byDir[dir] = k
		t := time.AfterFunc(PendingAfter, func() { c.shown(k) })
		go func() {
			d := read()
			t.Stop()
			c.mu.Lock()
			k.d, k.ended = d, true
			delete(c.byDir, dir)
			told, snap := k.shown || k.Skipped, k.Check
			c.mu.Unlock()
			close(k.done)
			if told && c.Ended != nil {
				c.Ended(snap)
			}
		}()
	}
	c.mu.Unlock()
	// One that ended answers, skipped or not.
	select {
	case <-k.done:
		return k.d, nil
	default:
	}
	select {
	case <-k.done:
		return k.d, nil
	case <-k.skip:
		return disk{}, SkippedError{dir}
	}
}

func (c *Checks) shown(k *check) {
	c.mu.Lock()
	if k.ended {
		c.mu.Unlock()
		return
	}
	k.shown = true
	snap := k.Check
	c.mu.Unlock()
	if c.Waiting != nil {
		c.Waiting(snap)
	}
}

// List is the reads under way that are shown: those that have run
// PendingAfter, and those skipped. The oldest come first.
func (c *Checks) List() []Check {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Check
	for _, k := range c.byDir {
		if k.shown || k.Skipped {
			out = append(out, k.Check)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// Skip has what waits on the read id go on without its folder, and what
// asks for it until the read ends get SkippedError at once.
func (c *Checks) Skip(id string) (Check, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range c.byDir {
		if k.ID != id {
			continue
		}
		if !k.Skipped {
			k.Skipped = true
			close(k.skip)
		}
		return k.Check, nil
	}
	return Check{}, fmt.Errorf("no check %s is under way: it may have ended", id)
}
