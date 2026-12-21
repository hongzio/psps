// Package client talks to the daemon's API over its unix socket.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

type Client struct {
	hc *http.Client
}

func New(socket string) *Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}
	return &Client{hc: &http.Client{Transport: tr}}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://psps"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e api.Error
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Health(ctx context.Context) (api.Health, error) {
	var h api.Health
	return h, c.do(ctx, "GET", "/v1/health", nil, &h)
}

func (c *Client) Isolations(ctx context.Context) ([]api.Isolation, error) {
	var v []api.Isolation
	return v, c.do(ctx, "GET", "/v1/isolations", nil, &v)
}

func (c *Client) Isolation(ctx context.Context, name string) (api.Isolation, error) {
	var v api.Isolation
	return v, c.do(ctx, "GET", "/v1/isolations/"+url.PathEscape(name), nil, &v)
}

func (c *Client) CreateIsolation(ctx context.Context, req api.CreateIsolation) (api.Isolation, error) {
	var v api.Isolation
	return v, c.do(ctx, "POST", "/v1/isolations", req, &v)
}

// UpdateIsolation renames an isolation or resizes its VM.
func (c *Client) UpdateIsolation(ctx context.Context, name string, req api.UpdateIsolation) (api.Isolation, error) {
	var v api.Isolation
	return v, c.do(ctx, "PATCH", "/v1/isolations/"+url.PathEscape(name), req, &v)
}

func (c *Client) UpgradeIsolation(ctx context.Context, name string) (api.Isolation, error) {
	var v api.Isolation
	return v, c.do(ctx, "POST", "/v1/isolations/"+url.PathEscape(name)+"/upgrade", nil, &v)
}

// MigrateIsolation moves an isolation to another runtime, keeping its
// volumes.
func (c *Client) MigrateIsolation(ctx context.Context, name string, req api.MigrateIsolation) (api.Isolation, error) {
	var v api.Isolation
	return v, c.do(ctx, "POST", "/v1/isolations/"+url.PathEscape(name)+"/migrate", req, &v)
}

// Verify measures an isolation's guarantees now; it takes seconds.
func (c *Client) Verify(ctx context.Context, name string) (api.Verify, error) {
	var v api.Verify
	return v, c.do(ctx, "POST", "/v1/isolations/"+url.PathEscape(name)+"/verify", nil, &v)
}

func (c *Client) StartIsolation(ctx context.Context, name string) error {
	return c.do(ctx, "POST", "/v1/isolations/"+url.PathEscape(name)+"/start", nil, nil)
}

func (c *Client) KillIsolation(ctx context.Context, name string) (api.Killed, error) {
	var v api.Killed
	return v, c.do(ctx, "POST", "/v1/isolations/"+url.PathEscape(name)+"/kill", nil, &v)
}

func (c *Client) Accounts(ctx context.Context) ([]api.Account, error) {
	var v []api.Account
	return v, c.do(ctx, "GET", "/v1/accounts", nil, &v)
}

func (c *Client) AddAccount(ctx context.Context, name, kind, secret string) (api.Account, error) {
	var v api.Account
	return v, c.do(ctx, "POST", "/v1/accounts/"+url.PathEscape(name), api.PutAccount{Kind: kind, Secret: secret}, &v)
}

func (c *Client) SetAccountSecret(ctx context.Context, name, secret string) (api.Account, error) {
	var v api.Account
	return v, c.do(ctx, "PATCH", "/v1/accounts/"+url.PathEscape(name), api.PutAccount{Secret: secret}, &v)
}

func (c *Client) DeleteAccount(ctx context.Context, name string, force bool) error {
	q := ""
	if force {
		q = "?force=1"
	}
	return c.do(ctx, "DELETE", "/v1/accounts/"+url.PathEscape(name)+q, nil, nil)
}

func (c *Client) UseAccount(ctx context.Context, iso, tool, account string) error {
	return c.do(ctx, "PUT", cliPath(iso, tool)+"/account", api.UseAccount{Account: account}, nil)
}

