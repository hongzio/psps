package daemon

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/proxy/shareproxy"
)

// A shared folder's disk is read to tell which disk it is, and that read
// can wait on the operator: macOS holds a read of a removable volume until
// it is answered on the Mac whether psps may (a build of psps it has not
// seen is asked again), and a disk that stopped answering holds it for good.
// What needs the folder waits with it under its isolation's lock, starting
// the isolation among them, with no time limit (shareproxy.Checks). One that
// has waited two seconds is shown (VolumeChecks: the web and psps share
// checks), to be answered on the Mac or skipped: skipped, what waits goes on
// without the folder, and once the read ends what went on is brought up to
// date.

// diskCheckWaiting is a read that has waited shareproxy.PendingAfter.
func (m *Manager) diskCheckWaiting(c shareproxy.Check) {
	m.log.Printf("share: the disk %s is on has not answered in %s; if macOS asks on this Mac whether psps may read it, answer there, "+
		"or skip the check (psps share skip %s) and what waits on it goes on without the folder until it ends",
		c.Dir, shareproxy.PendingAfter, c.ID)
	m.pokeChanges()
}

// diskCheckEnded is a read that ended after it was shown or skipped. What
// went on without the folder, skipped, is brought up to date: the
// isolations sharing it have their files (the share skill) written again,
// and one whose VM started meanwhile without the folder is said to.
func (m *Manager) diskCheckEnded(c shareproxy.Check) {
	m.pokeChanges()
	if !c.Skipped {
		return
	}
	_, ids := m.sharing(c.Dir)
	m.log.Printf("share: the check of the disk %s is on ended", c.Dir)
	if len(ids) == 0 {
		return
	}
	go func() {
		m.servicesChanged(m.ctx, ids...)
		for _, id := range ids {
			iso, err := m.store.Isolation(id)
			if err != nil {
				continue
			}
			if state, err := m.cli.State(m.ctx, iso.Container); err != nil || state != "running" {
				continue
			}
			have, err := m.cli.Mounts(m.ctx, iso.Container)
			if err != nil {
				continue
			}
			if want, _ := m.mountsFor(id); !sameMounts(have, want) {
				m.log.Printf("isolation %s: its VM has %s, its shares name %s; it is given them when it next starts anew",
					iso.Name, describeMounts(have), describeMounts(want))
			}
		}
	}()
}

// sharing is the share envs of the folder dir, and the isolations they are
// exposed to, by ID. A share's path is stored with its links followed, as
// the folder a read is of is.
func (m *Manager) sharing(dir string) (shares, isos []string) {
	envs, err := m.store.Envs(shareproxy.Name)
	if err != nil {
		return nil, nil
	}
	for _, e := range envs {
		var se shareproxy.Env
		if json.Unmarshal(e.Config, &se) != nil || se.Path != dir {
			continue
		}
		shares = append(shares, e.Name)
		ids, _ := m.store.Exposing(shareproxy.Name, e.Name)
		for _, id := range ids {
			if !slices.Contains(isos, id) {
				isos = append(isos, id)
			}
		}
	}
	return shares, isos
}

// VolumeChecks are the reads of shared folders' disks that wait, the oldest
// first.
func (m *Manager) VolumeChecks() ([]api.VolumeCheck, error) {
	out := []api.VolumeCheck{}
	for _, c := range m.disks.List() {
		out = append(out, m.volumeCheck(c))
	}
	return out, nil
}

func (m *Manager) volumeCheck(c shareproxy.Check) api.VolumeCheck {
	shares, ids := m.sharing(c.Dir)
	return api.VolumeCheck{ID: c.ID, Path: c.Dir, Since: c.Since, Skipped: c.Skipped, Shares: shares, Isolations: m.isoNames(ids)}
}

// SkipVolumeCheck has what waits on the read id go on without its folder,
// until the read ends.
func (m *Manager) SkipVolumeCheck(id string) (api.VolumeCheck, error) {
	c, err := m.disks.Skip(id)
	if err != nil {
		return api.VolumeCheck{}, httpError{http.StatusNotFound, err}
	}
	m.log.Printf("share: the check of the disk %s is on was skipped; what waits on it goes on without the folder until it ends", c.Dir)
	m.pokeChanges()
	return m.volumeCheck(c), nil
}
