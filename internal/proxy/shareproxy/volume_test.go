package shareproxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/isolation"
)

// fakeVolumes is fakeHome with a /Volumes of its own: each folder at its
// top is a disk mounted there, whose UUID is uuids[name] (a disk not in it
// has none), except Plain, a folder of the Mac's own disk.
func fakeVolumes(t *testing.T, uuids map[string]string) (Service, string) {
	t.Helper()
	s, _ := fakeHome(t)
	vols, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"T7/data/sub", "Old Backup/2024-01-02-030405.backup", "HFS Backup/Backups.backupdb", "TM Now/x", ".timemachine/x", "Net/x", "Plain/x", "STICK/x", "Recovery/x"} {
		os.MkdirAll(filepath.Join(vols, d), 0o755)
	}
	s.Volumes = vols
	s.Volume = func(dir string) (Volume, error) {
		rel, err := filepath.Rel(strings.ToLower(vols), strings.ToLower(dir))
		if err != nil || strings.HasPrefix(rel, "..") {
			return Volume{}, errors.New("not a fake disk")
		}
		name := strings.Split(rel, "/")[0]
		for n := range uuids { // statfs names the mount point as it is
			if strings.EqualFold(n, name) {
				name = n
			}
		}
		if name == "plain" {
			name = "Plain"
		}
		if name == "Plain" {
			return Volume{Mount: "/System/Volumes/Data"}, nil
		}
		return Volume{Mount: filepath.Join(vols, name), FS: map[bool]string{true: "exfat", false: "apfs"}[name == "STICK"],
			UUID: uuids[name], TimeMachine: name == "TM Now", Hidden: name == "Recovery", FileIDs: name != "STICK"}, nil
	}
	return s, vols
}

func TestAFolderOnADiskIsKnownByTheDisksUUID(t *testing.T) {
	uuids := map[string]string{"T7": "UUID-T7", "Old Backup": "U1", "HFS Backup": "U2", "TM Now": "U3", ".timemachine": "U4", "Plain": "U5", "STICK": "U6", "Recovery": "U7"}
	s, vols := fakeVolumes(t, uuids)
	for _, path := range []string{filepath.Join(vols, "T7"), filepath.Join(vols, "T7/data")} {
		env, w, err := normalize(s, map[string]any{"path": path})
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if env["volume_uuid"] != "UUID-T7" || len(w) != 1 || !strings.Contains(w[0], "only a krun isolation") {
			t.Fatalf("%s: %v %v", path, env, w)
		}
	}
	// Defined again in the home folder, it forgets the disk.
	_, home := fakeHome(t)
	s.Home = home
	env, _, err := normalize(s, map[string]any{"path": filepath.Join(home, "Projects/notes"), "volume_uuid": "UUID-T7"})
	if err != nil || env["volume_uuid"] != nil {
		t.Fatalf("%v %v", env, err)
	}

	for path, want := range map[string]string{
		vols:                                            "not inside your home folder",
		filepath.Join(vols, "Plain/x"):                  "this Mac's own disk",
		filepath.Join(vols, ".timemachine/x"):           "a volume macOS hides",
		filepath.Join(vols, "Recovery/x"):               "a volume macOS hides",
		filepath.Join(vols, "Old Backup"):               "Time Machine",
		filepath.Join(vols, "HFS Backup"):               "Time Machine",
		filepath.Join(vols, "TM Now/x"):                 "Time Machine",
		filepath.Join(vols, "Net/x"):                    "no volume UUID",
		filepath.Join(vols, "STICK/x"):                  "(exfat): krun's VM opens",
		filepath.Join(vols, "T7/nope"):                  "does not exist",
		filepath.Join(strings.ToLower(vols), "t7/data"): "", // the disk ignores case
	} {
		_, _, err := normalize(s, map[string]any{"path": path})
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", path, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", path, err, want)
		}
	}
}

