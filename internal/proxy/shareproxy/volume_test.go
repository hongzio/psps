package shareproxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/isolation"
)

// fakeVolumes is fakeHome with a /Volumes of its own: each folder at its
// top is a disk mounted there, whose UUID is uuids[name] (a disk not in it
// has none), except Plain, a folder of the Mac's own disk.
func fakeVolumes(t *testing.T, uuids map[string]string) (Service, string) {
	t.Helper()
	s, _ := fakeHome(t)
	vols, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"T7/data/sub", "Old Backup/2024-01-02-030405.backup", "HFS Backup/Backups.backupdb", "TM Now/x", ".timemachine/x", "Net/x", "Plain/x", "STICK/x"} {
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
			UUID: uuids[name], TimeMachine: name == "TM Now", FileIDs: name != "STICK"}, nil
	}
	return s, vols
}

func TestAFolderOnADiskIsKnownByTheDisksUUID(t *testing.T) {
	uuids := map[string]string{"T7": "UUID-T7", "Old Backup": "U1", "HFS Backup": "U2", "TM Now": "U3", ".timemachine": "U4", "Plain": "U5", "STICK": "U6"}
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
		filepath.Join(vols, ".timemachine/x"):           "hidden volume",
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
