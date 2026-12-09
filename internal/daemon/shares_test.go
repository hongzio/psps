package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/shareproxy"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// shareEnv is the test isolation with share as its one service, over a
// home folder of its own.
func shareEnv(t *testing.T) (*testEnv, *Manager, string) {
	t.Helper()
	e := newTestEnv(t)
	m, stop := e.daemon()
	t.Cleanup(stop)
	home, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"notes", "out", "denied"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	m.SetProxies(proxy.NewRegistry(shareproxy.Service{Home: home, Protected: []string{}}), creds.TestStore(filepath.Join(t.TempDir(), "credentials")))
	return e, m, home
}

func (e *testEnv) mounted() []isolation.Mount {
	e.fc.mu.Lock()
	defer e.fc.mu.Unlock()
	return e.fc.shares[testCtr]
}

// gone removes the container under the daemon, which notices on its next
// look rather than from its last good one.
func (e *testEnv) gone(m *Manager) {
	e.fc.Remove(context.Background(), testCtr)
	os.RemoveAll(filepath.Join(e.fc.base, testCtr))
	e.fc.mu.Lock()
	delete(e.fc.shares, testCtr)
	e.fc.mu.Unlock()
	st := m.isoLock(testIsoID)
	st.mu.Lock()
	st.healthy = time.Time{}
	st.mu.Unlock()
}

func (e *testEnv) creates() int {
	e.fc.mu.Lock()
	defer e.fc.mu.Unlock()
	return len(e.fc.created)
}

