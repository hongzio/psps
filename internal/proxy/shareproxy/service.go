// Package shareproxy is share: a folder of the Mac's in the isolation, at
// /shared/<env>. It is not a proxy either. container mounts the folder into
// the VM (virtiofs), so there is no port and nothing in between: an agent
// reads and, when the env says so, writes the Mac's files directly.
//
// That is a hole in the isolation, and it is drawn to be a small one:
//
//   - read-only unless the env says read_write. A read-only mount is
//     refused by the VM's kernel (measured: "Read-only file system").
//   - a writable share gives agents the Mac user's own authority over that
//     folder. The VM does not enforce file permissions there (measured: an
//     agent overwrote a 0600 file and planted an executable git hook), and
//     on the Mac everything is the user's. What runs from that folder on
//     the Mac (hooks, scripts, a Makefile) is then the agents' to write.
//   - only a folder inside the home folder, and never the home folder, a
//     dot folder of it (ssh, aws and psps's own keys live there), Library,
//     or psps's own directories. Desktop, Documents and Downloads are
//     refused too: macOS keeps the container runtime out of them, and the
//     VM would not start (measured: "Operation not permitted").
//   - or a folder on another disk, mounted under /Volumes (an external
//     drive's, all of it or a folder of it), known by the disk's volume
//     UUID: another disk of the same name mounts at the same path, and is
//     not the one that was shared. A Time Machine disk is never shared (it
//     holds copies of the home folder, keys included), nor a hidden volume
//     or one with no UUID (a network share). Only a krun isolation is given
//     one: Apple's container has not been tried with such a disk.
//
// The folder is checked again whenever a container is started with it: one
// that has gone, has been replaced by a link elsewhere, or is on another
// disk now, is left out.
//
// container mounts a folder only when it starts a container, so turning a
// share on or off, or changing its folder, replaces the isolation's
// container (proxy.Mounter): its volumes are kept, and running agents end
// and start again on their next message.
package shareproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/paths"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

const Name = "share"

// Env is one shared folder.
type Env struct {
	Path      string `json:"path"`
	ReadWrite bool   `json:"read_write"`
	// VolumeUUID is the disk's a folder under /Volumes is on, as it was
	// when the env was defined; set by Normalize, never by hand.
	VolumeUUID string `json:"volume_uuid,omitempty"`
}

// Service is share. Home, Protected and Volumes are what a folder is
// checked against; empty, they are the user's home folder, psps's own
// directories and /Volumes. Volume says which disk a folder is on; nil
// asks the Mac. Checks, if set, are the reads of a disk under way, which
// the operator sees and can skip (readDisk); the daemon's own.
type Service struct {
	Home      string
	Protected []string
	Volumes   string
	Volume    func(dir string) (Volume, error)
	Checks    *Checks
}

// WithChecks is s reading disks through c.
func (s Service) WithChecks(c *Checks) Service {
	s.Checks = c
	return s
}

// Volume is the disk a folder is on: where it is mounted, its filesystem,
// its volume UUID ("" if it has none), whether Time Machine backs up to it,
// whether macOS hides it from the Finder (Recovery, a system volume), and
// whether its files can be opened by their IDs (/.vol/DEV/INODE), as
// libkrun's virtiofs opens them: exFAT's, for one, cannot.
type Volume struct {
	Mount       string
	FS          string
	UUID        string
	TimeMachine bool
	Hidden      bool
	FileIDs     bool
}

func (Service) Name() string { return Name }
func (Service) Ports() []int { return nil }
func (Service) Summary() string {
	return "a folder of the Mac's in the isolation at /shared/NAME, read-only unless --read-write; turning it on or off restarts the isolation"
}

func (Service) Fields() []proxy.Field {
	return []proxy.Field{
		{Key: "path", Kind: proxy.String, Flag: "path", Metavar: "DIR", Path: true,
			Help: "the Mac's folder: inside your home folder, not a dot folder, Library, Desktop, Documents or Downloads; or on a disk under /Volumes, for krun isolations (required)"},
		{Key: "read_write", Kind: proxy.Bool, Flag: "read-write", Neg: "read-only",
			Help: "let agents change and delete what is in it, as you (default read-only)"},
	}
}

func (Service) Settings() []proxy.Field                { return nil }
func (Service) NormalizeSettings(map[string]any) error { return nil }

