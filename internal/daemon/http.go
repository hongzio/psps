package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

// Handler is the daemon's HTTP API. The TUI reaches it over the unix socket
// and the web UI will over TCP; both see the same routes.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		reply(w, api.Health{OK: true, Version: api.Version, PID: os.Getpid(), Web: m.webURL, WebError: m.webErr}, nil)
	})

	mux.HandleFunc("GET /v1/isolations", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Isolations(r.Context())
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/isolations/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Isolation(r.Context(), r.PathValue("name"))
		reply(w, v, err)
	})
	// Creating, resizing and upgrading an isolation run to the end once
	// asked, whoever asked going away: a reload of the web page or a CLI
	// interrupted would otherwise kill the image build halfway, or leave
	// an isolation whose container was removed and never replaced.
	mux.HandleFunc("POST /v1/isolations", func(w http.ResponseWriter, r *http.Request) {
		var req api.CreateIsolation
		if !decode(w, r, &req) {
			return
		}
		v, err := m.CreateIsolation(context.WithoutCancel(r.Context()), req, nil)
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/isolations/{name}", func(w http.ResponseWriter, r *http.Request) {
		var req api.UpdateIsolation
		if !decode(w, r, &req) {
			return
		}
		v, err := m.UpdateIsolation(context.WithoutCancel(r.Context()), r.PathValue("name"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/upgrade", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.UpgradeIsolation(context.WithoutCancel(r.Context()), r.PathValue("name"), nil)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/migrate", func(w http.ResponseWriter, r *http.Request) {
		var req api.MigrateIsolation
		if !decode(w, r, &req) {
			return
		}
		v, err := m.MigrateIsolation(context.WithoutCancel(r.Context()), r.PathValue("name"), req.Runtime, req.Purge, nil)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/start", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.StartIsolation(context.WithoutCancel(r.Context()), r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/kill", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.KillIsolation(r.Context(), r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/verify", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Verify(r.Context(), r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/isolations/{name}", func(w http.ResponseWriter, r *http.Request) {
		err := m.DeleteIsolation(r.Context(), r.PathValue("name"), r.URL.Query().Get("purge") == "1")
		reply(w, nil, err)
	})
	mux.HandleFunc("PATCH /v1/isolations/{name}/env", func(w http.ResponseWriter, r *http.Request) {
		var req api.SetEnv
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.SetEnv(r.PathValue("name"), req))
	})

	mux.HandleFunc("GET /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Accounts()
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/account-kinds", func(w http.ResponseWriter, r *http.Request) {
		reply(w, api.AccountKinds, nil)
	})
	putAccount := func(create bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req api.PutAccount
			if !decode(w, r, &req) {
				return
			}
			v, err := m.PutAccount(r.PathValue("name"), req, create)
			reply(w, v, err)
		}
	}
	mux.HandleFunc("POST /v1/accounts/{name}", putAccount(true))
	mux.HandleFunc("PATCH /v1/accounts/{name}", putAccount(false))
	mux.HandleFunc("DELETE /v1/accounts/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.DeleteAccount(r.PathValue("name"), r.URL.Query().Get("force") == "1"))
	})
	mux.HandleFunc("PUT /v1/isolations/{name}/clis/{tool}/account", func(w http.ResponseWriter, r *http.Request) {
		var req api.UseAccount
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.UseAccount(r.PathValue("name"), r.PathValue("tool"), req.Account))
	})

	mux.HandleFunc("GET /v1/isolations/{name}/clis", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CLIs(r.Context(), r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/clis/{tool}/login", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.StartCLILogin(r.Context(), r.PathValue("name"), r.PathValue("tool"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/isolations/{name}/clis/{tool}/login", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CLILogin(r.PathValue("name"), r.PathValue("tool"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/isolations/{name}/clis/{tool}/login/code", func(w http.ResponseWriter, r *http.Request) {
		var req api.CLICode
		if !decode(w, r, &req) {
			return
		}
		v, err := m.SendCLICode(r.Context(), r.PathValue("name"), r.PathValue("tool"), req.Code)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/isolations/{name}/clis/{tool}/login", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.CancelCLILogin(r.PathValue("name"), r.PathValue("tool")))
	})
	mux.HandleFunc("POST /v1/isolations/{name}/clis/{tool}/logout", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.CLILogout(r.Context(), r.PathValue("name"), r.PathValue("tool")))
	})

	mux.HandleFunc("GET /v1/services", func(w http.ResponseWriter, r *http.Request) {
		reply(w, m.Services(), nil)
	})
	mux.HandleFunc("GET /v1/custom", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CustomList()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/custom/scan", func(w http.ResponseWriter, r *http.Request) {
		var req api.CustomSource
		if !decode(w, r, &req) {
			return
		}
		v, err := m.ScanCustom(r.Context(), req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/custom/sources", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CustomSources()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/custom/sources", func(w http.ResponseWriter, r *http.Request) {
		var req api.CustomSource
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AddCustomSource(r.Context(), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/custom/sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a source's number", r.PathValue("id"))))
			return
		}
		reply(w, nil, m.ForgetCustomSource(id))
	})
	mux.HandleFunc("POST /v1/custom", func(w http.ResponseWriter, r *http.Request) {
		var req api.CustomInstall
		if !decode(w, r, &req) {
			return
		}
		v, err := m.InstallCustom(r.Context(), req)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/custom/{name}/update", func(w http.ResponseWriter, r *http.Request) {
		var req api.CustomUpdate
		if !decode(w, r, &req) {
			return
		}
		v, err := m.UpdateCustom(r.Context(), r.PathValue("name"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/custom/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.RemoveCustom(r.Context(), r.PathValue("name"), r.URL.Query().Get("force") == "1"))
	})
	mux.HandleFunc("POST /v1/custom/{name}/run", func(w http.ResponseWriter, r *http.Request) {
		var req api.CustomRunRequest
		if !decode(w, r, &req) {
			return
		}
		v, err := m.RunCustomAs(r.Context(), r.PathValue("name"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/custom/runs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		v, err := m.CustomRuns(q.Get("service"), q.Get("isolation"), limit)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/custom/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a run number", r.PathValue("id"))))
			return
		}
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		v, err := m.CustomRunOf(r.Context(), id, wait)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/custom/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a run number", r.PathValue("id"))))
			return
		}
		v, err := m.CancelCustomRun(id)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/envs", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Envs(r.URL.Query().Get("service"))
		reply(w, v, err)
	})
	putEnv := func(create bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var p proxy.Patch
			if !decode(w, r, &p) {
				return
			}
			v, err := m.PutEnv(r.Context(), r.PathValue("service"), r.PathValue("name"), p, create)
			reply(w, v, err)
		}
	}
	mux.HandleFunc("POST /v1/envs/{service}/{name}", putEnv(true))
	mux.HandleFunc("PATCH /v1/envs/{service}/{name}", putEnv(false))
	mux.HandleFunc("DELETE /v1/envs/{service}/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.DeleteEnv(r.Context(), r.PathValue("service"), r.PathValue("name"), r.URL.Query().Get("force") == "1"))
	})
	mux.HandleFunc("POST /v1/envs/{service}/{name}/rename", func(w http.ResponseWriter, r *http.Request) {
		var req api.EnvRename
		if !decode(w, r, &req) {
			return
		}
		v, err := m.RenameEnv(r.Context(), r.PathValue("service"), r.PathValue("name"), req.Name)
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/envs/{service}/{name}/secret", func(w http.ResponseWriter, r *http.Request) {
		var v map[string]string
		if !decode(w, r, &v) {
			return
		}
		if v == nil {
			v = map[string]string{}
		}
		reply(w, nil, m.SetSecret(r.PathValue("service"), r.PathValue("name"), v))
	})
	mux.HandleFunc("DELETE /v1/envs/{service}/{name}/secret", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.SetSecret(r.PathValue("service"), r.PathValue("name"), nil))
	})
	mux.HandleFunc("POST /v1/envs/{service}/{name}/login", func(w http.ResponseWriter, r *http.Request) {
		var req api.LoginStart
		if !decode(w, r, &req) {
			return
		}
		v, err := m.StartLogin(r.Context(), r.PathValue("service"), r.PathValue("name"), req.Redirect)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/envs/{service}/{name}/login/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req api.LoginFinish
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.FinishLogin(r.Context(), r.PathValue("service"), r.PathValue("name"), r.PathValue("id"), req.Callback))
	})
	mux.HandleFunc("POST /v1/services/{service}/choices/{field}", func(w http.ResponseWriter, r *http.Request) {
		var req api.ChoicesRequest
		if !decode(w, r, &req) {
			return
		}
		v, err := m.Choices(r.Context(), r.PathValue("service"), r.PathValue("field"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/envs/{service}/{name}/check", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CheckEnv(r.Context(), r.PathValue("service"), r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/isolations/{name}/services", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Exposures(r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/isolations/{name}/services/{service}", func(w http.ResponseWriter, r *http.Request) {
		var req api.Expose
		if !decode(w, r, &req) {
			return
		}
		v, err := m.Expose(r.Context(), r.PathValue("name"), r.PathValue("service"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/isolations/{name}/services/{service}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.Unexpose(r.Context(), r.PathValue("name"), r.PathValue("service")))
	})

	mux.HandleFunc("GET /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Agents()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		var req api.CreateAgent
		if !decode(w, r, &req) {
			return
		}
		a, err := m.CreateAgent(r.Context(), req)
		if err != nil {
			reply(w, nil, err)
			return
		}
		v, err := m.Agent(a.ID)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Agent(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req api.UpdateAgent
		if !decode(w, r, &req) {
			return
		}
		v, err := m.UpdateAgent(r.PathValue("id"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/events", m.handleEvents)
	mux.HandleFunc("GET /v1/agents/{id}/outputs", m.handleOutputs)
	mux.HandleFunc("GET /v1/events", m.handleEvents)
	mux.HandleFunc("GET /v1/changes", m.handleChanges)
	mux.HandleFunc("POST /v1/agents/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxMessageBytes)
		m.countUpload(r)
		var req api.Message
		if !decode(w, r, &req) {
			return
		}
		v, err := m.MessageOnce(r.Context(), r.PathValue("id"), req)
		reply(w, v, err)
	})
	// A file sent with a message, by the name it is kept under: the same
	// bytes for good. An image is shown; any other file is only ever
	// downloaded, under the name it was sent with, so none is run as a
	// page of the daemon's.
	mux.HandleFunc("GET /v1/attachments/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		path, err := m.AttachmentPath(name)
		if err != nil {
			reply(w, nil, err)
			return
		}
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			reply(w, nil, fmt.Errorf("file %s: %w", name, store.ErrNotFound))
			return
		}
		if err != nil {
			reply(w, nil, err)
			return
		}
		defer f.Close()
		if event.IsImage(name) {
			w.Header().Set("Content-Type", imageTypes[filepath.Ext(path)])
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": event.AttachmentName(name)}))
		}
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, "", time.Time{}, f)
	})
	mux.HandleFunc("GET /v1/agents/{id}/commands", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Commands(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/isolations/{name}/dirs", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Dirs(r.Context(), r.PathValue("name"), r.URL.Query().Get("path"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/isolations/{name}/models", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Models(r.PathValue("name"), driver.Kind(r.URL.Query().Get("kind")))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/admin", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Admin()
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/admin", func(w http.ResponseWriter, r *http.Request) {
		var req api.SetAdmin
		if !decode(w, r, &req) {
			return
		}
		v, err := m.SetAdmin(r.Context(), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/admin", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.StopAdmin(r.Context())
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/autocompact", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Autocompact()
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/autocompact", func(w http.ResponseWriter, r *http.Request) {
		var req api.Autocompact
		if !decode(w, r, &req) {
			return
		}
		v, err := m.SetAutocompact(req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/admin/dirs", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.HostDirs(r.URL.Query().Get("path"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/services/{service}/dirs", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.ServiceDirs(r.PathValue("service"), r.URL.Query().Get("field"), r.URL.Query().Get("path"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Files(r.Context(), r.PathValue("id"), r.URL.Query().Get("root"), r.URL.Query().Get("dir"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.File(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/tasks/{task}/output", func(w http.ResponseWriter, r *http.Request) {
		from := int64(-1)
		if f := r.URL.Query().Get("from"); f != "" {
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil {
				reply(w, nil, badRequest(fmt.Errorf("from: %w", err)))
				return
			}
			from = n
		}
		v, err := m.TaskOutput(r.Context(), r.PathValue("id"), r.PathValue("task"), r.URL.Query().Get("file"), from)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/page", m.servePage)
	mux.HandleFunc("GET /v1/agents/{id}/download", m.serveDownload)
	mux.HandleFunc("POST /v1/agents/{id}/stat", func(w http.ResponseWriter, r *http.Request) {
		var req api.StatFiles
		if !decode(w, r, &req) {
			return
		}
		v, err := m.StatFiles(r.Context(), r.PathValue("id"), req.Paths)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/branch", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Branch(r.Context(), r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/rewind", func(w http.ResponseWriter, r *http.Request) {
		var req api.Rewind
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.Rewind(r.PathValue("id"), req.Event, req.Text))
	})
	mux.HandleFunc("POST /v1/agents/{id}/approvals/{approval}", func(w http.ResponseWriter, r *http.Request) {
		var req api.Decision
		if !decode(w, r, &req) {
			return
		}
		d, err := driver.ParseDecision(string(req.Decision))
		if err != nil {
			reply(w, nil, badRequest(err))
			return
		}
		reply(w, nil, m.Approve(r.PathValue("id"), r.PathValue("approval"), d, req.Answers))
	})
	mux.HandleFunc("POST /v1/agents/{id}/interrupt", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.Interrupt(r.PathValue("id")))
	})
	mux.HandleFunc("POST /v1/agents/{id}/reload", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.Reload(r.PathValue("id")))
	})
	mux.HandleFunc("PUT /v1/agents/{id}/options", func(w http.ResponseWriter, r *http.Request) {
		var req driver.Options
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.SetOptions(r.PathValue("id"), req))
	})
	mux.HandleFunc("GET /v1/agents/{id}/inbox", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Inbox(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/watches", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.AgentWatches(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/watches/{watch}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("watch"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a watch number", r.PathValue("watch"))))
			return
		}
		reply(w, nil, m.DropWatch(id))
	})
	mux.HandleFunc("GET /v1/agents/{id}/mail", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Mail(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/agents/{id}/inbox", func(w http.ResponseWriter, r *http.Request) {
		n, err := m.ClearInbox(r.PathValue("id"))
		reply(w, api.Cleared{Removed: n}, err)
	})
	mux.HandleFunc("DELETE /v1/agents/{id}/inbox/{mail}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("mail"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a mail number", r.PathValue("mail"))))
			return
		}
		reply(w, nil, m.DiscardMail(r.PathValue("id"), id))
	})
	mux.HandleFunc("GET /v1/agents/{id}/crons", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Crons(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/crons", func(w http.ResponseWriter, r *http.Request) {
		var req api.PutCron
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AddCron(r.PathValue("id"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}/crons/{cron}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := cronID(w, r)
		var req api.PutCron
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.UpdateCron(r.PathValue("id"), id, req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/agents/{id}/crons/{cron}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := cronID(w, r); ok {
			reply(w, nil, m.DeleteCron(r.PathValue("id"), id))
		}
	})
	mux.HandleFunc("GET /v1/agents/{id}/todos", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Todos(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/todos", func(w http.ResponseWriter, r *http.Request) {
		var req api.AddTodo
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AddTodo(r.PathValue("id"), req.Text, req.Auto)
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}/todos/{todo}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("todo"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a todo number", r.PathValue("todo"))))
			return
		}
		var req api.PutTodo
		if !decode(w, r, &req) {
			return
		}
		if req.Auto == nil {
			reply(w, nil, badRequest(errors.New("nothing to change")))
			return
		}
		v, err := m.SetTodoAuto(r.PathValue("id"), id, *req.Auto)
		reply(w, v, err)
	})
	// Deleting a todo hands it back: whoever deletes it is the one to have it.
	mux.HandleFunc("DELETE /v1/agents/{id}/todos/{todo}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("todo"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a todo number", r.PathValue("todo"))))
			return
		}
		v, err := m.TakeTodo(r.PathValue("id"), id)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/asks", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.OpenAsks()
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/asks/{ask}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := askID(w, r); ok {
			v, err := m.GetAsk(id)
			reply(w, v, err)
		}
	})
	mux.HandleFunc("POST /v1/asks/{ask}/answer", func(w http.ResponseWriter, r *http.Request) {
		id, ok := askID(w, r)
		var req api.AnswerAsk
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.AnswerAsk(id, req)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/asks/{ask}/reply", func(w http.ResponseWriter, r *http.Request) {
		id, ok := askID(w, r)
		var req api.ReplyAsk
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.ReplyAsk(id, req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/transfer-routes", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Routes()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/transfer-routes", func(w http.ResponseWriter, r *http.Request) {
		var req api.Route
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AllowRoute(req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/transfer-routes", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		reply(w, nil, m.DenyRoute(api.Route{From: q.Get("from"), To: q.Get("to")}))
	})
	mux.HandleFunc("GET /v1/volume-checks", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.VolumeChecks()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/volume-checks/{id}/skip", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.SkipVolumeCheck(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/agents/{id}/asks", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.AgentAsks(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/kanban", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v, err := m.Kanban(q.Get("iso"), q.Get("board"), q.Get("status"))
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/kanban/log", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		var kinds []string
		if k := q.Get("kind"); k != "" {
			kinds = strings.Split(k, ",")
		}
		v, err := m.KanbanLog(q.Get("iso"), q.Get("board"), kinds, before, limit)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/kanban/cards", func(w http.ResponseWriter, r *http.Request) {
		var req api.NewCard
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AddKanbanCard(req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/kanban/cards/{card}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := m.kanbanCardID(w, r); ok {
			v, err := m.KanbanCard(id)
			reply(w, v, err)
		}
	})
	mux.HandleFunc("PATCH /v1/kanban/cards/{card}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := m.kanbanCardID(w, r)
		var req store.CardPatch
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.UpdateKanbanCard(id, req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/kanban/cards/{card}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := m.kanbanCardID(w, r); ok {
			v, err := m.DeleteKanbanCard(id, false)
			reply(w, v, err)
		}
	})
	mux.HandleFunc("POST /v1/kanban/cards/{card}/restore", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := m.kanbanCardID(w, r); ok {
			v, err := m.DeleteKanbanCard(id, true)
			reply(w, v, err)
		}
	})
	mux.HandleFunc("POST /v1/kanban/cards/{card}/check", func(w http.ResponseWriter, r *http.Request) {
		id, ok := m.kanbanCardID(w, r)
		var req api.CheckTask
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.CheckKanbanTask(id, req)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/kanban/cards/{card}/comments", func(w http.ResponseWriter, r *http.Request) {
		id, ok := m.kanbanCardID(w, r)
		var req api.KanbanText
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.AddKanbanComment(id, req.Text)
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/kanban/comments/{comment}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := kanbanCommentID(w, r)
		var req api.KanbanText
		if !ok || !decode(w, r, &req) {
			return
		}
		v, err := m.ChangeKanbanComment(id, &req.Text)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/kanban/comments/{comment}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := kanbanCommentID(w, r); ok {
			v, err := m.ChangeKanbanComment(id, nil)
			reply(w, v, err)
		}
	})
	mux.HandleFunc("GET /v1/bookmarks", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Bookmarks()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/bookmarks", func(w http.ResponseWriter, r *http.Request) {
		var req api.AddBookmark
		if !decode(w, r, &req) {
			return
		}
		v, err := m.AddBookmark(req.Agent, req.Event, req.Note, req.CreatedAt)
		reply(w, v, err)
	})
	bookmarkID := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.PathValue("bookmark"), 10, 64)
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("%q is not a bookmark number", r.PathValue("bookmark"))))
		}
		return id, err == nil
	}
	mux.HandleFunc("PATCH /v1/bookmarks/{bookmark}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := bookmarkID(w, r)
		if !ok {
			return
		}
		var req api.PutBookmark
		if !decode(w, r, &req) {
			return
		}
		if req.Note == nil {
			reply(w, nil, badRequest(errors.New("nothing to change")))
			return
		}
		v, err := m.SetBookmarkNote(id, *req.Note)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/bookmarks/{bookmark}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := bookmarkID(w, r); ok {
			reply(w, nil, m.DeleteBookmark(id))
		}
	})
	// The sidebar's order of a list, live, archived or a team's
	// ("team:<id>"): its lines from the top.
	mux.HandleFunc("GET /v1/agent-order", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Order()
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/agent-order/{list}", func(w http.ResponseWriter, r *http.Request) {
		var req api.AgentOrder
		if !decode(w, r, &req) {
			return
		}
		reply(w, nil, m.SetOrder(r.PathValue("list"), req.Lines))
	})
	// Teams group the sidebar's live agents; one is named by its name or
	// its ID.
	mux.HandleFunc("GET /v1/teams", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Teams()
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/teams", func(w http.ResponseWriter, r *http.Request) {
		var req api.PutTeam
		if !decode(w, r, &req) {
			return
		}
		v, err := m.CreateTeam(req.Name)
		reply(w, v, err)
	})
	mux.HandleFunc("PATCH /v1/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		var req api.PutTeam
		if !decode(w, r, &req) {
			return
		}
		v, err := m.RenameTeam(r.PathValue("team"), req.Name)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.DeleteTeam(r.PathValue("team")))
	})
	// A team's lead and its run (leads.go).
	mux.HandleFunc("GET /v1/teams/{team}/run", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.TeamRun(r.PathValue("team"))
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/teams/{team}/lead", func(w http.ResponseWriter, r *http.Request) {
		var req api.PutLead
		if !decode(w, r, &req) {
			return
		}
		v, err := m.SetLead(r.Context(), r.PathValue("team"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/teams/{team}/lead", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.ClearLead(r.PathValue("team")))
	})
	mux.HandleFunc("POST /v1/teams/{team}/eval", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.EvalTeam(r.PathValue("team")))
	})
	mux.HandleFunc("DELETE /v1/teams/{team}/eval", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.StopEval(r.PathValue("team")))
	})
	mux.HandleFunc("POST /v1/teams/{team}/review", func(w http.ResponseWriter, r *http.Request) {
		var req api.PostReview
		if !decode(w, r, &req) {
			return
		}
		v, err := m.DecideTeamReview(r.PathValue("team"), req)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/teams/{team}/best", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.ResetBest(r.PathValue("team")))
	})
	// Jobs (jobs.go): the runners' commands run on copies of a directory.
	mux.HandleFunc("GET /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Jobs(r.URL.Query().Get("live") != "")
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		var req api.PostJob
		if !decode(w, r, &req) {
			return
		}
		v, err := m.RunJob(req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		v, err := m.Job(r.Context(), r.PathValue("id"), wait)
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.CancelJob(r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, m.Archive(r.Context(), r.PathValue("id")))
	})
	mux.HandleFunc("POST /v1/agents/{id}/fork", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Fork(r.Context(), r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/detach", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Detach(r.Context(), r.PathValue("id"))
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/agents/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		v, err := m.Restore(r.Context(), r.PathValue("id"))
		reply(w, v, err)
	})
	// Every agent archived before a time, as RFC 3339: the asker fixes it
	// when it counts them, so what goes is what it counted. Its progress
	// comes as NDJSON: {"total":N}, a DeleteStep per agent, then
	// {"done":DeletedArchived}. The asker going away stops it before the
	// next agent.
	mux.HandleFunc("DELETE /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		before, err := time.Parse(time.RFC3339, r.URL.Query().Get("archived_before"))
		if err != nil {
			reply(w, nil, badRequest(fmt.Errorf("archived_before: an RFC 3339 time, as 2026-11-18T09:00:00Z")))
			return
		}
		flusher, _ := w.(http.Flusher)
		enc := json.NewEncoder(w)
		line := func(v any) {
			enc.Encode(v)
			if flusher != nil {
				flusher.Flush()
			}
		}
		started := func(total int) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-cache")
			line(map[string]int{"total": total})
		}
		res, err := m.DeleteArchived(r.Context(), before, r.URL.Query().Get("purge") == "1", started, func(s api.DeleteStep) { line(s) })
		if err != nil {
			// Before it started: nothing is written yet.
			reply(w, nil, err)
			return
		}
		line(map[string]api.DeletedArchived{"done": res})
	})
	mux.HandleFunc("DELETE /v1/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		kept, err := m.DeleteAgent(r.Context(), r.PathValue("id"), r.URL.Query().Get("purge") == "1")
		reply(w, api.DeletedAgent{KeptWorkspace: kept}, err)
	})
	return m.noteChanges(mux)
}

