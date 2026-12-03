package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/shim"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// Every command psps runs in an isolation is a `container exec`, and
// container (1.7) starts each under one lock for all its containers, held
// until the VM takes the command up, or for 30s when it does not
// (ContainersService.startProcess). A VM that stops answering so holds up
// the commands of every isolation, and the more it is asked the longer: a
// command psps gives up on after 5s keeps the lock its 30s all the same.
// So a VM seen not to answer is asked nothing more until it answers again.
// Whether it does is asked with container stats, which reaches the VM
// without that lock.

// vmGate is what is known of one container's VM.
type vmGate struct {
	checked time.Time
	stuck   bool
	asking  chan struct{} // closed when the question under way is answered
}

// gatedCLI is the container runtime, but refusing at once what would run
// in a VM that does not answer.
type gatedCLI struct {
	Containers
	ctx context.Context
	// ttl is how long an answer holds; timeout how long one is waited for.
	ttl, timeout time.Duration

	mu  sync.Mutex
	vms map[string]*vmGate
}

func newGatedCLI(ctx context.Context, cli Containers) *gatedCLI {
	return &gatedCLI{Containers: cli, ctx: ctx, ttl: healthTTL, timeout: healthTimeout, vms: map[string]*vmGate{}}
}

func (g *gatedCLI) vm(container string) *vmGate {
	v := g.vms[container]
	if v == nil {
		v = &vmGate{}
		g.vms[container] = v
	}
	return v
}

// ask starts the question to container's VM, unless one is under way;
// g.mu is held.
func (g *gatedCLI) ask(container string, v *vmGate) chan struct{} {
	if v.asking != nil {
		return v.asking
	}
	done := make(chan struct{})
	v.asking = done
	go func() {
		actx, cancel := context.WithTimeout(g.ctx, g.timeout)
		g.Containers.Answers(actx, container)
		// Only no answer at all is a VM not answering: one that is not
		// running says so, and what would run in it fails by itself.
		stuck := errors.Is(actx.Err(), context.DeadlineExceeded) && g.ctx.Err() == nil
		cancel()
		g.mu.Lock()
		v.stuck, v.checked, v.asking = stuck, time.Now(), nil
		g.mu.Unlock()
		close(done)
	}()
	return done
}

// answers asks container's VM whether it answers, and waits for it: one
// question at a time, however many ask.
func (g *gatedCLI) answers(ctx context.Context, container string) bool {
	g.mu.Lock()
	v := g.vm(container)
	done := g.ask(container, v)
	g.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !v.stuck
}

// allow says whether a command may run in container. One whose VM answered
// lately may, and is asked again in the background once that is old; one
// that did not may not, but is asked again, once at a time, when that is.
func (g *gatedCLI) allow(ctx context.Context, container string) error {
	if container == store.HostContainer {
		return nil
	}
	g.mu.Lock()
	v := g.vm(container)
	stale := time.Since(v.checked) >= g.ttl
	if !v.stuck {
		if stale {
			g.ask(container, v)
		}
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()
	if stale && g.answers(ctx, container) {
		return nil
	}
	return fmt.Errorf("container %s: its VM did not answer in %s; nothing is run in it until it does, as each try holds up every isolation's commands (psps iso kill ends it)", container, g.timeout)
}

// forget drops what is known of a container whose VM is replaced.
func (g *gatedCLI) forget(container string) {
	g.mu.Lock()
	delete(g.vms, container)
	g.mu.Unlock()
}

func (g *gatedCLI) Start(ctx context.Context, name string) error {
	g.forget(name)
	return g.Containers.Start(ctx, name)
}

func (g *gatedCLI) Remove(ctx context.Context, name string) error {
	g.forget(name)
	return g.Containers.Remove(ctx, name)
}

func (g *gatedCLI) Create(ctx context.Context, container, image string, cpus int, memory string, swap bool, network string, mounts []isolation.Mount) error {
	g.forget(container)
	return g.Containers.Create(ctx, container, image, cpus, memory, swap, network, mounts)
}

func (g *gatedCLI) Kill(ctx context.Context, container string) ([]int, error) {
	pids, err := g.Containers.Kill(ctx, container)
	g.forget(container)
	return pids, err
}

func (g *gatedCLI) RunAsAgent(ctx context.Context, container string, argv ...string) (string, error) {
	if err := g.allow(ctx, container); err != nil {
		return "", err
	}
	return g.Containers.RunAsAgent(ctx, container, argv...)
}

func (g *gatedCLI) RunAsRoot(ctx context.Context, container string, argv ...string) (string, error) {
	if err := g.allow(ctx, container); err != nil {
		return "", err
	}
	return g.Containers.RunAsRoot(ctx, container, argv...)
}

func (g *gatedCLI) ShimDialer(container string) shim.Dialer {
	dial := g.Containers.ShimDialer(container)
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		if err := g.allow(ctx, container); err != nil {
			return nil, err
		}
		return dial(ctx)
	}
}

