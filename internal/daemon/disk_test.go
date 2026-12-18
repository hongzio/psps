package daemon

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/isolation"
)

func TestDiskSize(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "0": "", " 100G ": "100G", "100g": "100G", "102400M": "100G",
		"1T": "1T", "1024G": "1T", "1.5T": "1536G", "4G": "4G",
	} {
		if got, err := diskSize(in); err != nil || got != want {
			t.Errorf("diskSize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"8", "lots", "3G", "512M", "-1G", "65T"} {
		if _, err := diskSize(bad); err == nil {
			t.Errorf("diskSize(%q) was taken", bad)
		}
	}
}

// A disk limit is a krun isolation's: its VM is replaced as for a new
// size, and resizes its home as it starts. What cannot be had is refused
// before anything changes; a resize the VM could not make leaves it
// running with the limit it had.
func TestADiskLimitReplacesAKrunIsolationsVM(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	created := func() int {
		e.fc.mu.Lock()
		defer e.fc.mu.Unlock()
		return len(e.fc.created)
	}
	var he httpError

	// container's isolations have no limit.
	n := created()
	if _, err := m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("100G")}); !errors.As(err, &he) || he.code != http.StatusBadRequest || created() != n {
		t.Fatalf("a container isolation's limit: %v", err)
	}
	if _, err := m.CreateIsolation(ctx, api.CreateIsolation{Name: "other", Runtime: isolation.RuntimeContainer, Fence: "off", Disk: "100G"}, nil); !errors.As(err, &he) || he.code != http.StatusBadRequest {
		t.Fatalf("a new container isolation's limit: %v", err)
	}

	if _, err := m.MigrateIsolation(ctx, "dev", isolation.RuntimeKrun, false, nil); err != nil {
		t.Fatal(err)
	}
	ctr := "krun-" + testCtr
	n = created()
	iso, err := m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("100g")})
	if err != nil {
		t.Fatal(err)
	}
	if iso.Disk != "100G" || created() != n+1 || !strings.HasSuffix(e.fc.lastCreated(), " disk=100G") || iso.State != "running" {
		t.Fatalf("limit: %+v, created %q", iso.Isolation, e.fc.lastCreated())
	}
	e.fc.mu.Lock()
	checks := strings.Join(e.fc.diskChecks, "|")
	e.fc.mu.Unlock()
	if !strings.HasPrefix(checks, ctr+" ") || !strings.HasSuffix(checks, " 107374182400") {
		t.Fatalf("checked: %q", checks)
	}

	// The same size another way is no change.
	n = created()
	if _, err := m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("102400M")}); err != nil || created() != n {
		t.Fatalf("same size: %v, %d created", err, created()-n)
	}

	// Refused before anything changes.
	e.fc.mu.Lock()
	e.fc.refuseDisk = errors.New("its home holds 90G, too much for 50G")
	e.fc.mu.Unlock()
	if _, err := m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("50G")}); !errors.As(err, &he) || he.code != http.StatusConflict || !strings.Contains(err.Error(), "too much") || created() != n {
		t.Fatalf("refused shrink: %v", err)
	}
	for _, bad := range []string{"3G", "8", "lots"} {
		if _, err := m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: &bad}); err == nil || created() != n {
			t.Fatalf("disk %q was taken", bad)
		}
	}
	e.fc.mu.Lock()
	e.fc.refuseDisk = nil
	e.fc.diskFail = &isolation.DiskError{Want: 50 << 30, Have: 100 << 30, Problem: "resize2fs: No space left on device"}
	e.fc.diskFailAt = 50 << 30
	e.fc.mu.Unlock()

	// One the VM could not make: it runs again with the limit it had, so
	// no later start tries once more; what else was asked for holds.
	_, err = m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("50G"), CPUs: ptr(2)})
	if !errors.As(err, &he) || he.code != http.StatusConflict || !strings.Contains(err.Error(), "stays 100G") {
		t.Fatalf("failed resize: %v", err)
	}
	stored, _ := e.st.Isolation(testIsoID)
	if stored.Disk != "100G" || stored.CPUs != 2 || !strings.HasSuffix(e.fc.lastCreated(), " 2  disk=100G") {
		t.Fatalf("after a failed resize: %+v, created %q", stored, e.fc.lastCreated())
	}
	if st, _ := e.fc.State(ctx, ctr); st != "running" {
		t.Fatalf("its VM is %s", st)
	}
	e.fc.mu.Lock()
	e.fc.diskFail = nil
	e.fc.mu.Unlock()

	// No limit: the home fills its volume again.
	if iso, err = m.UpdateIsolation(ctx, "dev", api.UpdateIsolation{Disk: ptr("")}); err != nil || iso.Disk != "" || strings.Contains(e.fc.lastCreated(), "disk=") {
		t.Fatalf("lifted: %+v, %v, created %q", iso.Isolation, err, e.fc.lastCreated())
	}
}

// The images no isolation is on are removed at each start and whenever an
// isolation may have left its own: an upgrade, a migration, its going.
func TestUnusedImagesAreRemovedWhenAnIsolationLeavesOne(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	if got := e.fc.lastPrune(); !slices.Equal(got, []string{"fake:1"}) {
		t.Fatalf("at start: kept %v", got)
	}

	if _, err := m.CreateIsolation(ctx, api.CreateIsolation{Name: "other", Runtime: isolation.RuntimeContainer, Fence: "off"}, nil); err != nil {
		t.Fatal(err)
	}
	// It was on an image of its own, which no one is on once it is upgraded.
	other, _ := m.isolationNamed("other")
	other.Image = "fake:0"
	e.st.PutIsolation(other)
	if _, err := m.UpgradeIsolation(ctx, "other", nil); err != nil {
		t.Fatal(err)
	}
	if got := e.fc.lastPrune(); !slices.Equal(got, []string{"fake:1", "fake:1"}) {
		t.Fatalf("after an upgrade off fake:0: kept %v", got)
	}

	if err := m.DeleteIsolation(ctx, "other", true); err != nil {
		t.Fatal(err)
	}
	if got := e.fc.lastPrune(); !slices.Equal(got, []string{"fake:1"}) {
		t.Fatalf("after one went: kept %v", got)
	}
}