func (s Service) Normalize(name string, env map[string]any) ([]string, error) {
	path, vol, err := s.resolve(proxy.StringOr(env, "path", ""))
	if err != nil {
		return nil, err
	}
	rw, _ := env["read_write"].(bool)
	env["path"], env["read_write"] = path, rw
	delete(env, "volume_uuid")
	var warnings []string
	if vol.Mount != "" {
		env["volume_uuid"] = vol.UUID
		warnings = append(warnings, fmt.Sprintf("%s is on the disk at %s (volume UUID %s): only a krun isolation is given it, "+
			"and only while that disk is the one mounted there", path, vol.Mount, vol.UUID))
	}
	if rw {
		warnings = append(warnings, fmt.Sprintf("%s is shared read-write: agents in an isolation that has it can change and delete anything in it, as you, "+
			"and what they put there (a git hook, a script) runs on this Mac when something there runs it", path))
	}
	return warnings, nil
}

func (s Service) home() string {
	h := s.Home
	if h == "" {
		h, _ = os.UserHomeDir()
	}
	return real(h)
}

func (s Service) volumes() string {
	if s.Volumes == "" {
		return "/Volumes"
	}
	return filepath.Clean(s.Volumes)
}

func (s Service) volume(dir string) (Volume, error) {
	if s.Volume != nil {
		return s.Volume(dir)
	}
	return macVolume(dir)
}

func (s Service) protected() []string {
	l := s.Protected
	if l == nil {
		p := paths.Default()
		l = []string{p.Config, p.Data, p.State}
	}
	out := make([]string, 0, len(l))
	for _, p := range l {
		out = append(out, real(p))
	}
	return out
}

// real is a path with its links followed, as far as it exists.
func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// resolve is the folder a path names, links followed, and the disk it is
// on when that is one under /Volumes (a zero Volume otherwise), or why it
// cannot be shared.
func (s Service) resolve(p string) (string, Volume, error) {
	r, vol, err := s.locate(p)
	if err != nil {
		return "", Volume{}, err
	}
	return r, vol, s.notPsps(r)
}

// locate is resolve but for psps's own directories: where a folder is, and
// whether it could be shared from there.
func (s Service) locate(p string) (string, Volume, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", Volume{}, proxy.Deny("--path is required: the Mac's folder to share")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = filepath.Join(s.home(), p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", Volume{}, proxy.Deny("%q is not an absolute path", p)
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", Volume{}, proxy.Deny("%s does not exist", p)
		}
		return "", Volume{}, proxy.Deny("%s: %v", p, err)
	}
	if fi, err := os.Stat(r); err != nil || !fi.IsDir() {
		return "", Volume{}, proxy.Deny("%s is not a folder", p)
	}
	if strings.Contains(r, ",") {
		return "", Volume{}, proxy.Deny("%s has a comma in it, which container's --mount cannot carry", r)
	}
	vol, err := s.allowed(r)
	return r, vol, err
}

// allowed refuses a folder that is never shared for where it is, and says
// which disk under /Volumes one is on. The Mac's disk is case-insensitive,
// so names are compared that way.
func (s Service) allowed(r string) (Volume, error) {
	home, vols := s.home(), s.volumes()
	var vol Volume
	switch {
	case insideFold(r, home):
		if err := s.inHome(r, home); err != nil {
			return Volume{}, err
		}
	case insideFold(r, vols) && !strings.EqualFold(r, vols):
		v, err := s.onVolume(r, vols)
		if err != nil {
			return Volume{}, err
		}
		vol = v
	default:
		return Volume{}, proxy.Deny("%s is not inside your home folder (%s) or on a disk under %s: only a folder in one of those is shared", r, home, vols)
	}
	return vol, nil
}

// inPsps is whether r is one of psps's own directories or in one.
func (s Service) inPsps(r string) bool {
	for _, p := range s.protected() {
		if insideFold(r, p) {
			return true
		}
	}
	return false
}

// notPsps refuses a folder that holds or is in one of psps's own
// directories.
func (s Service) notPsps(r string) error {
	low := strings.ToLower(r)
	for _, p := range s.protected() {
		lp := strings.ToLower(p)
		if inside(low, lp) || inside(lp, low) {
			return proxy.Deny("%s holds or is in psps's own %s, with its credentials and the daemon's state, and is never shared", r, p)
		}
	}
	return nil
}

// leads is whether dir is on the way to a folder that is shared: the home
// folder or /Volumes, or a folder above them.
func (s Service) leads(dir string) bool {
	return insideFold(s.home(), dir) || insideFold(s.volumes(), dir)
}

// OfferFolders says which folders in parent a form completing path offers:
// the ones share takes, and the ones on the way to them (/, /Users, the
// home folder, /Volumes, a folder that holds one of psps's own). In a
// folder that is never shared it offers none, and says why. A folder in a
// shared disk's is offered as long as it stays on that disk, which is
// asked of the disk once, not of every folder.
func (s Service) OfferFolders(field, parent string) (func(string) bool, error) {
	if field != "path" {
		return nil, proxy.Deny("share has no folder field %q", field)
	}
	parent = filepath.Clean(parent)
	r, vol, err := s.locate(parent)
	if err == nil && s.inPsps(r) {
		err = s.notPsps(r)
	}
	switch {
	case err == nil && vol.Mount != "":
		return func(dir string) bool {
			d, err := filepath.EvalSymlinks(dir)
			return err == nil && insideFold(d, vol.Mount) && !s.inPsps(d)
		}, nil
	case err == nil, s.leads(parent):
		return func(dir string) bool {
			if s.leads(dir) {
				return true
			}
			r, _, err := s.locate(dir)
			return err == nil && !s.inPsps(r)
		}, nil
	}
	return nil, err
}

