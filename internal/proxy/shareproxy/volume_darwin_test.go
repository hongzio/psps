//go:build darwin

package shareproxy

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMacVolumeOfTheMacsOwnDisk(t *testing.T) {
	v, err := macVolume(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if v.Mount == "" || strings.HasPrefix(v.Mount, "/Volumes/") || v.UUID != "" {
		t.Fatalf("%+v", v)
	}
	out, err := exec.Command("/usr/sbin/diskutil", "info", "-plist", "/").Output()
	if err != nil {
		t.Skip("diskutil:", err)
	}
	info, err := plistDict(out)
	if err != nil || len(info["VolumeUUID"]) != 36 || info["MountPoint"] != "/" {
		t.Fatalf("%v %v", info, err)
	}
}
