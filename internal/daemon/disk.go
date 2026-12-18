package daemon

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/store"
)

// diskSize is a disk limit as an isolation keeps it: "" for none (also
// "0"), otherwise in the largest unit it is a whole number of, so that the
// same size asked another way is no change. Refused when it is no size.
func diskSize(s string) (string, error) {
	b, err := isolation.DiskBytes(strings.TrimSpace(s))
	if err != nil {
		return "", badRequest(err)
	}
	if b == 0 {
		return "", nil
	}
	for _, u := range []struct {
		suffix string
		shift  uint
	}{{"T", 40}, {"G", 30}, {"M", 20}} {
		if b%(1<<u.shift) == 0 {
			return strconv.FormatInt(b>>u.shift, 10) + u.suffix, nil
		}
	}
	return strconv.FormatInt(b>>10, 10) + "K", nil
}

// checkDisk says why iso's home cannot be given the limit disk, before
// anything changes for it (isolation.CLI.CheckDisk). A shrink is looked at
// in its running VM, which is started for it if it is not.
func (m *Manager) checkDisk(ctx context.Context, iso store.Isolation, disk string) error {
	if !isolation.IsKrun(iso.Container) {
		return badRequest(errors.New("a disk limit is for krun isolations only; psps iso migrate moves one to krun"))
	}
	want, _ := isolation.DiskBytes(disk)
	if state, _ := m.cli.State(ctx, iso.Container); state != "running" {
		if _, err := m.ensureIsolation(ctx, iso.ID); err != nil {
			return err
		}
	}
	if err := m.cli.CheckDisk(ctx, iso.Container, iso.Image, want); err != nil {
		return httpError{http.StatusConflict, err}
	}
	return nil
}