func cliPath(iso, tool string) string {
	return "/v1/isolations/" + url.PathEscape(iso) + "/clis/" + url.PathEscape(tool)
}

func (c *Client) CLIs(ctx context.Context, iso string) ([]api.CLI, error) {
	var v []api.CLI
	return v, c.do(ctx, "GET", "/v1/isolations/"+url.PathEscape(iso)+"/clis", nil, &v)
}

func (c *Client) StartCLILogin(ctx context.Context, iso, tool string) (api.CLILogin, error) {
	var v api.CLILogin
	return v, c.do(ctx, "POST", cliPath(iso, tool)+"/login", nil, &v)
}

func (c *Client) CLILogin(ctx context.Context, iso, tool string) (api.CLILogin, error) {
	var v api.CLILogin
	return v, c.do(ctx, "GET", cliPath(iso, tool)+"/login", nil, &v)
}

func (c *Client) SendCLICode(ctx context.Context, iso, tool, code string) (api.CLILogin, error) {
	var v api.CLILogin
	return v, c.do(ctx, "POST", cliPath(iso, tool)+"/login/code", api.CLICode{Code: code}, &v)
}

func (c *Client) CancelCLILogin(ctx context.Context, iso, tool string) error {
	return c.do(ctx, "DELETE", cliPath(iso, tool)+"/login", nil, nil)
}

func (c *Client) CLILogout(ctx context.Context, iso, tool string) error {
	return c.do(ctx, "POST", cliPath(iso, tool)+"/logout", nil, nil)
}

func (c *Client) DeleteIsolation(ctx context.Context, name string, purge bool) error {
	q := ""
	if purge {
		q = "?purge=1"
	}
	return c.do(ctx, "DELETE", "/v1/isolations/"+url.PathEscape(name)+q, nil, nil)
}

func (c *Client) SetEnv(ctx context.Context, name string, set api.SetEnv) error {
	return c.do(ctx, "PATCH", "/v1/isolations/"+url.PathEscape(name)+"/env", set, nil)
}

func (c *Client) Agents(ctx context.Context) ([]api.Agent, error) {
	var v []api.Agent
	return v, c.do(ctx, "GET", "/v1/agents", nil, &v)
}

func (c *Client) Agent(ctx context.Context, id string) (api.Agent, error) {
	var v api.Agent
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id), nil, &v)
}

func (c *Client) CreateAgent(ctx context.Context, req api.CreateAgent) (api.Agent, error) {
	var v api.Agent
	return v, c.do(ctx, "POST", "/v1/agents", req, &v)
}

// Send sends text to the agent, or, when it is one of psps's commands, has
// psps do it: Done says what it did.
func (c *Client) Send(ctx context.Context, id, text string) (api.Sent, error) {
	var v api.Sent
	return v, c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/messages", api.Message{Text: text}, &v)
}

func (c *Client) Commands(ctx context.Context, id string) (api.Commands, error) {
	var v api.Commands
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/commands", nil, &v)
}

func (c *Client) Files(ctx context.Context, id string) (api.Files, error) {
	var v api.Files
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/files", nil, &v)
}

// TaskOutput reads what one of the agent's background tasks wrote: its
// own output, or file, one its commands write to; from the offset from on,
// or its end where from is negative.
func (c *Client) TaskOutput(ctx context.Context, id, task, file string, from int64) (api.TaskOutput, error) {
	q := url.Values{}
	if from >= 0 {
		q.Set("from", strconv.FormatInt(from, 10))
	}
	if file != "" {
		q.Set("file", file)
	}
	var v api.TaskOutput
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/tasks/"+url.PathEscape(task)+"/output?"+q.Encode(), nil, &v)
}

// Models are the models kind's CLI said it runs in an isolation.
func (c *Client) Models(ctx context.Context, iso string, kind driver.Kind) (api.Models, error) {
	var v api.Models
	return v, c.do(ctx, "GET", "/v1/isolations/"+url.PathEscape(iso)+"/models?kind="+url.QueryEscape(string(kind)), nil, &v)
}