type httpError struct {
	code int
	err  error
}

func (e httpError) Error() string { return e.err.Error() }
func (e httpError) Unwrap() error { return e.err }

func badRequest(err error) error { return httpError{http.StatusBadRequest, err} }

func cronID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("cron"), 10, 64)
	if err != nil {
		reply(w, nil, badRequest(fmt.Errorf("%q is not a cron number", r.PathValue("cron"))))
		return 0, false
	}
	return id, true
}

func askID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("ask"), 10, 64)
	if err != nil {
		reply(w, nil, badRequest(fmt.Errorf("%q is not an ask number", r.PathValue("ask"))))
		return 0, false
	}
	return id, true
}

func (m *Manager) kanbanCardID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := m.resolveCard(r.PathValue("card"))
	if err != nil {
		reply(w, nil, err)
		return 0, false
	}
	return id, true
}

func kanbanCommentID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("comment"), 10, 64)
	if err != nil || id <= 0 {
		reply(w, nil, badRequest(fmt.Errorf("%q is not a comment number", r.PathValue("comment"))))
		return 0, false
	}
	return id, true
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		reply(w, nil, badRequest(fmt.Errorf("bad request body: %w", err)))
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusInternalServerError
		var he httpError
		switch {
		case errors.As(err, &he):
			code = he.code
		case errors.Is(err, store.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, store.ErrExists), errors.Is(err, store.ErrConflict):
			code = http.StatusConflict
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(api.Error{Error: err.Error()})
		return
	}
	if v == nil {
		v = map[string]bool{"ok": true}
	}
	json.NewEncoder(w).Encode(v)
}

