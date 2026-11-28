package daemon

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/kanbanproxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
)

// envVar is key's value in env, or "".
func envVar(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

// A service turned on while an agent's process runs reaches that process:
// the address it started with, while the service was off, works once the
// service is on, with no new process.
func TestAServiceTurnedOnLaterReachesARunningProcess(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	m.SetProxies(proxy.NewRegistry(mailproxy.Service{}, kanbanproxy.Service{}), creds.TestStore(filepath.Join(t.TempDir(), "credentials")))
	m.tunnelPort = func(int) int { return freePort(t) }
	a, _ := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Handle: "alice"})
	e.waitFor("the agent", func() bool { return status(m, a.ID) == event.StatusIdle })
	stored, _ := m.store.Agent(a.ID)

	// What the process started with, kanban off.
	started := m.agentEnv(stored)
	url := envVar(started, "PSPS_KANBAN_URL")
	path, ok := strings.CutPrefix(url, fmt.Sprintf("http://127.0.0.1:%d", mailproxy.Port))
	if !ok {
		t.Fatalf("PSPS_KANBAN_URL %q in %q", url, started)
	}
	if code, out := mailAt(m, testIsoID, "GET", path, ""); code != http.StatusForbidden || !strings.Contains(out, "psps iso expose dev kanban") {
		t.Fatalf("off: %d %s", code, out)
	}

	if _, err := m.PutEnv(ctx, "kanban", "psps", proxy.Patch{Set: map[string]any{"slug": "PSPS"}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Expose(ctx, "dev", "kanban", api.Expose{Envs: []string{"psps"}}); err != nil {
		t.Fatal(err)
	}
	if code, out := mailAt(m, testIsoID, "GET", path, ""); code != http.StatusOK {
		t.Fatalf("on, at the address the process started with: %d %s", code, out)
	}
}