// inHome refuses a folder of the home folder that is never shared.
func (s Service) inHome(r, home string) error {
	rel, err := filepath.Rel(strings.ToLower(home), strings.ToLower(r))
	switch {
	case err != nil:
		return proxy.Deny("%s: %v", r, err)
	case rel == ".":
		return proxy.Deny("your home folder itself is never shared: it holds your keys and credentials; share a folder in it")
	}
	first := strings.Split(rel, "/")[0]
	switch {
	case strings.HasPrefix(first, "."):
		return proxy.Deny("%s is in ~/%s: the dot folders of your home hold configuration and credentials (ssh, aws, psps's own), and are never shared", r, first)
	case first == "library":
		return proxy.Deny("%s is in ~/Library, which holds apps' data, keychains and iCloud Drive, and is never shared", r)
	case first == "desktop", first == "documents", first == "downloads":
		return proxy.Deny("macOS keeps the container runtime out of %s (privacy protection: the VM does not start, \"Operation not permitted\"); share a folder outside Desktop, Documents and Downloads", r)
	}
	return nil
}

// onVolume is the disk under vols a folder there is on, or why it is not
// shared: a folder made there on the Mac's own disk, a hidden volume, a
// Time Machine disk, or one that cannot be told from another disk of the
// same name.
func (s Service) onVolume(r, vols string) (Volume, error) {
	d, err := s.readDisk(r, vols)
	if err != nil {
		return Volume{}, err
	}
	v := d.vol
	if d.err != nil {
		return Volume{}, proxy.Deny("%s: which disk it is on cannot be told: %v", r, d.err)
	}
	if !insideFold(v.Mount, vols) || strings.EqualFold(v.Mount, vols) {
		return Volume{}, proxy.Deny("%s is a folder of this Mac's own disk (%s), not of a disk mounted under %s; from this Mac's disk only a folder in your home folder is shared", r, v.Mount, vols)
	}
	if hiddenVolume(v, vols) {
		return Volume{}, proxy.Deny("%s is on %s, a volume macOS hides (its Recovery volume, Time Machine's backups), and is never shared", r, v.Mount)
	}
	if v.TimeMachine || d.backup {
		return Volume{}, proxy.Deny("%s is on %s, a Time Machine backup disk: it holds copies of your home folder, keys and credentials included, and is never shared", r, v.Mount)
	}
	if v.UUID == "" {
		return Volume{}, proxy.Deny("%s is on %s, which has no volume UUID (a network share, or a disk diskutil does not know): "+
			"another disk of the same name would mount at the same path, and psps shares no disk it cannot tell from that", r, v.Mount)
	}
	if !v.FileIDs {
		return Volume{}, proxy.Deny("%s is on %s (%s): krun's VM opens a shared folder's files by their IDs (/.vol), which %s does not give, "+
			"and would see nothing there; share a folder of an APFS or Mac OS Extended disk", r, v.Mount, v.FS, v.FS)
	}
	return v, nil
}

// hiddenVolume is whether v, a disk under vols, is one macOS hides.
func hiddenVolume(v Volume, vols string) bool {
	name := strings.Split(strings.TrimPrefix(v.Mount[len(vols):], "/"), "/")[0]
	return strings.HasPrefix(name, ".") || v.Hidden
}

// disk is what reading the disk a folder is on tells: which disk it is (or
// why that cannot be told), and whether it holds Time Machine's backups.
type disk struct {
	vol    Volume
	err    error
	backup bool
}

// readDisk reads the disk r is on. Of a disk under vols that could be
// shared, it reads the top, which is what macOS may hold until someone
// answers on the Mac whether psps may (a removable volume's files), and a
// disk that stopped answering holds for good. With Checks, that read is one
// check per folder however many ask, waited on with no time limit until it
// ends or the operator skips it; without, each reads on its own.
func (s Service) readDisk(r, vols string) (disk, error) {
	read := func() disk {
		v, err := s.volume(r)
		if err != nil {
			return disk{err: err}
		}
		d := disk{vol: v}
		if insideFold(v.Mount, vols) && !strings.EqualFold(v.Mount, vols) && !hiddenVolume(v, vols) && !v.TimeMachine {
			d.backup = backupDisk(v.Mount)
		}
		return d
	}
	if s.Checks == nil {
		return read(), nil
	}
	return s.Checks.run(r, read)
}

