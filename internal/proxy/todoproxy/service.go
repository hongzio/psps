// Package todoproxy lets agents keep a todo list of their own: prompts put
// aside for later, on the same list as the operator's. Like cron it is not
// a proxy: no credential is involved and nothing leaves the Mac. It is
// served on mail's port, at each agent's own address; the daemon answers
// it itself, since it keeps the todos.
//
//	isolation  curl "$PSPS_TODO_URL" --json '{"text":"rerun the flaky test"}'
//	             |  (the isolation's tunnel, mail's port)
//	daemon     the todo is the agent's whose address it is, marked as
//	           put aside by the agent
//
// An agent reaches its own todos only: it sees all of them, and removes
// those it put aside; the operator's stay the operator's. Only the operator
// has a todo sent by itself (auto), so an agent cannot keep itself busy
// with todos of its own. It keeps at most MaxTodos.
package todoproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/store"
)

const (
	Name = "todo"
	// MaxTodos caps the todos one agent puts aside itself.
	MaxTodos = 50
)

// URL is an agent's todos, at its own address on mail's port.
func URL(token string) string { return mailproxy.URL(token) + "/todos" }

var errNoEnvs = errors.New("todo has no environments: turn it on for an isolation with `psps iso expose ISOLATION todo`")

type Service struct{}

func (Service) Name() string { return Name }

// Ports: none of its own; the daemon serves it on mail's.
func (Service) Ports() []int { return nil }
func (Service) Summary() string {
	return "todos agents put aside themselves, on the list yours are on; only you have one sent by itself"
}

func (Service) Fields() []proxy.Field                              { return nil }
func (Service) Settings() []proxy.Field                            { return nil }
func (Service) Normalize(string, map[string]any) ([]string, error) { return nil, errNoEnvs }
func (Service) NormalizeSettings(map[string]any) error             { return nil }

// TokenKeys: none. An agent's address is its mail address, which the
// daemon keeps with the agent.
func (Service) TokenKeys(store.Exposure) []string { return nil }

// Workspace is the skill alone: the address is each agent's own, handed
// to its process as it starts.
func (Service) Workspace(proxy.View) (proxy.Workspace, error) {
	return proxy.Workspace{Files: proxy.SkillFiles(Name, skill)}, nil
}

func (Service) Managed() []string { return proxy.SkillDirs(Name) }

func (Service) Check(context.Context, string, json.RawMessage, *creds.Store) (string, error) {
	return "", errNoEnvs
}

// Refusals: an address whose token is no agent's.
func (Service) Refusals(proxy.View) []proxy.Refusal {
	return []proxy.Refusal{{What: "a wrong todo token", Port: mailproxy.Port, Method: "GET", Path: "/a/" + proxy.WrongToken + "/todos",
		Status: http.StatusForbidden, Want: "not the address of an agent"}}
}

// New: nothing to serve; mail's port answers.
func (Service) New(proxy.Host) proxy.Instance { return instance{} }

type instance struct{}

func (instance) Serve(port int, l net.Listener) error {
	l.Close()
	return fmt.Errorf("todo: no service on port %d", port)
}
