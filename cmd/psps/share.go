package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/paths"
)

const shareUsage = `usage:
  psps share checks       the reads of shared folders' disks that wait: what needs the folder waits with them
  psps share skip [ID]    go on without the folder until its read ends; ID may be left out when one waits

A read waits when macOS asks on this Mac whether psps may read a removable
volume (answer there and it goes on), or when the disk stopped answering.
Skipped, what waits on it (an isolation starting) goes on without the
folder, and is brought up to date once the read ends.`

// shareCmd shows and skips the reads of shared folders' disks that wait
// (the share service).
func shareCmd(p paths.Paths, args []string) error {
	verb := "checks"
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	if verb == "help" || verb == "-h" || verb == "--help" {
		fmt.Println(shareUsage)
		return nil
	}
	c, err := connect(p)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	switch verb {
	case "checks", "ls":
		if len(args) != 0 {
			return errors.New(shareUsage)
		}
		cs, err := c.VolumeChecks(ctx)
		if err != nil {
			return err
		}
		if len(cs) == 0 {
			fmt.Println("No read of a shared folder's disk waits.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tFOLDER\tWAITING\tSHARES\tISOLATIONS")
		for _, k := range cs {
			waiting := time.Since(k.Since).Round(time.Second).String()
			if k.Skipped {
				waiting += " (skipped)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Path, waiting, orDash(strings.Join(k.Shares, ",")), orDash(strings.Join(k.Isolations, ",")))
		}
		return tw.Flush()
	case "skip":
		if len(args) > 1 {
			return errors.New("usage: psps share skip [ID]")
		}
		var id string
		if len(args) == 1 {
			id = args[0]
		} else {
			cs, err := c.VolumeChecks(ctx)
			if err != nil {
				return err
			}
			if id, err = onlyWaiting(cs); err != nil {
				return err
			}
		}
		k, err := c.SkipVolumeCheck(ctx, id)
		if err != nil {
			return err
		}
		fmt.Printf("Skipped: what waits on %s goes on without it until its read ends.\n", k.Path)
		return nil
	}
	return fmt.Errorf("unknown share command %q\n\n%s", verb, shareUsage)
}

// onlyWaiting is the one check not yet skipped.
func onlyWaiting(cs []api.VolumeCheck) (string, error) {
	var ids []string
	for _, k := range cs {
		if !k.Skipped {
			ids = append(ids, k.ID+" ("+k.Path+")")
		}
	}
	switch len(ids) {
	case 0:
		return "", errors.New("no read of a shared folder's disk waits")
	case 1:
		for _, k := range cs {
			if !k.Skipped {
				return k.ID, nil
			}
		}
	}
	return "", fmt.Errorf("%d reads wait; name one: psps share skip ID, of %s", len(ids), strings.Join(ids, ", "))
}