func TestADiskIsMountedOnlyInAKrunIsolationAndOnlyTheOneShared(t *testing.T) {
	uuids := map[string]string{"T7": "UUID-T7"}
	s, vols := fakeVolumes(t, uuids)
	data := filepath.Join(vols, "T7/data")
	v := view(map[string]Env{"data": {Path: data, VolumeUUID: "UUID-T7"}}, "data")

	v.Runtime = isolation.RuntimeKrun
	mounts, missing := s.Mounts(v)
	if want := []isolation.Mount{{Source: data, Target: "/shared/data", ReadOnly: true}}; !reflect.DeepEqual(mounts, want) || len(missing) != 0 {
		t.Fatalf("krun: %+v %v", mounts, missing)
	}

	v.Runtime = isolation.RuntimeContainer
	mounts, missing = s.Mounts(v)
	if len(mounts) != 0 || len(missing) != 1 || !strings.Contains(missing[0], "only a krun isolation") {
		t.Fatalf("container: %+v %v", mounts, missing)
	}

	// Another disk of the same name, mounted where T7 was.
	v.Runtime = isolation.RuntimeKrun
	uuids["T7"] = "UUID-OTHER"
	mounts, missing = s.Mounts(v)
	if len(mounts) != 0 || len(missing) != 1 || !strings.Contains(missing[0], "not the one it was shared from") {
		t.Fatalf("another disk: %+v %v", mounts, missing)
	}
	cfg, _ := json.Marshal(Env{Path: data, VolumeUUID: "UUID-T7"})
	if _, err := s.Check(nil, "data", cfg, nil); err == nil || !strings.Contains(err.Error(), "not the one it was shared from") {
		t.Fatalf("check: %v", err)
	}

	// Ejected: the folder is gone.
	uuids["T7"] = "UUID-T7"
	os.RemoveAll(filepath.Join(vols, "T7"))
	if _, missing = s.Mounts(v); len(missing) != 1 || !strings.Contains(missing[0], "does not exist") {
		t.Fatalf("ejected: %v", missing)
	}
}