// Dirs completes a directory typed in an isolation.
func (c *Client) Dirs(ctx context.Context, iso, typed string) (api.Dirs, error) {
	var v api.Dirs
	return v, c.do(ctx, "GET", "/v1/isolations/"+url.PathEscape(iso)+"/dirs?path="+url.QueryEscape(typed), nil, &v)
}

func (c *Client) Approve(ctx context.Context, id, approval string, d driver.Decision, answers map[string]string) error {
	return c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/approvals/"+url.PathEscape(approval), api.Decision{Decision: d, Answers: answers}, nil)
}

func (c *Client) Interrupt(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/interrupt", nil, nil)
}

func (c *Client) Reload(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/reload", nil, nil)
}

func (c *Client) SetOptions(ctx context.Context, id string, o driver.Options) error {
	return c.do(ctx, "PUT", "/v1/agents/"+url.PathEscape(id)+"/options", o, nil)
}

func (c *Client) Archive(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/archive", nil, nil)
}

// Fork makes a new agent from one, its session a copy of that one's.
func (c *Client) Fork(ctx context.Context, id string) (api.Agent, error) {
	var v api.Agent
	return v, c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/fork", nil, &v)
}

// Restore brings an archived agent back as its line's live session.
func (c *Client) Restore(ctx context.Context, id string) (api.Agent, error) {
	var v api.Agent
	return v, c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/restore", nil, &v)
}

func (c *Client) UpdateAgent(ctx context.Context, id string, req api.UpdateAgent) (api.Agent, error) {
	var v api.Agent
	return v, c.do(ctx, "PATCH", "/v1/agents/"+url.PathEscape(id), req, &v)
}

// DeleteAgent forgets an archived agent; purge also removes its workspace
// and session transcript, unless psps did not make that workspace or
// another agent works there.
func (c *Client) DeleteAgent(ctx context.Context, id string, purge bool) error {
	_, err := c.DeleteAgentKept(ctx, id, purge)
	return err
}

// DeleteAgentKept is DeleteAgent, saying which workspace a purge left.
func (c *Client) DeleteAgentKept(ctx context.Context, id string, purge bool) (api.DeletedAgent, error) {
	q := ""
	if purge {
		q = "?purge=1"
	}
	var v api.DeletedAgent
	return v, c.do(ctx, "DELETE", "/v1/agents/"+url.PathEscape(id)+q, nil, &v)
}

func (c *Client) Teams(ctx context.Context) ([]store.Team, error) {
	var v []store.Team
	return v, c.do(ctx, "GET", "/v1/teams", nil, &v)
}

func (c *Client) CreateTeam(ctx context.Context, name string) (store.Team, error) {
	var v store.Team
	return v, c.do(ctx, "POST", "/v1/teams", api.PutTeam{Name: name}, &v)
}

// RenameTeam renames a team, by name or ID.
func (c *Client) RenameTeam(ctx context.Context, team, name string) (store.Team, error) {
	var v store.Team
	return v, c.do(ctx, "PATCH", "/v1/teams/"+url.PathEscape(team), api.PutTeam{Name: name}, &v)
}

// DeleteTeam forgets a team, by name or ID; its agents are in none then.
func (c *Client) DeleteTeam(ctx context.Context, team string) error {
	return c.do(ctx, "DELETE", "/v1/teams/"+url.PathEscape(team), nil, nil)
}

// AgentOrder is the sidebar's lists, with the teams and their runs.
func (c *Client) AgentOrder(ctx context.Context) (api.AgentOrders, error) {
	var v api.AgentOrders
	return v, c.do(ctx, "GET", "/v1/agent-order", nil, &v)
}

// TeamRun is a team's lead and its run, by the team's name or ID.
func (c *Client) TeamRun(ctx context.Context, team string) (api.TeamRun, error) {
	var v api.TeamRun
	return v, c.do(ctx, "GET", "/v1/teams/"+url.PathEscape(team)+"/run", nil, &v)
}

