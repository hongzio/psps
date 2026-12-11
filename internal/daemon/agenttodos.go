package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/hongzio/psps/internal/proxy/todoproxy"
	"github.com/hongzio/psps/internal/store"
)

// Todos agents put aside themselves (internal/proxy/todoproxy). The daemon
// answers them on mail's port, at each agent's own address: an agent
// reaches its own todos only, removes those it put aside, and has none
// sent by itself; that is the operator's.

// todoOn is whether isolation iso's agents may put todos aside.
func (m *Manager) todoOn(iso string) (bool, error) {
	if _, err := m.registry().Get(todoproxy.Name); err != nil {
		return false, nil
	}
	_, err := m.store.Exposure(iso, todoproxy.Name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// todoRoutes adds the agents' todos to isolation iso's mail port. Nothing
// it logs carries a path: the path carries the agent's token.
func (m *Manager) todoRoutes(mux *http.ServeMux, iso string) {
	mux.HandleFunc("GET /a/{token}/todos", func(w http.ResponseWriter, r *http.Request) {
		a, err := m.todoAgent(iso, r.PathValue("token"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		v, err := m.store.Todos(a.ID)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /a/{token}/todos", func(w http.ResponseWriter, r *http.Request) {
		a, err := m.todoAgent(iso, r.PathValue("token"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		var req struct {
			Text string `json:"text"`
			Auto *bool  `json:"auto"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxTodo+4096))
		if err == nil {
			err = json.Unmarshal(body, &req)
		}
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf(`todo: the body is JSON, as {"text": "..."}: %v`, err)))
			return
		}
		t, err := m.addSelfTodo(a, req.Text, req.Auto != nil && *req.Auto)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
		}
		reply(w, t, err)
	})
	mux.HandleFunc("DELETE /a/{token}/todos/{id}", func(w http.ResponseWriter, r *http.Request) {
		a, err := m.todoAgent(iso, r.PathValue("token"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("todo: %q is not a todo's id", r.PathValue("id"))))
			return
		}
		_, err = m.store.TakeSelfTodo(a.ID, id)
		if errors.Is(err, store.ErrOperatorsTodo) {
			err = httpError{http.StatusForbidden, fmt.Errorf("todo: todo %d is your operator's; only they remove it", id)}
		}
		reply(w, nil, err)
	})
}

// addSelfTodo puts text aside for agent a, as its own: never sent by
// itself, and one of at most todoproxy.MaxTodos.
func (m *Manager) addSelfTodo(a store.Agent, text string, auto bool) (store.Todo, error) {
	if auto {
		return store.Todo{}, httpError{http.StatusForbidden, errors.New(`todo: only your operator has a todo sent by itself; leave "auto" out`)}
	}
	if strings.TrimSpace(text) == "" {
		return store.Todo{}, badRequest(errors.New(`todo: a todo needs a "text"`))
	}
	if len(text) > maxTodo {
		return store.Todo{}, badRequest(errors.New("todo: a todo is at most 64 KiB"))
	}
	m.todoMu.Lock()
	defer m.todoMu.Unlock()
	n, err := m.store.SelfTodoCount(a.ID)
	if err != nil {
		return store.Todo{}, err
	}
	if n >= todoproxy.MaxTodos {
		return store.Todo{}, httpError{http.StatusTooManyRequests, fmt.Errorf("todo: you have %d todos of your own, as many as you may; remove one that is done", n)}
	}
	return m.store.AddTodo(store.Todo{Agent: a.ID, Text: text, Self: true})
}

// todoAgent is the live agent of isolation iso whose address carries tok,
// while the isolation lets agents put todos aside.
func (m *Manager) todoAgent(iso, tok string) (store.Agent, error) {
	on, err := m.todoOn(iso)
	if err != nil {
		return store.Agent{}, err
	}
	name := m.isoName(iso)
	if !on {
		return store.Agent{}, httpError{http.StatusForbidden, fmt.Errorf("todo: isolation %s's agents keep no todos; the operator turns that on with `psps iso expose %s todo`", name, name)}
	}
	a, err := m.store.AgentByMailToken(tok)
	if err != nil || a.IsolationID != iso || a.ArchivedAt != nil {
		return store.Agent{}, httpError{http.StatusForbidden, fmt.Errorf("todo: this is not the address of an agent in isolation %s; use $PSPS_TODO_URL as your process was started with it", name)}
	}
	return a, nil
}
