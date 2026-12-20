package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A clock set is logged with how far off it was; one that cannot be set,
// once while it keeps failing.
func TestClocksLogWhatTheyDo(t *testing.T) {
	e := newTestEnv(t)
	m, stop := e.daemon()
	defer stop()
	set := func(off time.Duration, err error) {
		e.fc.mu.Lock()
		e.fc.clockOff, e.fc.clockErr = off, err
		e.fc.mu.Unlock()
	}
	failed := map[string]string{}

	set(-21*time.Hour, nil)
	m.clocksTick(failed)
	if !strings.Contains(e.logged(), "isolation dev: clock set, it was 21h0m0s behind") {
		t.Fatal(e.logged())
	}

	set(0, errors.New("no answer"))
	m.clocksTick(failed)
	m.clocksTick(failed)
	if n := strings.Count(e.logged(), "isolation dev: setting its clock: no answer"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, e.logged())
	}

	before := len(e.logged())
	set(300*time.Millisecond, nil)
	m.clocksTick(failed)
	if got := e.logged()[before:]; strings.Contains(got, "isolation dev:") {
		t.Fatalf("logged %q for a clock within a second", got)
	}
}
