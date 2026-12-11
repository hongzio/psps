package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/proxy/todoproxy"
	"github.com/hongzio/psps/internal/store"
)

// An agent puts todos aside and removes its own at its address; it sees
// the operator's and leaves them be, never has one sent by itself, and
// keeps within its cap.
func TestAnAgentKeepsTodosOfItsOwn(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	m.SetProxies(proxy.NewRegistry(mailproxy.Service{}, todoproxy.Service{}), creds.TestStore(filepath.Join(t.TempDir(), "credentials")))
	m.tunnelPort = func(int) int { return freePort(t) }
	a, _ := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Handle: "alice"})
	e.waitFor("the agent", func() bool { return status(m, a.ID) == event.StatusIdle })
	stored, _ := m.store.Agent(a.ID)

	// Off: the address is there all the same, and the port refuses.
	if envVar(m.agentEnv(stored), "PSPS_TODO_URL") == "" {
		t.Fatal("no address while off")
	}
	if code, out := mailAs(t, m, testIsoID, a.ID, "GET", "/todos", ""); code != http.StatusForbidden || !strings.Contains(out, "psps iso expose dev todo") {
		t.Fatalf("off: %d %s", code, out)
	}
	if _, err := m.Expose(ctx, "dev", "todo", api.Expose{}); err != nil {
		t.Fatal(err)
	}
	tok, _ := m.store.MailToken(a.ID)
	if env := m.agentEnv(stored); envVar(env, "PSPS_TODO_URL") != todoproxy.URL(tok) {
		t.Fatalf("env %q", env)
	}
	if code, out := mailAt(m, testIsoID, "GET", "/a/nope/todos", ""); code != http.StatusForbidden {
		t.Fatalf("a wrong token: %d %s", code, out)
	}

	ops, err := m.AddTodo(a.ID, "the operator's", false)
	if err != nil {
		t.Fatal(err)
	}
	code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", `{"text":"look at the flaky test"}`)
	var mine store.Todo
	json.Unmarshal([]byte(out), &mine)
	if code != http.StatusCreated || !mine.Self || mine.Auto || mine.Text != "look at the flaky test" {
		t.Fatalf("add: %d %s", code, out)
	}
	code, out = mailAs(t, m, testIsoID, a.ID, "GET", "/todos", "")
	var list []store.Todo
	json.Unmarshal([]byte(out), &list)
	if code != http.StatusOK || len(list) != 2 || list[0].Self || !list[1].Self {
		t.Fatalf("list: %d %s", code, out)
	}

	// Auto is the operator's; empty or unread is refused.
	if code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", `{"text":"x","auto":true}`); code != http.StatusForbidden || !strings.Contains(out, "operator") {
		t.Fatalf("auto: %d %s", code, out)
	}
	if code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", `{"text":"x","auto":false}`); code != http.StatusCreated {
		t.Fatalf("auto false: %d %s", code, out)
	}
	for _, body := range []string{`{"text":"  "}`, `{}`, `not json`, `{"text":"` + strings.Repeat("x", maxTodo+1) + `"}`} {
		if code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", body); code != http.StatusBadRequest {
			t.Errorf("%.40s: %d %.200s", body, code, out)
		}
	}
	if code, _ := mailAs(t, m, testIsoID, a.ID, "PATCH", "/todos/"+strconv.FormatInt(mine.ID, 10), `{"auto":true}`); code < 400 {
		t.Fatalf("set auto: %d", code)
	}

	// The operator's stays; its own goes.
	path := "/todos/" + strconv.FormatInt(ops.ID, 10)
	if code, out := mailAs(t, m, testIsoID, a.ID, "DELETE", path, ""); code != http.StatusForbidden || !strings.Contains(out, "operator's") {
		t.Fatalf("removed the operator's: %d %s", code, out)
	}
	if code, out := mailAs(t, m, testIsoID, a.ID, "DELETE", "/todos/"+strconv.FormatInt(mine.ID, 10), ""); code != http.StatusOK {
		t.Fatalf("remove: %d %s", code, out)
	}
	if code, _ := mailAs(t, m, testIsoID, a.ID, "DELETE", "/todos/"+strconv.FormatInt(mine.ID, 10), ""); code != http.StatusNotFound {
		t.Fatalf("removed twice: %d", code)
	}
	if todos, _ := m.Todos(a.ID); len(todos) != 2 || todos[0].ID != ops.ID {
		t.Fatalf("left %+v", todos)
	}

	// The operator may have the agent's own sent by itself.
	if v, err := m.SetTodoAuto(a.ID, list[1].ID+1, true); err != nil || !v.Auto || !v.Self {
		t.Fatalf("operator auto: %+v %v", v, err)
	}

	// As many as it may, and no more; the operator's do not count.
	for i := 1; i < todoproxy.MaxTodos; i++ {
		if code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", `{"text":"n`+strconv.Itoa(i)+`"}`); code != http.StatusCreated {
			t.Fatalf("todo %d: %d %s", i, code, out)
		}
	}
	if code, out := mailAs(t, m, testIsoID, a.ID, "POST", "/todos", `{"text":"one more"}`); code != http.StatusTooManyRequests {
		t.Fatalf("one too many: %d %s", code, out)
	}
	if _, err := m.AddTodo(a.ID, "the operator's again", false); err != nil {
		t.Fatalf("the operator's past the agent's cap: %v", err)
	}
}