// tmFolder is a folder Time Machine keeps at the top of an APFS backup
// disk, one per backup.
var tmFolder = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}-\d{6}\.(backup|previous|inprogress|interrupted)$`)

// backupDisk is whether the disk at mount holds Time Machine's backups, by
// the folders Time Machine keeps at its top, so that a disk it no longer
// backs up to is known too.
func backupDisk(mount string) bool {
	entries, _ := os.ReadDir(mount)
	for _, e := range entries {
		if e.Name() == "Backups.backupdb" || tmFolder.MatchString(e.Name()) {
			return true
		}
	}
	return false
}

func insideFold(p, dir string) bool { return inside(strings.ToLower(p), strings.ToLower(dir)) }

// inside is whether p is dir or in it; everything is in /.
func inside(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// Mounts are the exposed envs' folders, each at /shared/<env>, checked as
// they are now.
func (s Service) Mounts(v proxy.View) (mounts []isolation.Mount, missing []string) {
	for _, name := range v.Exposure.Envs {
		var e Env
		if err := v.Decode(name, &e); err != nil {
			missing = append(missing, name+" ("+err.Error()+")")
			continue
		}
		r, vol, err := s.resolve(e.Path)
		switch {
		case err != nil:
			missing = append(missing, name+" ("+err.Error()+")")
			continue
		case r != e.Path:
			missing = append(missing, fmt.Sprintf("%s (%s is a link to %s now, not the folder it was shared as)", name, e.Path, r))
			continue
		case vol.UUID != e.VolumeUUID:
			missing = append(missing, fmt.Sprintf("%s (%s)", name, otherDisk(vol)))
			continue
		case vol.Mount != "" && v.Runtime != isolation.RuntimeKrun:
			missing = append(missing, fmt.Sprintf("%s (%s is on a disk under %s, which only a krun isolation is given)", name, e.Path, s.volumes()))
			continue
		}
		mounts = append(mounts, isolation.Mount{Source: e.Path, Target: isolation.SharedRoot + "/" + name, ReadOnly: !e.ReadWrite})
	}
	for _, name := range v.Missing {
		missing = append(missing, name+" (no such share env)")
	}
	return mounts, missing
}

// TokenKeys: none; nothing answers a request.
func (Service) TokenKeys(store.Exposure) []string { return nil }

// Workspace is the skill, which says what each folder is.
func (s Service) Workspace(v proxy.View) (proxy.Workspace, error) {
	mounts, missing := s.Mounts(v)
	return proxy.Workspace{Files: proxy.SkillFiles(Name, skillBody(mounts, missing))}, nil
}

func (Service) Managed() []string { return proxy.SkillDirs(Name) }

func (s Service) Check(_ context.Context, name string, cfg json.RawMessage, _ *creds.Store) (string, error) {
	var e Env
	if err := json.Unmarshal(cfg, &e); err != nil {
		return "", err
	}
	r, vol, err := s.resolve(e.Path)
	if err != nil {
		return "", err
	}
	if r != e.Path {
		return "", proxy.Deny("%s is a link to %s now, not the folder it was shared as; define the env again to share that", e.Path, r)
	}
	if vol.UUID != e.VolumeUUID {
		return "", proxy.Deny("%s; define the env again to share this one", otherDisk(vol))
	}
	entries, err := os.ReadDir(r)
	if err != nil {
		return "", err
	}
	mode := "read-only"
	if e.ReadWrite {
		mode = "read-write"
	}
	out := fmt.Sprintf("%s: a folder of %d entr%s, shared %s at %s/%s", r, len(entries), map[bool]string{true: "y", false: "ies"}[len(entries) == 1], mode, isolation.SharedRoot, name)
	if vol.Mount != "" {
		out += fmt.Sprintf(", on the disk at %s (volume UUID %s), with krun isolations only", vol.Mount, vol.UUID)
	}
	return out, nil
}

// otherDisk says that a shared folder's path is on another disk than the
// one it was shared from, as when another disk of the same name is mounted
// where that one was.
func otherDisk(vol Volume) string {
	if vol.Mount == "" {
		return "it is on this Mac's own disk now, not on the disk it was shared from"
	}
	return fmt.Sprintf("the disk at %s (volume UUID %s) is not the one it was shared from", vol.Mount, vol.UUID)
}

// Refusals: none it makes itself; `psps iso verify` measures the mounts.
func (Service) Refusals(proxy.View) []proxy.Refusal { return nil }

func (Service) New(proxy.Host) proxy.Instance { return noInstance{} }

type noInstance struct{}

func (noInstance) Serve(port int, l net.Listener) error {
	l.Close()
	return fmt.Errorf("share: no service on port %d", port)
}
