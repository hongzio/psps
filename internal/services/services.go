// Package services lists the credential proxies psps runs, and what is
// turned on per isolation the way they are: shared folders, the operator's
// skills, forwarded ports, mail between agents, the crons they set, the
// asks they leave the operator, the teams their leads run, and the kanban boards they keep.
package services

import (
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/askproxy"
	"github.com/hongzio/psps/internal/proxy/awsproxy"
	"github.com/hongzio/psps/internal/proxy/chproxy"
	"github.com/hongzio/psps/internal/proxy/controlproxy"
	"github.com/hongzio/psps/internal/proxy/cronproxy"
	"github.com/hongzio/psps/internal/proxy/ddproxy"
	"github.com/hongzio/psps/internal/proxy/gitproxy"
	"github.com/hongzio/psps/internal/proxy/grafanaproxy"
	"github.com/hongzio/psps/internal/proxy/jobproxy"
	"github.com/hongzio/psps/internal/proxy/kanbanproxy"
	"github.com/hongzio/psps/internal/proxy/kisproxy"
	"github.com/hongzio/psps/internal/proxy/linearproxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/proxy/notionproxy"
	"github.com/hongzio/psps/internal/proxy/pgproxy"
	"github.com/hongzio/psps/internal/proxy/portproxy"
	"github.com/hongzio/psps/internal/proxy/shareproxy"
	"github.com/hongzio/psps/internal/proxy/skillproxy"
	"github.com/hongzio/psps/internal/proxy/slackproxy"
	"github.com/hongzio/psps/internal/proxy/teamproxy"
	"github.com/hongzio/psps/internal/proxy/todoproxy"
)

// Registry is every credential proxy, in the order they are listed.
func Registry() *proxy.Registry {
	return proxy.NewRegistry(
		gitproxy.Service{},
		awsproxy.Service{},
		pgproxy.Service{},
		chproxy.Service{},
		ddproxy.Service{},
		grafanaproxy.Service{},
		slackproxy.Service{},
		notionproxy.Service{},
		linearproxy.Service{},
		kisproxy.Service{},
		shareproxy.Service{},
		skillproxy.Service{},
		portproxy.Service{},
		mailproxy.Service{},
		cronproxy.Service{},
		todoproxy.Service{},
		askproxy.Service{},
		teamproxy.Service{},
		controlproxy.Service{},
		jobproxy.Service{},
		kanbanproxy.Service{},
	)
}