// handleEvents serves an agent's stored history after ?after=N, as JSON, or
// as a server-sent event stream that continues live with ?follow=1. Without
// an agent in the path it follows every agent and has no history.
//
// ?tail=N serves only the history's end instead (store.EventsTail), before
// event ?before=ID if given: as JSON {events, earlier}, or followed, with
// earlier in the ready event. A long one is then read from its end, the
// rest fetched as it is scrolled up to.
//
// ?view=web serves an agent's events as the web draws them (webevents.go):
// slimmer, a tail not always from a turn's start (store.EventsWindow), and,
// followed, gone on with from the browser's Last-Event-ID.
func (m *Manager) handleEvents(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	if agentID != "" {
		a, err := m.Agent(agentID)
		if err != nil {
			reply(w, nil, err)
			return
		}
		agentID = a.ID
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	follow := r.URL.Query().Get("follow") == "1"
	webView := r.URL.Query().Get("view") == "web"
	if webView && agentID == "" {
		reply(w, nil, badRequest(errors.New("the web's view is of one agent")))
		return
	}
	if tail > 0 && (agentID == "" || after > 0 || follow && before > 0) {
		reply(w, nil, badRequest(errors.New("a tail is an agent's, from its end, before an event only unfollowed")))
		return
	}

	if !follow {
		if agentID == "" {
			reply(w, nil, badRequest(errors.New("history needs an agent")))
			return
		}
		if webView && tail > 0 {
			evs, earlier, asked, err := m.webTail(agentID, before, tail)
			if err != nil {
				reply(w, nil, err)
				return
			}
			replySized(w, webTail{Events: newWebView().events(evs), Earlier: earlier, Asked: asked})
			return
		}
		if tail > 0 {
			evs, earlier, err := m.store.EventsTail(agentID, before, tail)
			if evs == nil {
				evs = []event.Event{}
			}
			reply(w, api.EventsTail{Events: evs, Earlier: earlier}, err)
			return
		}
		evs, err := m.store.Events(agentID, after, 0)
		if evs == nil {
			evs = []event.Event{}
		}
		if webView {
			reply(w, newWebView().events(evs), err)
			return
		}
		reply(w, evs, err)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		reply(w, nil, errors.New("streaming unsupported"))
		return
	}
	// Subscribe before reading history: an event committed in between is
	// then delivered twice and dropped by ID, never lost.
	sub := m.hub.subscribe(agentID)
	defer m.hub.unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	web := newWebStream(w, flusher.Flush)
	write := func(e event.Event) error {
		b, _ := json.Marshal(e)
		_, err := fmt.Fprintf(w, "data: %s\n\n", b)
		return err
	}
	if webView {
		write = web.write
		// Its connection was lost, and the browser asks again as it first
		// did: it has the history up to there.
		if id, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); id > 0 {
			after, tail = id, 0
		}
	}
	last := after
	if agentID != "" {
		var evs []event.Event
		var err error
		ready := historyStart{Earlier: new(bool)}
		switch {
		case webView && tail > 0:
			evs, *ready.Earlier, ready.Asked, err = m.webTail(agentID, 0, tail)
		case tail > 0:
			evs, *ready.Earlier, err = m.store.EventsTail(agentID, 0, tail)
		default:
			evs, err = m.store.Events(agentID, after, 0)
			if webView && after > 0 {
				ready.Earlier = nil
			}
		}
		if err != nil {
			return
		}
		// Sent as one: a flush for each would compress each alone.
		if webView {
			if web.history(evs, ready) != nil {
				return
			}
		} else {
			for _, e := range evs {
				if write(e) != nil {
					return
				}
			}
		}
		if len(evs) > 0 {
			last = evs[len(evs)-1].ID
		}
		// The history is all there: an agent with none has none, rather
		// than one still on its way.
		b, _ := json.Marshal(ready)
		if _, err := fmt.Fprintf(w, "event: ready\ndata: %s\n\n", b); err != nil {
			return
		}
	}
	flusher.Flush()
	send := func(e event.Event) error {
		if webView {
			return web.send(e)
		}
		err := write(e)
		flusher.Flush()
		return err
	}
	defer web.timer.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case e := <-sub.ch:
			if e.ID != 0 && e.ID <= last && agentID != "" {
				continue
			}
			if send(e) != nil {
				return
			}
			if e.ID > last {
				last = e.ID
			}
		case <-web.timer.C:
			if web.tick() != nil {
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-sub.gone:
			return
		case <-r.Context().Done():
			return
		}
	}
}