func TestPlistDict(t *testing.T) {
	b := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>APFSPhysicalStores</key>
	<array>
		<dict>
			<key>VolumeUUID</key>
			<string>NOT-THIS-ONE</string>
		</dict>
	</array>
	<key>Internal</key>
	<false/>
	<key>MountPoint</key>
	<string>/Volumes/T7</string>
	<key>Size</key>
	<integer>1000</integer>
	<key>VolumeUUID</key>
	<string>0982ADF8-DFE5-42EC-9125-A705E00DF910</string>
</dict>
</plist>`)
	got, err := plistDict(b)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Internal": "false", "MountPoint": "/Volumes/T7", "Size": "1000", "VolumeUUID": "0982ADF8-DFE5-42EC-9125-A705E00DF910"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
}

// A form completing the folder offers what share takes and the folders on
// the way to it, and in a folder never shared, none, and why.
func TestTheFoldersAFormOffers(t *testing.T) {
	s, vols := fakeVolumes(t, map[string]string{"T7": "UUID-T7", "STICK": "U6", "Old Backup": "U1"})
	home := s.Home
	offered := func(parent string, dirs ...string) map[string]bool {
		t.Helper()
		keep, err := s.OfferFolders("path", parent)
		if err != nil {
			t.Fatalf("%s: %v", parent, err)
		}
		got := map[string]bool{}
		for _, d := range dirs {
			got[filepath.Base(d)] = keep(d)
		}
		return got
	}
	j := filepath.Join
	// The way there: from /, the folders above the home folder and
	// /Volumes, and nothing else.
	if got := offered("/", "/etc", "/Applications", j("/", strings.Split(home, "/")[1])); got["etc"] || got["Applications"] || !got[strings.Split(home, "/")[1]] {
		t.Errorf("/: %v", got)
	}
	got := offered(home+"/", j(home, "Projects"), j(home, ".ssh"), j(home, "Library"), j(home, "Documents"), j(home, "work"))
	if want := map[string]bool{"Projects": true, ".ssh": false, "Library": false, "Documents": false, "work": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("home: %v", got)
	}
	// Projects holds psps's own directory: it is not shared, but the way
	// to its other folders; psps's own is not offered, nor listed.
	os.MkdirAll(j(home, "Projects/psps-state/x"), 0o755)
	if got := offered(j(home, "Projects"), j(home, "Projects/notes"), j(home, "Projects/psps-state")); !got["notes"] || got["psps-state"] {
		t.Errorf("Projects: %v", got)
	}
	if _, err := s.OfferFolders("path", j(home, "Projects/psps-state")); err == nil || !strings.Contains(err.Error(), "psps's own") {
		t.Errorf("in psps's own: %v", err)
	}
	got = offered(vols, j(vols, "T7"), j(vols, "STICK"), j(vols, "Old Backup"), j(vols, "Plain"), j(vols, ".timemachine"), j(vols, "Recovery"))
	if want := map[string]bool{"T7": true, "STICK": false, "Old Backup": false, "Plain": false, ".timemachine": false, "Recovery": false}; !reflect.DeepEqual(got, want) {
		t.Errorf("volumes: %v", got)
	}
	// On a shared disk, its folders, but not a link off it.
	os.Symlink(j(home, "Projects"), j(vols, "T7/off"))
	if got := offered(j(vols, "T7"), j(vols, "T7/data"), j(vols, "T7/off")); !got["data"] || got["off"] {
		t.Errorf("T7: %v", got)
	}
	for parent, why := range map[string]string{
		j(home, "Documents"): "privacy protection",
		j(home, ".ssh"):      "dot folders",
		j(vols, "STICK"):     "(exfat)",
		j(home, "nope"):      "does not exist",
	} {
		if _, err := s.OfferFolders("path", parent); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", parent, err, why)
		}
	}
	if _, err := s.OfferFolders("read_write", home); err == nil {
		t.Error("offered folders for a field that is not one")
	}
}

// The hole this pins: reading a disk that waits on the Mac (macOS asking
// whether psps may read a removable volume) held its isolation for as long
// as nobody answered, with nothing saying so. It is one check however many
// ask, shown once it has waited PendingAfter; what asks waits until it ends
// or is skipped, and after a skip gets at once that it was.
func TestADiskCheckThatWaitsIsShownAndCanBeSkipped(t *testing.T) {
	defer func(d time.Duration) { PendingAfter = d }(PendingAfter)
	PendingAfter = 20 * time.Millisecond
	s, vols := fakeVolumes(t, map[string]string{"T7": "UUID-T7"})
	data := filepath.Join(vols, "T7/data")
	answer := make(chan struct{})
	var reads atomic.Int32
	fake := s.Volume
	s.Volume = func(dir string) (Volume, error) {
		reads.Add(1)
		<-answer
		return fake(dir)
	}
	waiting, ended := make(chan Check, 4), make(chan Check, 4)
	s.Checks = &Checks{Waiting: func(c Check) { waiting <- c }, Ended: func(c Check) { ended <- c }}
	v := view(map[string]Env{"data": {Path: data, VolumeUUID: "UUID-T7"}}, "data")
	v.Runtime = isolation.RuntimeKrun

	type got struct {
		mounts  []isolation.Mount
		missing []string
	}
	ask := func() chan got {
		out := make(chan got, 1)
		go func() { m, g := s.Mounts(v); out <- got{m, g} }()
		return out
	}
	first, second := ask(), ask()
	c := <-waiting
	if c.Dir != data || c.Skipped {
		t.Fatalf("waiting: %+v", c)
	}
	if l := s.Checks.List(); len(l) != 1 || l[0].ID != c.ID {
		t.Fatalf("list: %+v", l)
	}
	select {
	case g := <-first:
		t.Fatalf("went on before an answer or a skip: %+v", g)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := s.Checks.Skip(c.ID); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []chan got{first, second, ask()} {
		g := <-ch
		if len(g.mounts) != 0 || len(g.missing) != 1 || !strings.Contains(g.missing[0], "skipped") {
			t.Fatalf("after the skip: %+v", g)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads of one disk", n)
	}
	if l := s.Checks.List(); len(l) != 1 || !l[0].Skipped {
		t.Fatalf("list after the skip: %+v", l)
	}

	// Answered on the Mac: the check ends and says so, and the folder is
	// shared again.
	close(answer)
	if e := <-ended; e.ID != c.ID || !e.Skipped {
		t.Fatalf("ended: %+v", e)
	}
	if l := s.Checks.List(); len(l) != 0 {
		t.Fatalf("list once ended: %+v", l)
	}
	if g := <-ask(); len(g.mounts) != 1 || len(g.missing) != 0 {
		t.Fatalf("once ended: %+v", g)
	}
	if _, err := s.Checks.Skip(c.ID); err == nil {
		t.Fatal("skipped a check that had ended")
	}
}

// A check that ends before PendingAfter is never shown nor told of.
func TestADiskCheckThatAnswersAtOnceIsNotShown(t *testing.T) {
	s, vols := fakeVolumes(t, map[string]string{"T7": "UUID-T7"})
	told := make(chan Check, 2)
	s.Checks = &Checks{Waiting: func(c Check) { told <- c }, Ended: func(c Check) { told <- c }}
	v := view(map[string]Env{"data": {Path: filepath.Join(vols, "T7/data"), VolumeUUID: "UUID-T7"}}, "data")
	v.Runtime = isolation.RuntimeKrun
	if mounts, missing := s.Mounts(v); len(mounts) != 1 || len(missing) != 0 {
		t.Fatalf("%+v %v", mounts, missing)
	}
	if l := s.Checks.List(); len(l) != 0 {
		t.Fatalf("list: %+v", l)
	}
	select {
	case c := <-told:
		t.Fatalf("told of %+v", c)
	case <-time.After(50 * time.Millisecond):
	}
}