// SetLead makes an agent a team's lead, or sets its terms.
func (c *Client) SetLead(ctx context.Context, team string, req api.PutLead) (api.TeamRun, error) {
	var v api.TeamRun
	return v, c.do(ctx, "PUT", "/v1/teams/"+url.PathEscape(team)+"/lead", req, &v)
}

func (c *Client) ClearLead(ctx context.Context, team string) error {
	return c.do(ctx, "DELETE", "/v1/teams/"+url.PathEscape(team)+"/lead", nil, nil)
}

// EvalTeam has a team's eval run now; its result is news for the lead.
func (c *Client) EvalTeam(ctx context.Context, team string) error {
	return c.do(ctx, "POST", "/v1/teams/"+url.PathEscape(team)+"/eval", nil, nil)
}

// StopEval stops a team's eval under way.
func (c *Client) StopEval(ctx context.Context, team string) error {
	return c.do(ctx, "DELETE", "/v1/teams/"+url.PathEscape(team)+"/eval", nil, nil)
}

// ResetBest has a team's run count no eval so far for its best.
func (c *Client) ResetBest(ctx context.Context, team string) error {
	return c.do(ctx, "DELETE", "/v1/teams/"+url.PathEscape(team)+"/best", nil, nil)
}

// DecideReview gives the round of team waiting for its approver the
// operator's verdict.
func (c *Client) DecideReview(ctx context.Context, team string, req api.PostReview) (store.Review, error) {
	var v store.Review
	err := c.do(ctx, "POST", "/v1/teams/"+url.PathEscape(team)+"/review", req, &v)
	return v, err
}

// Jobs are the jobs psps keeps, newest first; with live, those that have
// not ended.
func (c *Client) Jobs(ctx context.Context, live bool) ([]api.Job, error) {
	var v []api.Job
	q := ""
	if live {
		q = "?live=1"
	}
	return v, c.do(ctx, "GET", "/v1/jobs"+q, nil, &v)
}

// Job is one job, once it has ended or after wait seconds.
func (c *Client) Job(ctx context.Context, id string, wait int) (api.Job, error) {
	var v api.Job
	return v, c.do(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"?wait="+strconv.Itoa(wait), nil, &v)
}

// RunJob queues the operator's own job.
func (c *Client) RunJob(ctx context.Context, req api.PostJob) (api.Job, error) {
	var v api.Job
	return v, c.do(ctx, "POST", "/v1/jobs", req, &v)
}

// CancelJob asks a job to stop.
func (c *Client) CancelJob(ctx context.Context, id string) (api.Job, error) {
	var v api.Job
	return v, c.do(ctx, "DELETE", "/v1/jobs/"+url.PathEscape(id), nil, &v)
}

// Inbox is the mail waiting for an agent, in the order it will read it.
func (c *Client) Inbox(ctx context.Context, id string) ([]api.Mail, error) {
	var v []api.Mail
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/inbox", nil, &v)
}

// OpenAsks are every agent's asks that wait for the operator, oldest
// first.
func (c *Client) OpenAsks(ctx context.Context) ([]api.Ask, error) {
	var v []api.Ask
	return v, c.do(ctx, "GET", "/v1/asks", nil, &v)
}

// AgentAsks are an agent's asks, newest first.
func (c *Client) AgentAsks(ctx context.Context, id string) ([]api.Ask, error) {
	var v []api.Ask
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/asks", nil, &v)
}

// Ask is one ask.
func (c *Client) Ask(ctx context.Context, id int64) (api.Ask, error) {
	var v api.Ask
	return v, c.do(ctx, "GET", fmt.Sprintf("/v1/asks/%d", id), nil, &v)
}

