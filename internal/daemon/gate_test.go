package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/api"
)

// answerStub is a container runtime whose stuck VMs answer nothing, a stats
// question or a command, until the caller gives up.
type answerStub struct {
	Containers
	mu         sync.Mutex
	stuck      map[string]bool
	slow       map[string]bool // its commands wait behind another VM's
	asked, ran map[string]int
}

func newAnswerStub() *answerStub {
	return &answerStub{stuck: map[string]bool{}, slow: map[string]bool{}, asked: map[string]int{}, ran: map[string]int{}}
}

// Preparing: none of its VMs is readying its disks.
func (s *answerStub) Preparing(string) (string, bool) { return "", false }

func (s *answerStub) setStuck(c string, v bool) {
	s.mu.Lock()
	s.stuck[c] = v
	s.mu.Unlock()
}

func (s *answerStub) counts(c string) (asked, ran int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[c], s.ran[c]
}

func (s *answerStub) Answers(ctx context.Context, c string) error {
	s.mu.Lock()
	s.asked[c]++
	stuck := s.stuck[c]
	s.mu.Unlock()
	if stuck {
		return hang(ctx)
	}
	return nil
}

func (s *answerStub) RunAsAgent(ctx context.Context, c string, argv ...string) (string, error) {
	s.mu.Lock()
	s.ran[c]++
	stuck := s.stuck[c] || s.slow[c]
	s.mu.Unlock()
	if stuck {
		return "", hang(ctx)
	}
	return "MemTotal: 1000 kB\nMemAvailable: 900 kB\n---\n", nil
}

func testGate(cli Containers) *gatedCLI {
	g := newGatedCLI(context.Background(), cli)
	g.ttl, g.timeout = time.Second, 100*time.Millisecond
	return g
}

// One VM that stops answering would hold up every isolation's commands, as
// container starts them all under one lock: it is asked nothing more, once
// seen so, until it answers again, and then by one question at a time.
func TestAVMThatDoesNotAnswerIsAskedNothingUntilItDoes(t *testing.T) {
	s := newAnswerStub()
	g := testGate(s)
	s.setStuck("sim", true)

	// The first command goes, as nothing is known yet; the question asked
	// beside it finds the VM not answering.
	cctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	if _, err := g.RunAsAgent(cctx, "sim", "true"); err == nil {
		t.Fatal("a command ran in a stuck VM")
	}
	cancel()

	began := time.Now()
	for range 20 {
		_, err := g.RunAsAgent(context.Background(), "sim", "true")
		if err == nil || !strings.Contains(err.Error(), "psps iso kill") {
			t.Fatalf("a command in a VM seen not to answer: %v", err)
		}
	}
	if took := time.Since(began); took > 50*time.Millisecond {
		t.Fatalf("refusing took %s", took)
	}
	if asked, ran := s.counts("sim"); asked != 1 || ran != 1 {
		t.Fatalf("asked %d, ran %d", asked, ran)
	}
	// The other isolations' commands go on.
	if _, err := g.RunAsAgent(context.Background(), "dev", "true"); err != nil {
		t.Fatal(err)
	}

	// Once the answer is old, the VM is asked again, once however many
	// commands wait.
	time.Sleep(g.ttl)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.RunAsAgent(context.Background(), "sim", "true")
		}()
	}
	wg.Wait()
	if asked, ran := s.counts("sim"); asked != 2 || ran != 1 {
		t.Fatalf("asked again %d, ran %d", asked, ran)
	}

	// Answering again, it runs commands again.
	s.setStuck("sim", false)
	time.Sleep(g.ttl)
	if _, err := g.RunAsAgent(context.Background(), "sim", "true"); err != nil {
		t.Fatal(err)
	}

	// A VM killed and started is a new one: nothing is held against it.
	s.setStuck("sim", true)
	g.answers(context.Background(), "sim")
	g.forget("sim")
	s.setStuck("sim", false)
	if _, err := g.RunAsAgent(context.Background(), "sim", "true"); err != nil {
		t.Fatalf("after its VM was replaced: %v", err)
	}
}

// Only a VM that does not answer is said not to: a command that does not
// finish in one that does may be waiting behind another VM.
func TestOnlyAVMThatDoesNotAnswerIsSaidToBeStuck(t *testing.T) {
	s := newAnswerStub()
	g := testGate(s)
	m := &Manager{cli: g, gate: g}

	s.setStuck("sim", true)
	if h := m.probeHealth(context.Background(), "sim"); h.label != api.HealthStuck || h.about != "its VM did not answer in 100ms" {
		t.Fatalf("stuck: %+v", h)
	}
	if asked, ran := s.counts("sim"); asked != 1 || ran != 0 {
		t.Fatalf("stuck: asked %d, ran %d", asked, ran)
	}
	s.mu.Lock()
	s.slow["dev"] = true
	s.mu.Unlock()
	if h := m.probeHealth(context.Background(), "dev"); h.label != "" {
		t.Fatalf("answering, its command held up: %+v", h)
	}
}
