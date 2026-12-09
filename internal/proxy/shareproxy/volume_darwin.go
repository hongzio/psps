//go:build darwin

package shareproxy

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// macVolume is the disk dir is on: statfs names where it is mounted, and
// for a disk under /Volumes, diskutil says its volume UUID and tmutil
// whether Time Machine backs up to it.
func macVolume(dir string) (Volume, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Volume{}, err
	}
	v := Volume{Mount: unix.ByteSliceToString(st.Mntonname[:]), FS: unix.ByteSliceToString(st.Fstypename[:]),
		Hidden: st.Flags&unix.MNT_DONTBROWSE != 0}
	if !strings.HasPrefix(v.Mount, "/Volumes/") {
		return v, nil
	}
	var top unix.Stat_t
	if err := unix.Stat(v.Mount, &top); err != nil {
		return Volume{}, err
	}
	_, err := os.Stat(fmt.Sprintf("/.vol/%d/%d", top.Dev, top.Ino))
	v.FileIDs = err == nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A disk diskutil does not know (a network share) has no UUID.
	if out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", "-plist", v.Mount).Output(); err == nil {
		info, err := plistDict(out)
		if err != nil {
			return Volume{}, fmt.Errorf("diskutil info %s: %w", v.Mount, err)
		}
		v.UUID = info["VolumeUUID"]
	}
	// With no destination, tmutil says so and lists none.
	out, _ := exec.CommandContext(ctx, "/usr/bin/tmutil", "destinationinfo").Output()
	for _, line := range strings.Split(string(out), "\n") {
		k, val, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "Mount Point" && strings.EqualFold(strings.TrimSpace(val), v.Mount) {
			v.TimeMachine = true
		}
	}
	return v, nil
}

// plistDict is the string, number and boolean values of a property list's
// top dictionary, by key; arrays and dictionaries in it are skipped.
func plistDict(b []byte) (map[string]string, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	out := map[string]string{}
	depth, key := 0, ""
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			if _, end := tok.(xml.EndElement); end {
				depth--
			}
			continue
		}
		depth++
		if depth != 3 { // plist > dict > this
			continue
		}
		switch se.Name.Local {
		case "key":
			var s string
			if err := d.DecodeElement(&s, &se); err != nil {
				return nil, err
			}
			depth--
			key = s
			continue
		case "string", "integer", "real", "date":
			var s string
			if err := d.DecodeElement(&s, &se); err != nil {
				return nil, err
			}
			depth--
			out[key] = s
		case "true", "false":
			out[key] = se.Name.Local
		default:
			if err := d.Skip(); err != nil {
				return nil, err
			}
			depth--
		}
		key = ""
	}
}
