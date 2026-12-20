package daemon

import (
	"context"
	"time"
)

// A krun VM's clock stands still while the Mac sleeps, and wakes as far
// behind as the Mac slept: what the agents in it stamp (their messages,
// commits, logs) is that far in the past. Once a minute, and at the
// daemon's start, psps sets each running krun isolation's clock to the
// Mac's when they are more than a second apart, and logs it.

const clocksEvery = time.Minute

// RunClocks keeps the isolations' clocks, until the daemon stops.
func (m *Manager) RunClocks() {
	failed := map[string]string{}
	m.clocksTick(failed)
	t := time.NewTicker(clocksEvery)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
			m.clocksTick(failed)
		}
	}
}

// clocksTick sets each isolation's clock once. failed holds the last error
// of each that had one, so that one that keeps failing is logged once.
func (m *Manager) clocksTick(failed map[string]string) {
	isos, err := m.store.Isolations()
	if err != nil {
		m.log.Printf("clocks: %v", err)
		return
	}
	for _, iso := range isos {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		off, err := m.cli.SyncClock(ctx, iso.Container)
		cancel()
		if err != nil {
			if failed[iso.ID] != err.Error() {
				failed[iso.ID] = err.Error()
				m.log.Printf("isolation %s: setting its clock: %v", iso.Name, err)
			}
			continue
		}
		delete(failed, iso.ID)
		switch {
		case off < -time.Second:
			m.log.Printf("isolation %s: clock set, it was %s behind", iso.Name, (-off).Round(time.Second))
		case off > time.Second:
			m.log.Printf("isolation %s: clock set, it was %s ahead", iso.Name, off.Round(time.Second))
		}
	}
}