// ReplyAsk adds the operator's words to an open ask and keeps it open.
func (c *Client) ReplyAsk(ctx context.Context, id int64, req api.ReplyAsk) (api.Ask, error) {
	var v api.Ask
	return v, c.do(ctx, "POST", fmt.Sprintf("/v1/asks/%d/reply", id), req, &v)
}

// AnswerAsk closes an ask with the operator's answer, or without one.
func (c *Client) AnswerAsk(ctx context.Context, id int64, req api.AnswerAsk) (api.Ask, error) {
	var v api.Ask
	return v, c.do(ctx, "POST", fmt.Sprintf("/v1/asks/%d/answer", id), req, &v)
}

// Routes are the directions files may be transferred in.
func (c *Client) Routes(ctx context.Context) ([]api.Route, error) {
	var v []api.Route
	return v, c.do(ctx, "GET", "/v1/transfer-routes", nil, &v)
}

// AllowRoute lets agents ask for files to be moved from one isolation to
// another.
func (c *Client) AllowRoute(ctx context.Context, from, to string) (api.Route, error) {
	var v api.Route
	return v, c.do(ctx, "POST", "/v1/transfer-routes", api.Route{From: from, To: to}, &v)
}

// DenyRoute takes a route away.
func (c *Client) DenyRoute(ctx context.Context, from, to string) error {
	return c.do(ctx, "DELETE", "/v1/transfer-routes?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to), nil, nil)
}

// VolumeChecks are the reads of shared folders' disks that wait, the
// oldest first.
func (c *Client) VolumeChecks(ctx context.Context) ([]api.VolumeCheck, error) {
	var v []api.VolumeCheck
	return v, c.do(ctx, "GET", "/v1/volume-checks", nil, &v)
}

// SkipVolumeCheck has what waits on the read id go on without its folder
// until the read ends.
func (c *Client) SkipVolumeCheck(ctx context.Context, id string) (api.VolumeCheck, error) {
	var v api.VolumeCheck
	return v, c.do(ctx, "POST", "/v1/volume-checks/"+url.PathEscape(id)+"/skip", nil, &v)
}

// Mail is an agent's mail history, newest first: what it was sent and what
// it wrote.
func (c *Client) Mail(ctx context.Context, id string) ([]api.Mail, error) {
	var v []api.Mail
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/mail", nil, &v)
}

// DiscardMail takes one mail out of an agent's inbox unread.
func (c *Client) DiscardMail(ctx context.Context, id string, mail int64) error {
	return c.do(ctx, "DELETE", fmt.Sprintf("/v1/agents/%s/inbox/%d", url.PathEscape(id), mail), nil, nil)
}

// ClearInbox takes all of an agent's mail out of its inbox unread.
func (c *Client) ClearInbox(ctx context.Context, id string) (int, error) {
	var v api.Cleared
	return v.Removed, c.do(ctx, "DELETE", "/v1/agents/"+url.PathEscape(id)+"/inbox", nil, &v)
}

// Crons are an agent's crons, oldest first.
func (c *Client) Crons(ctx context.Context, id string) (api.Crons, error) {
	var v api.Crons
	return v, c.do(ctx, "GET", "/v1/agents/"+url.PathEscape(id)+"/crons", nil, &v)
}

func (c *Client) AddCron(ctx context.Context, id string, req api.PutCron) (store.Cron, error) {
	var v store.Cron
	return v, c.do(ctx, "POST", "/v1/agents/"+url.PathEscape(id)+"/crons", req, &v)
}

func (c *Client) UpdateCron(ctx context.Context, id string, cron int64, req api.PutCron) (store.Cron, error) {
	var v store.Cron
	return v, c.do(ctx, "PATCH", fmt.Sprintf("/v1/agents/%s/crons/%d", url.PathEscape(id), cron), req, &v)
}

func (c *Client) DeleteCron(ctx context.Context, id string, cron int64) error {
	return c.do(ctx, "DELETE", fmt.Sprintf("/v1/agents/%s/crons/%d", url.PathEscape(id), cron), nil, nil)
}

func (c *Client) Events(ctx context.Context, id string, after int64) ([]event.Event, error) {
	var v []event.Event
	return v, c.do(ctx, "GET", fmt.Sprintf("/v1/agents/%s/events?after=%d", url.PathEscape(id), after), nil, &v)
}

// Follow streams an agent's events after `after` (history first, then live)
// until ctx ends or fn returns an error. An empty id follows every agent,
// live only.
func (c *Client) Follow(ctx context.Context, id string, after int64, fn func(event.Event) error) error {
	path := "/v1/events?follow=1"
	if id != "" {
		path = fmt.Sprintf("/v1/agents/%s/events?follow=1&after=%d", url.PathEscape(id), after)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://psps"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e api.Error
		json.NewDecoder(resp.Body).Decode(&e)
		return errors.New(e.Error)
	}
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	// typ is the event type of the event being read: events are the
	// unnamed ones; a named one (ready) is for browsers.
	typ := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		line = strings.TrimRight(line, "\n")
		if line == "" {
			typ = ""
			continue
		}
		if t, ok := strings.CutPrefix(line, "event: "); ok {
			typ = t
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || (typ != "" && typ != "message") {
			continue
		}
		var e event.Event
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

func (c *Client) Services(ctx context.Context) ([]api.Service, error) {
	var v []api.Service
	return v, c.do(ctx, "GET", "/v1/services", nil, &v)
}

func (c *Client) Envs(ctx context.Context, service string) ([]api.Env, error) {
	var v []api.Env
	return v, c.do(ctx, "GET", "/v1/envs?service="+url.QueryEscape(service), nil, &v)
}

func envPath(service, name string) string {
	return "/v1/envs/" + url.PathEscape(service) + "/" + url.PathEscape(name)
}

func (c *Client) AddEnv(ctx context.Context, service, name string, p proxy.Patch) (api.Env, error) {
	var v api.Env
	return v, c.do(ctx, "POST", envPath(service, name), p, &v)
}

func (c *Client) EditEnv(ctx context.Context, service, name string, p proxy.Patch) (api.Env, error) {
	var v api.Env
	return v, c.do(ctx, "PATCH", envPath(service, name), p, &v)
}

func (c *Client) RenameEnv(ctx context.Context, service, name, to string) (api.Env, error) {
	var v api.Env
	return v, c.do(ctx, "POST", envPath(service, name)+"/rename", api.EnvRename{Name: to}, &v)
}

func (c *Client) DeleteEnv(ctx context.Context, service, name string, force bool) error {
	q := ""
	if force {
		q = "?force=1"
	}
	return c.do(ctx, "DELETE", envPath(service, name)+q, nil, nil)
}

// SetSecret stores an env's credential; nil removes it.
func (c *Client) SetSecret(ctx context.Context, service, name string, values map[string]string) error {
	if values == nil {
		return c.do(ctx, "DELETE", envPath(service, name)+"/secret", nil, nil)
	}
	return c.do(ctx, "PUT", envPath(service, name)+"/secret", values, nil)
}

func (c *Client) StartLogin(ctx context.Context, service, name, redirect string) (api.Login, error) {
	var v api.Login
	return v, c.do(ctx, "POST", envPath(service, name)+"/login", api.LoginStart{Redirect: redirect}, &v)
}

func (c *Client) FinishLogin(ctx context.Context, service, name, id, callback string) error {
	return c.do(ctx, "POST", envPath(service, name)+"/login/"+url.PathEscape(id), api.LoginFinish{Callback: callback}, nil)
}

func (c *Client) Choices(ctx context.Context, service, field string, req api.ChoicesRequest) ([]proxy.Choice, error) {
	var v []proxy.Choice
	return v, c.do(ctx, "POST", "/v1/services/"+url.PathEscape(service)+"/choices/"+url.PathEscape(field), req, &v)
}

func (c *Client) CheckEnv(ctx context.Context, service, name string) (api.Check, error) {
	var v api.Check
	return v, c.do(ctx, "POST", envPath(service, name)+"/check", nil, &v)
}

func (c *Client) Exposures(ctx context.Context, iso string) ([]api.Exposure, error) {
	var v []api.Exposure
	return v, c.do(ctx, "GET", "/v1/isolations/"+url.PathEscape(iso)+"/services", nil, &v)
}

func (c *Client) Expose(ctx context.Context, iso, service string, req api.Expose) (api.Exposure, error) {
	var v api.Exposure
	return v, c.do(ctx, "PUT", "/v1/isolations/"+url.PathEscape(iso)+"/services/"+url.PathEscape(service), req, &v)
}

func (c *Client) Unexpose(ctx context.Context, iso, service string) error {
	return c.do(ctx, "DELETE", "/v1/isolations/"+url.PathEscape(iso)+"/services/"+url.PathEscape(service), nil, nil)
}

func (c *Client) CustomServices(ctx context.Context) ([]api.CustomService, error) {
	var v []api.CustomService
	return v, c.do(ctx, "GET", "/v1/custom", nil, &v)
}

func (c *Client) ScanCustom(ctx context.Context, req api.CustomSource) (api.CustomScan, error) {
	var v api.CustomScan
	return v, c.do(ctx, "POST", "/v1/custom/scan", req, &v)
}

func (c *Client) CustomSources(ctx context.Context) ([]api.SavedSource, error) {
	var v []api.SavedSource
	return v, c.do(ctx, "GET", "/v1/custom/sources", nil, &v)
}

func (c *Client) AddCustomSource(ctx context.Context, req api.CustomSource) (api.SourceAdded, error) {
	var v api.SourceAdded
	return v, c.do(ctx, "POST", "/v1/custom/sources", req, &v)
}

func (c *Client) ForgetCustomSource(ctx context.Context, id int64) error {
	return c.do(ctx, "DELETE", "/v1/custom/sources/"+strconv.FormatInt(id, 10), nil, nil)
}

func (c *Client) InstallCustom(ctx context.Context, req api.CustomInstall) ([]api.CustomService, error) {
	var v []api.CustomService
	return v, c.do(ctx, "POST", "/v1/custom", req, &v)
}

func (c *Client) UpdateCustom(ctx context.Context, name string, req api.CustomUpdate) (api.CustomService, error) {
	var v api.CustomService
	return v, c.do(ctx, "POST", "/v1/custom/"+url.PathEscape(name)+"/update", req, &v)
}

func (c *Client) RemoveCustom(ctx context.Context, name string, force bool) error {
	q := ""
	if force {
		q = "?force=1"
	}
	return c.do(ctx, "DELETE", "/v1/custom/"+url.PathEscape(name)+q, nil, nil)
}

func (c *Client) RunCustom(ctx context.Context, name string, req api.CustomRunRequest) (api.CustomRun, error) {
	var v api.CustomRun
	return v, c.do(ctx, "POST", "/v1/custom/"+url.PathEscape(name)+"/run", req, &v)
}

func (c *Client) CustomRuns(ctx context.Context, service, iso string, limit int) ([]api.CustomRun, error) {
	var v []api.CustomRun
	q := url.Values{}
	if service != "" {
		q.Set("service", service)
	}
	if iso != "" {
		q.Set("isolation", iso)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return v, c.do(ctx, "GET", "/v1/custom/runs?"+q.Encode(), nil, &v)
}

func (c *Client) CustomRun(ctx context.Context, id int64, wait int) (api.CustomRun, error) {
	var v api.CustomRun
	return v, c.do(ctx, "GET", fmt.Sprintf("/v1/custom/runs/%d?wait=%d", id, wait), nil, &v)
}

func (c *Client) CancelCustomRun(ctx context.Context, id int64) (api.CustomRun, error) {
	var v api.CustomRun
	return v, c.do(ctx, "POST", fmt.Sprintf("/v1/custom/runs/%d/cancel", id), nil, &v)
}