func (g *gatedCLI) Probe(ctx context.Context, container string, targets []string) (isolation.ProbeResult, error) {
	if err := g.allow(ctx, container); err != nil {
		return isolation.ProbeResult{}, err
	}
	return g.Containers.Probe(ctx, container, targets)
}

func (g *gatedCLI) DialTunnel(ctx context.Context, container string) (isolation.TunnelConn, error) {
	if err := g.allow(ctx, container); err != nil {
		return nil, err
	}
	return g.Containers.DialTunnel(ctx, container)
}

func (g *gatedCLI) Sync(ctx context.Context, container string, req shimproto.SyncRequest) (shimproto.SyncResult, error) {
	if err := g.allow(ctx, container); err != nil {
		return shimproto.SyncResult{}, err
	}
	return g.Containers.Sync(ctx, container, req)
}

func (g *gatedCLI) StartAsAgent(ctx context.Context, container string, env []string, argv ...string) (isolation.Proc, error) {
	if err := g.allow(ctx, container); err != nil {
		return isolation.Proc{}, err
	}
	return g.Containers.StartAsAgent(ctx, container, env, argv...)
}

func (g *gatedCLI) EvalReset(ctx context.Context, container string, wipe bool) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.EvalReset(ctx, container, wipe)
}

func (g *gatedCLI) CopyToEval(ctx context.Context, from, dir, to string) error {
	if err := g.allowBoth(ctx, from, to); err != nil {
		return err
	}
	return g.Containers.CopyToEval(ctx, from, dir, to)
}

func (g *gatedCLI) EvalStart(ctx context.Context, container, run string, r isolation.EvalRun) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.EvalStart(ctx, container, run, r)
}

func (g *gatedCLI) EvalPoll(ctx context.Context, container, run string, max int) (isolation.EvalState, error) {
	if err := g.allow(ctx, container); err != nil {
		return isolation.EvalState{}, err
	}
	return g.Containers.EvalPoll(ctx, container, run, max)
}

func (g *gatedCLI) EvalStop(ctx context.Context, container, run string) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.EvalStop(ctx, container, run)
}

func (g *gatedCLI) EvalForget(ctx context.Context, container, run string) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.EvalForget(ctx, container, run)
}

func (g *gatedCLI) JobPrepare(ctx context.Context, container, id string, p isolation.JobPrep) (bool, error) {
	if err := g.allow(ctx, container); err != nil {
		return false, err
	}
	return g.Containers.JobPrepare(ctx, container, id, p)
}

func (g *gatedCLI) JobCopy(ctx context.Context, from, dir, to, id string, lim isolation.CopyLimits) (isolation.CopyStats, error) {
	if err := g.allowBoth(ctx, from, to); err != nil {
		return isolation.CopyStats{}, err
	}
	return g.Containers.JobCopy(ctx, from, dir, to, id, lim)
}

func (g *gatedCLI) JobStart(ctx context.Context, container, id string, meta []byte, argv []string) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.JobStart(ctx, container, id, meta, argv)
}

func (g *gatedCLI) JobPoll(ctx context.Context, container, id string) (isolation.JobState, error) {
	if err := g.allow(ctx, container); err != nil {
		return isolation.JobState{}, err
	}
	return g.Containers.JobPoll(ctx, container, id)
}

func (g *gatedCLI) JobCollect(ctx context.Context, container, id string, maxResult, maxLog int) ([]byte, string, error) {
	if err := g.allow(ctx, container); err != nil {
		return nil, "", err
	}
	return g.Containers.JobCollect(ctx, container, id, maxResult, maxLog)
}

func (g *gatedCLI) JobSignal(ctx context.Context, container, id string, kill bool) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.JobSignal(ctx, container, id, kill)
}

func (g *gatedCLI) JobForget(ctx context.Context, container, id string) error {
	if err := g.allow(ctx, container); err != nil {
		return err
	}
	return g.Containers.JobForget(ctx, container, id)
}

func (g *gatedCLI) TransferStat(ctx context.Context, container, path string) (int64, string, error) {
	if err := g.allow(ctx, container); err != nil {
		return 0, "", err
	}
	return g.Containers.TransferStat(ctx, container, path)
}

func (g *gatedCLI) Transfer(ctx context.Context, from, path, to, name, part string, size int64, sum string) error {
	if err := g.allowBoth(ctx, from, to); err != nil {
		return err
	}
	return g.Containers.Transfer(ctx, from, path, to, name, part, size, sum)
}

func (g *gatedCLI) allowBoth(ctx context.Context, a, b string) error {
	if err := g.allow(ctx, a); err != nil {
		return err
	}
	return g.allow(ctx, b)
}