func TestAShareIsMountedByReplacingTheContainer(t *testing.T) {
	e, m, home := shareEnv(t)
	ctx := context.Background()
	notes := filepath.Join(home, "notes")
	if _, err := m.PutEnv(ctx, "share", "notes", proxy.Patch{Set: map[string]any{"path": notes}}, true); err != nil {
		t.Fatal(err)
	}
	if e.creates() != 0 {
		t.Fatal("defining a share touched a container")
	}
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.mounted(); len(got) != 1 || got[0] != (isolation.Mount{Source: notes, Target: "/shared/notes", ReadOnly: true}) {
		t.Fatalf("mounted %+v", got)
	}
	// The skill says what the folder is.
	req, _ := e.fc.lastSync()
	var skill string
	for _, f := range req.Files {
		if strings.HasSuffix(f.Path, "psps-share/SKILL.md") {
			skill = f.Content
		}
	}
	if !strings.Contains(skill, "/shared/notes is the Mac's "+notes+", read-only") {
		t.Fatalf("skill:\n%s", skill)
	}
	// Exposed as it already is: the container stays.
	n := e.creates()
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes"}}); err != nil || e.creates() != n {
		t.Fatalf("an unchanged share replaced the container: %v", err)
	}

	// Verify measures it from inside, read-only as shared.
	v, err := m.Verify(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if cs := checkNamed(v, "no Mac directory mounted but its shares"); len(cs) != 1 || !cs[0].OK || cs[0].Got != "/shared/notes (read-only)" {
		t.Fatalf("verify: %+v", cs)
	}
	if cs := checkNamed(v, "its shares are mounted"); len(cs) != 1 || !cs[0].OK {
		t.Fatalf("verify: %+v", cs)
	}

	// Made writable: the env edit replaces it, and says what that means.
	env, err := m.PutEnv(ctx, "share", "notes", proxy.Patch{Set: map[string]any{"read_write": true}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "read-write") {
		t.Fatalf("warnings %v", env.Warnings)
	}
	if got := e.mounted(); len(got) != 1 || got[0].ReadOnly {
		t.Fatalf("after read-write: %+v", got)
	}

	// Off: replaced without it.
	if err := m.Unexpose(ctx, "dev", "share"); err != nil {
		t.Fatal(err)
	}
	if got := e.mounted(); len(got) != 0 {
		t.Fatalf("after unexpose: %+v", got)
	}
	v, _ = m.Verify(ctx, "dev")
	if cs := checkNamed(v, "no Mac directory mounted in the isolation"); len(cs) != 1 || !cs[0].OK {
		t.Fatalf("verify without shares: %+v", cs)
	}
}

// A share the container will not start with (macOS keeping the runtime
// out of it) is not exposed: the container comes back with what it had.
func TestAShareTheContainerRefusesIsTakenBack(t *testing.T) {
	e, m, home := shareEnv(t)
	ctx := context.Background()
	for _, n := range []string{"notes", "denied"} {
		if _, err := m.PutEnv(ctx, "share", n, proxy.Patch{Set: map[string]any{"path": filepath.Join(home, n)}}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes"}}); err != nil {
		t.Fatal(err)
	}
	e.fc.mu.Lock()
	e.fc.refuseShare = filepath.Join(home, "denied")
	e.fc.mu.Unlock()
	_, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes", "denied"}})
	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") || !strings.Contains(err.Error(), "back with the folders it had") {
		t.Fatalf("%v", err)
	}
	if got := e.mounted(); len(got) != 1 || got[0].Target != "/shared/notes" {
		t.Fatalf("mounted %+v", got)
	}
	if x, _ := e.st.Exposure(testIsoID, "share"); strings.Join(x.Envs, ",") != "notes" {
		t.Fatalf("the exposure kept what does not run: %v", x.Envs)
	}
}

// A container that is gone comes back with its shares, without one whose
// folder has gone, and without them all if it will not start with them.
func TestARecreatedContainerHasItsShares(t *testing.T) {
	e, m, home := shareEnv(t)
	ctx := context.Background()
	for _, n := range []string{"notes", "out"} {
		if _, err := m.PutEnv(ctx, "share", n, proxy.Patch{Set: map[string]any{"path": filepath.Join(home, n)}}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes", "out"}}); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(home, "out"))
	e.gone(m)
	if _, err := m.ensureIsolation(ctx, testIsoID); err != nil {
		t.Fatal(err)
	}
	if got := e.mounted(); len(got) != 1 || got[0].Target != "/shared/notes" {
		t.Fatalf("mounted %+v", got)
	}
	v, _ := m.Verify(ctx, "dev")
	if cs := checkNamed(v, "its shares are mounted"); len(cs) != 1 || cs[0].OK || !strings.Contains(cs[0].Got, "out (") {
		t.Fatalf("verify: %+v", cs)
	}

	e.fc.mu.Lock()
	e.fc.refuseShare = filepath.Join(home, "notes")
	e.fc.mu.Unlock()
	e.gone(m)
	if _, err := m.ensureIsolation(ctx, testIsoID); err != nil {
		t.Fatal(err)
	}
	if got := e.mounted(); len(got) != 0 {
		t.Fatalf("mounted %+v", got)
	}
	v, _ = m.Verify(ctx, "dev")
	if cs := checkNamed(v, "its shares are mounted"); len(cs) != 1 || cs[0].OK || cs[0].Got != "not mounted" {
		t.Fatalf("verify: %+v", cs)
	}
}

// What the isolation sees is measured against its shares: a writable mount
// where the share is read-only, or a folder no share names, is a breach.
func TestVerifyFailsAMountItsSharesDoNotName(t *testing.T) {
	e, m, home := shareEnv(t)
	ctx := context.Background()
	if _, err := m.PutEnv(ctx, "share", "notes", proxy.Patch{Set: map[string]any{"path": filepath.Join(home, "notes")}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes"}}); err != nil {
		t.Fatal(err)
	}
	e.fc.mu.Lock()
	e.fc.mounts = "/dev/vdb / ext4 rw 0 0\nvirtiofs /shared/notes virtiofs rw,relatime 0 0\nvirtiofs /mnt/mac virtiofs rw 0 0"
	e.fc.mu.Unlock()
	v, err := m.Verify(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	cs := checkNamed(v, "no Mac directory mounted but its shares")
	if len(cs) != 1 || cs[0].OK || cs[0].Severity != api.SevIsolation || cs[0].Got != "/shared/notes is writable, shared read-only, /mnt/mac (virtiofs)" {
		t.Fatalf("%+v", cs)
	}
	if v.ExitCode() != api.VerifyIsolation {
		t.Fatalf("exit code %d", v.ExitCode())
	}
}

// A share whose folder goes while the container runs (a disk ejected) is
// still mounted, by psps: that is a share left out, not a breach.
func TestVerifyTellsAShareWhoseFolderWentFromABreach(t *testing.T) {
	e, m, home := shareEnv(t)
	ctx := context.Background()
	notes := filepath.Join(home, "notes")
	if _, err := m.PutEnv(ctx, "share", "notes", proxy.Patch{Set: map[string]any{"path": notes}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Expose(ctx, "dev", "share", api.Expose{Envs: []string{"notes"}}); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(notes)
	e.fc.mu.Lock()
	e.fc.mounts = "/dev/vdb / ext4 rw 0 0\nshare0 /shared/notes virtiofs ro,relatime 0 0"
	e.fc.mu.Unlock()
	v, err := m.Verify(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if cs := checkNamed(v, "no Mac directory mounted but its shares"); len(cs) != 0 {
		t.Fatalf("%+v", cs) // none is wanted now, so the check is named the other way
	}
	cs := checkNamed(v, "no Mac directory mounted in the isolation")
	if len(cs) != 1 || !cs[0].OK || cs[0].Got != "/shared/notes (left out since it started)" {
		t.Fatalf("%+v", cs)
	}
	cs = checkNamed(v, "its shares are mounted")
	if len(cs) != 1 || cs[0].OK || cs[0].Severity != api.SevConfig || !strings.Contains(cs[0].Got, "does not exist") {
		t.Fatalf("%+v", cs)
	}
	if v.ExitCode() == api.VerifyIsolation {
		t.Fatal("a share whose folder went is counted a breach")
	}

	// Mounted writable where it was started read-only: a breach still.
	e.fc.mu.Lock()
	e.fc.mounts = "/dev/vdb / ext4 rw 0 0\nshare0 /shared/notes virtiofs rw,relatime 0 0"
	e.fc.mu.Unlock()
	v, _ = m.Verify(ctx, "dev")
	if cs := checkNamed(v, "no Mac directory mounted in the isolation"); len(cs) != 1 || cs[0].OK || cs[0].Severity != api.SevIsolation {
		t.Fatalf("%+v", cs)
	}
}

// A krun isolation whose image predates agents writing its shares says so,
// and how to change that.
func TestVerifySaysWhenAgentsCannotWriteAKrunShare(t *testing.T) {
	krunIso := store.Isolation{Name: "dev", Container: isolation.KrunName("i1dev")}
	rw := []isolation.Mount{{Target: "/shared/ro", ReadOnly: true}, {Target: "/shared/out"}}
	c, ok := sharesWritable(krunIso, rw, "7")
	if !ok || c.OK || c.Severity != api.SevConfig || c.Expected != "/shared/out" || !strings.Contains(c.Detail, "psps iso upgrade dev") {
		t.Fatalf("old shim: %+v %v", c, ok)
	}
	for _, shim := range []string{shimproto.SharesVersion, ""} {
		if c, ok := sharesWritable(krunIso, rw, shim); !ok || !c.OK {
			t.Fatalf("shim %q: %+v %v", shim, c, ok)
		}
	}
	if _, ok := sharesWritable(krunIso, rw[:1], "7"); ok {
		t.Fatal("checked with no writable share")
	}
	if _, ok := sharesWritable(store.Isolation{Name: "dev", Container: testCtr}, rw, "7"); ok {
		t.Fatal("checked an isolation of Apple's container")
	}
}

// A share's folder field completes the Mac's folders it would take; in one
// it never takes, it says why instead.
func TestAShareFolderCompletesOnlyWhatIsShared(t *testing.T) {
	_, m, home := shareEnv(t)
	for _, d := range []string{"Library/x", "Documents", ".secret", "notes/sub"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	ds, err := m.ServiceDirs("share", "path", home+"/")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{home + "/denied/", home + "/notes/", home + "/out/"}
	if strings.Join(ds.Dirs, " ") != strings.Join(want, " ") {
		t.Fatalf("%v", ds.Dirs)
	}
	if ds, err = m.ServiceDirs("share", "path", home+"/notes/s"); err != nil || len(ds.Dirs) != 1 || ds.Dirs[0] != home+"/notes/sub/" {
		t.Fatalf("%v %v", ds.Dirs, err)
	}
	if _, err := m.ServiceDirs("share", "path", home+"/Library/"); !badRequestErr(err) || !strings.Contains(err.Error(), "~/Library") {
		t.Fatalf("in Library: %v", err)
	}
	if _, err := m.ServiceDirs("share", "read_write", home+"/"); !badRequestErr(err) {
		t.Fatalf("not a folder field: %v", err)
	}
	if _, err := m.ServiceDirs("nope", "path", home+"/"); !badRequestErr(err) {
		t.Fatalf("no such service: %v", err)
	}
}
