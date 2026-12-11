package driver

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/shimproto"
)

// Claude speaks `claude -p` with stream-json on both sides: one JSON message
// per line, user messages in, transcript out. Options are command-line flags,
// so changing them means restarting the process with --resume, but for an
// approvals mode between ask and auto: the running process is told it with a
// set_permission_mode control request, and goes on in it. What it runs on is
// its command line's and those requests' answers, all in the log.
//
// Permission prompts use the control protocol the Agent SDK uses
// (`--permission-prompt-tool stdio`): a control_request arrives on stdout and
// a control_response answers it on stdin. Both allow and deny were verified
// against Claude Code 2.1.311 inside an isolation.

type clPending struct {
	requestID string
	publicID  string
	subtype   string
	input     json.RawMessage
	approval  bool // false: a control request psps answers with an error
	decision  Decision
	sent      bool
	// questions: an AskUserQuestion, which accepting answers.
	questions []event.Question
	answers   map[string]string
}

type claude struct {
	base
	sessionID string
	// sessionUsed: some generation initialised this session, so the next one
	// must --resume it rather than claim the id afresh.
	sessionUsed  bool
	gen          int
	pendingTurns int
	// tasks are those claude says run in the background (a shell, a
	// subagent, a monitor): they go on after a turn ends, and die with the
	// process. A subagent is among them while it runs, in the turn too.
	tasks   []Task
	tk      clTaskState
	queue   []Prompt
	pending []*clPending
	stop    bool
	// stopping: the turn running was told to stop, by an interrupt or a
	// decision that stops it. Claude ends such a turn in an error during
	// execution, which is the stop, not a failure.
	stopping  bool
	ctlSeq    int
	streamMsg string
	// prompts are the conversation's user messages; lastEntry is the uuid
	// of the newest transcript entry claude printed, which is where the
	// next message attaches.
	prompts   []prompt
	lastEntry string
	// compacted is the log record of the last compaction: claude resumes
	// the conversation from there, so an entry from before it is not one
	// --resume-session-at can find.
	compacted int64
	// rewind is asked for and not started yet; going is the generation
	// started with it, until claude's init shows the resume took.
	rewind *clRewind
	going  *clRewind
	// forking: this generation was started as a fork of forkOf, until
	// claude's init shows it took.
	forking bool
	// noted: the fork was sent clForkNote, before its first message.
	noted bool
	// asked: this generation was sent the initialize request, which
	// claude answers with its commands and models, whenever it is sent.
	// terminal are the commands it says need its terminal.
	asked    bool
	commands []Command
	models   []Choice
	terminal []string
	usage    Usage
	// running are the options this generation runs on, as its command line
	// and the modes it took since say; known once it started. switching is
	// a set_permission_mode it was sent and has not answered, refused one
	// it said no to, and sentMode the last psps wrote, which the log may
	// not show yet.
	running   Options
	known     bool
	switching *clSwitch
	refused   Approvals
	sentMode  Approvals
	// changed: the options were set since it started, for one whose command
	// line psps cannot read, which it replaces then as it always did.
	changed bool
}

type clSwitch struct {
	id   string
	mode Approvals
}

// clModes are the approvals modes a running claude switches between, as
// --permission-mode names them; the others start with a command line of
// their own (never without the prompt tool, default with no mode).
var clModes = map[Approvals]string{ApprovalsAsk: "manual", ApprovalsAuto: "auto"}

func clMode(name string) (Approvals, bool) {
	for a, n := range clModes {
		if n == name {
			return a, true
		}
	}
	return "", false
}

// clRunning are the options a claude command line runs on; false for one
// whose approvals psps cannot tell.
func clRunning(argv []string) (Options, bool) {
	after := func(flag string) string {
		if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
			return argv[i+1]
		}
		return ""
	}
	o := Options{Model: after("--model"), Effort: after("--effort")}
	mode, prompt := after("--permission-mode"), slices.Contains(argv, "--permission-prompt-tool")
	switch {
	case mode == "bypassPermissions" && !prompt:
		o.Approvals = ApprovalsNever
	case mode == "" && prompt:
		o.Approvals = ApprovalsDefault
	default:
		a, ok := clMode(mode)
		if !ok || !prompt {
			return o, false
		}
		o.Approvals = a
	}
	return o, true
}

// switchable is whether the agent's options differ from the running ones
// in an approvals mode alone that the process can be told, and has not
// refused. One started in default (claude's own settings, a mode of their
// choosing) is told ask or auto as well, which claude 2.1.319 takes; back
// to default it restarts, since no mode psps names is the settings' own.
func (c *claude) switchable() bool {
	r, o := c.running, c.opts
	_, from := clModes[r.approvals()]
	from = from || r.approvals() == ApprovalsDefault
	_, to := clModes[o.approvals()]
	return r.Model == o.Model && r.Effort == o.Effort && from && to && c.refused != o.approvals()
}

func (c *claude) stale() bool {
	if !c.alive {
		return false
	}
	if !c.known {
		return c.changed
	}
	r, o := c.running, c.opts
	if r.Model == o.Model && r.Effort == o.Effort && r.approvals() == o.approvals() {
		return false
	}
	return !c.switchable()
}

// clHidden are claude's commands psps keeps out of its list: /model and
// /effort are psps's to set, on the command line of each process, and
// /clear starts a session psps does not follow.
var clHidden = []string{"clear", "model", "effort"}

// clRewind is a generation that takes the conversation back: resumed up to
// a transcript entry, or, when the point is the session's start, a session
// of its own. Its command line is all the log keeps of it.
type clRewind struct {
	at      string // --resume-session-at; "" for a new session
	session string // that new session
	from    int64  // the first message it drops
	start   int64  // the generation's started record
	before  string // lastEntry before it, back if it fails
}

func newClaude(agentID, sessionID string, opts Options) *claude {
	if sessionID == "" {
		sessionID = newUUID()
	}
	return &claude{base: base{agent: agentID, opts: opts, status: event.StatusIdle}, sessionID: sessionID}
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Claude is handed a message's files, images or not, as their paths, for
// its Read tool, which shows it an image, a PDF or text and makes a big one
// small enough to send. An @path would attach one without a tool call, but
// claude leaves out, without a word, any file over 256 KB, as a screenshot
// often is (measured on 2.1.327). Messages before files were images only
// had a note of their own (clImagesHead).
const clImagesHead = "[psps: images with this message]"

func clFilesNote(paths []string) string {
	return filesNote(paths, "Look at each before you answer, with your Read tool where it opens one:")
}

// clFiles are the paths a message's files note names.
func clFiles(bs []clBlock) []string {
	var out []string
	for _, b := range bs {
		if b.Type != "text" {
			continue
		}
		if ps, ok := notePaths(b.Text, clImagesHead); ok {
			out = append(out, ps...)
		}
	}
	return out
}

// clFilesNoted says whether text is a files note.
func clFilesNoted(text string) bool {
	_, ok := notePaths(text, clImagesHead)
	return ok
}

// clForkNote tells a fork (a /btw subagent too) that the session it was
// copied from is still running. Claude, resuming a copy, says the
// background tasks the copy shows running "didn't finish before the
// previous session ended"; a fork that believed it stopped, killed and
// started again work the other session was doing. It goes before the
// fork's first message, a text block of its own that psps does not show:
// in the system prompt it would go unseen (claude sends a resumed
// conversation's recorded one) or, with no record, cost the copied
// conversation's prompt cache.
const clForkNote = `<system-reminder>
This session is a fork: it was copied from another Claude Code session, which has NOT ended and is still running alongside this one, on the same machine and resources.
- Everything the conversation shows started before the fork (background shells, monitors, subagents, processes, jobs on remote services) belongs to that other session and may still be running. A notification that such a task "didn't finish before the previous session ended", or was stopped or lost, means only that this session cannot see it; the task itself is very likely still running.
- Do not stop, kill, restart, clean up or take over that work, and do not redo it, unless the user asks you to in this session. If its state matters, look without changing anything and tell the user.
- Do only what the user asks in this session.
</system-reminder>`

func (c *claude) Command() []string {
	argv := []string{"claude", "-p",
		"--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages"}
	switch {
	case c.rewind != nil && c.rewind.at == "":
		argv = append(argv, "--session-id", c.rewind.session)
	case c.rewind != nil:
		// The session itself, not a fork: its transcript entries keep
		// their uuids, so an earlier message stays reachable.
		argv = append(argv, "--resume", c.sessionID, "--resume-session-at", c.rewind.at)
	case c.sessionUsed:
		argv = append(argv, "--resume", c.sessionID)
	case c.forkOf != "":
		// A copy of that session, under the id this one is to have.
		argv = append(argv, "--resume", c.forkOf, "--fork-session", "--session-id", c.sessionID)
	default:
		argv = append(argv, "--session-id", c.sessionID)
	}
	switch c.opts.approvals() {
	case ApprovalsAsk:
		argv = append(argv, "--permission-mode", "manual", "--permission-prompt-tool", "stdio")
	case ApprovalsAuto:
		// The classifier decides; an action it keeps blocking falls back to
		// the prompt tool, which is the person in psps.
		argv = append(argv, "--permission-mode", "auto", "--permission-prompt-tool", "stdio")
	case ApprovalsDefault:
		// No mode: settings.json's defaultMode decides (manual if it has
		// none), and whatever that mode would ask comes to psps.
		argv = append(argv, "--permission-prompt-tool", "stdio")
	default:
		argv = append(argv, "--permission-mode", "bypassPermissions")
	}
	if c.opts.Model != "" {
		argv = append(argv, "--model", c.opts.Model)
	}
	if c.opts.Effort != "" {
		argv = append(argv, "--effort", c.opts.Effort)
	}
	return argv
}

func (c *claude) State() State {
	return State{Status: c.status, Alive: c.alive, Busy: c.busy, SessionID: c.sessionID, Error: c.errText, Restart: c.restart, Stale: c.stale(), Queued: len(c.queue),
		Background: len(c.tasks), Tasks: c.withOutput(c.tasks), Ended: c.endedTasks(), Usage: c.usage.shown()}
}

func (c *claude) Send(text string, images ...string) {
	c.queue = append(c.queue, Prompt{Text: text, Images: images})
}

func (c *claude) Commands() []Command {
	var out []Command
	for _, cm := range c.commands {
		if !slices.Contains(clHidden, cm.Name) && !slices.Contains(c.terminal, cm.Name) && !strings.HasPrefix(cm.Name, "_") {
			out = append(out, cm)
		}
	}
	return out
}

func (c *claude) Models() []Choice { return c.models }

func (c *claude) Interrupt() { c.stop = true }

// Rewind starts the next generation from the transcript entry the message
// followed. That needs a new process, so a live one is replaced first, and
// the message waits for the new one.
func (c *claude) Rewind(src int64, text string, images ...string) error {
	if c.rewind != nil || c.going != nil {
		return errors.New("the agent is already going back to a message")
	}
	i, err := c.canRewind(c.prompts, src)
	if err != nil {
		return err
	}
	p := c.prompts[i]
	if !p.ok {
		return errors.New("that message reached claude while it was working, so there is no point before it to go back to")
	}
	if p.at != "" && p.src < c.compacted {
		return errors.New("the conversation was compacted after that message, so claude can no longer go back to it")
	}
	rw := &clRewind{at: p.at}
	if p.at == "" {
		rw.session = newUUID()
	}
	c.rewind = rw
	c.queue = append(c.queue, Prompt{Text: text, Images: images})
	if c.alive {
		c.restart = true
	}
	return nil
}

// rewindIn reads a generation's command line for a rewind: a resume up to
// an entry, or a session other than this one started afresh.
func (c *claude) rewindIn(argv []string) *clRewind {
	flag := func(name string) (string, bool) {
		for i, a := range argv {
			if a == name && i+1 < len(argv) {
				return argv[i+1], true
			}
		}
		return "", false
	}
	var rw *clRewind
	if at, ok := flag("--resume-session-at"); ok {
		rw = &clRewind{at: at}
	} else if sid, ok := flag("--session-id"); ok && sid != c.sessionID && len(c.prompts) > 0 {
		if _, resumed := flag("--resume"); !resumed {
			rw = &clRewind{session: sid}
		}
	}
	if rw == nil {
		return nil
	}
	for _, p := range c.prompts {
		if p.ok && p.at == rw.at {
			rw.from = p.src
			break
		}
	}
	return rw
}

// wentBack drops the messages a rewind took out, now that claude resumed
// without them.
func (c *claude) wentBack(rec shimproto.Record, rw *clRewind) []event.Event {
	if rw.from == 0 {
		return nil
	}
	kept := c.prompts[:0]
	for _, p := range c.prompts {
		if p.src < rw.from || p.src > rw.start {
			kept = append(kept, p)
		}
	}
	c.prompts = kept
	e := c.ev(rec, event.KindRewind)
	e.Rewind = &event.Rewind{From: rw.from, To: rw.start}
	return []event.Event{e}
}

// SetOptions takes effect when the next process starts, or, for an
// approvals mode the running process switches to, as soon as it is told;
// replacing the process for the rest is its caller's (State's Stale), which
// waits for what that one runs in the background.
func (c *claude) SetOptions(o Options) {
	if o != c.opts {
		c.changed = true
	}
	c.opts = o
}

func (c *claude) Approve(id string, d Decision, answers map[string]string) error {
	for _, p := range c.pending {
		if p.publicID == id && p.approval {
			if p.decision != "" {
				return fmt.Errorf("approval %s already decided", id)
			}
			if err := checkAnswers(p.questions, d, answers); err != nil {
				return fmt.Errorf("approval %s: %w", id, err)
			}
			p.decision, p.answers = d, answers
			return nil
		}
	}
	return fmt.Errorf("no pending approval %s", id)
}

// checkAnswers takes answers to every question asked, and only to those,
// when a question is accepted; declining one needs none.
func checkAnswers(qs []event.Question, d Decision, answers map[string]string) error {
	if qs == nil {
		if answers != nil {
			return errors.New("it asks no question")
		}
		return nil
	}
	if d != Accept {
		return nil
	}
	asked := map[string]bool{}
	for _, q := range qs {
		asked[q.Question] = true
		if strings.TrimSpace(answers[q.Question]) == "" {
			return fmt.Errorf("no answer to %q", q.Question)
		}
	}
	for q := range answers {
		if !asked[q] {
			return fmt.Errorf("%q is not asked", q)
		}
	}
	return nil
}

func (c *claude) Next() [][]byte {
	if !c.alive {
		return nil
	}
	var out [][]byte
	if !c.asked {
		// Asked once a process: it costs no turn, and claude answers it
		// even mid-conversation, so one started before psps asked is asked
		// when psps next attaches.
		c.asked = true
		out = append(out, line(map[string]any{"type": "control_request",
			"request_id": fmt.Sprintf("psps-init-%d", c.gen),
			"request":    map[string]any{"subtype": "initialize"}}))
	}
	if want := c.opts.approvals(); c.known && c.switching == nil && want != c.running.approvals() && want != c.sentMode && c.switchable() {
		c.ctlSeq++
		c.sentMode = want
		out = append(out, line(map[string]any{"type": "control_request",
			"request_id": fmt.Sprintf("psps-mode-%d-%d", c.gen, c.ctlSeq),
			"request":    map[string]any{"subtype": "set_permission_mode", "mode": clModes[want]}}))
	}
	for _, p := range c.pending {
		if p.sent {
			continue
		}
		resp := map[string]any{"subtype": "success", "request_id": p.requestID}
		switch {
		case !p.approval:
			resp = map[string]any{"subtype": "error", "request_id": p.requestID,
				"error": "psps does not support control request " + p.subtype}
		case p.decision == Accept && p.questions != nil:
			// Claude reads the answers from the input it is handed back.
			var in map[string]any
			json.Unmarshal(p.input, &in)
			if in == nil {
				in = map[string]any{}
			}
			in["answers"] = p.answers
			resp["response"] = map[string]any{"behavior": "allow", "updatedInput": in}
		case p.decision == Accept:
			resp["response"] = map[string]any{"behavior": "allow", "updatedInput": p.input}
		case p.decision == Decline:
			resp["response"] = map[string]any{"behavior": "deny", "message": "The user declined this in psps."}
		case p.decision == Cancel:
			resp["response"] = map[string]any{"behavior": "deny", "message": "The user declined this in psps and stopped the turn.", "interrupt": true}
		default:
			continue
		}
		out = append(out, line(map[string]any{"type": "control_response", "response": resp}))
		p.sent = true
	}
	if c.stop {
		c.stop = false
		if c.busy {
			c.ctlSeq++
			out = append(out, line(map[string]any{"type": "control_request",
				"request_id": fmt.Sprintf("psps-%d-%d", c.gen, c.ctlSeq),
				"request":    map[string]any{"subtype": "interrupt"}}))
		}
	}
	// A message for a rewind is for the process that starts with it.
	if c.held || c.rewind != nil {
		return out
	}
	// Claude queues user messages itself, so there is no need to hold one
	// back until the previous turn ends.
	for _, p := range c.queue {
		var bs []map[string]any
		if c.forkOf != "" && !c.noted {
			c.noted = true
			bs = append(bs, map[string]any{"type": "text", "text": clForkNote})
		}
		if p.Text != "" || len(p.Images) == 0 {
			bs = append(bs, map[string]any{"type": "text", "text": p.Text})
		}
		if len(p.Images) > 0 {
			bs = append(bs, map[string]any{"type": "text", "text": clFilesNote(p.Images)})
		}
		var content any = bs
		if len(bs) == 1 && len(p.Images) == 0 {
			content = p.Text
		}
		out = append(out, line(map[string]any{"type": "user",
			"message": map[string]any{"role": "user", "content": content}}))
	}
	c.queue = nil
	return out
}

type clMessage struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	SessionID string          `json:"session_id"`
	UUID      string          `json:"uuid"`
	Message   json.RawMessage `json:"message"`
	Event     json.RawMessage `json:"event"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  json.RawMessage `json:"response"`
	Result    string          `json:"result"`
	IsError   bool            `json:"is_error"`
	// Tasks are, in background_tasks_changed, every task running in the
	// background now.
	Tasks []json.RawMessage `json:"tasks"`
	// Terminal are, in init, the commands that need claude's terminal.
	Terminal []string `json:"terminal_slash_commands"`
	// ParentToolUseID is set on a subagent's messages, which are in a
	// transcript of their own.
	ParentToolUseID *string `json:"parent_tool_use_id"`
	// Model and Cwd are init's; the cost and the models' usage a result's.
	Model      string                  `json:"model"`
	Cwd        string                  `json:"cwd"`
	CostUSD    float64                 `json:"total_cost_usd"`
	ModelUsage map[string]clModelUsage `json:"modelUsage"`
	RateLimit  clRateLimit             `json:"rate_limit_info"`
	// QueuedTurns is, in a result, how many turns claude still has queued.
	QueuedTurns *int `json:"queued_turn_count"`
}

type clBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type clContent struct {
	ID      string          `json:"id"`
	Content json.RawMessage `json:"content"`
}

// blocks decodes message content, which is either a string or a block list.
func blocks(raw json.RawMessage) (string, []clBlock) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var bs []clBlock
	json.Unmarshal(raw, &bs)
	return "", bs
}

func blockText(raw json.RawMessage) string {
	s, bs := blocks(raw)
	if s != "" {
		return s
	}
	var parts []string
	for _, b := range bs {
		if b.Type == "text" && b.Text != clForkNote && !clFilesNoted(b.Text) {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (c *claude) Observe(rec shimproto.Record) []event.Event {
	var evs []event.Event
	switch rec.Dir {
	case shimproto.DirSys:
		switch rec.Sys.Kind {
		case shimproto.SysStarted:
			c.gen++
			c.alive, c.restart, c.errText, c.asked = true, false, "", false
			c.tasksLost(rec.Seq)
			c.busy, c.blocked, c.pendingTurns, c.pending, c.stopping = false, false, 0, nil, false
			evs = append(evs, c.text(rec, event.KindNotice, "", fmt.Sprintf("claude started (pid %d)", rec.Sys.PID)))
			c.forking = slices.Contains(rec.Sys.Argv, "--fork-session")
			c.running, c.known = clRunning(rec.Sys.Argv)
			c.switching, c.refused, c.sentMode, c.changed = nil, "", "", false
			if rw := c.rewindIn(rec.Sys.Argv); rw != nil {
				rw.start, rw.before = rec.Seq, c.lastEntry
				c.rewind, c.going, c.lastEntry = nil, rw, rw.at
			}
		case shimproto.SysExited, shimproto.SysLost:
			c.tasksLost(rec.Seq)
			c.pending, c.pendingTurns = nil, 0
			c.known, c.switching = false, nil
			evs = c.processEnded(rec, "claude")
			if c.forking {
				// It never forked: the session it is a copy of is gone. The
				// next start is a session of its own, without that context.
				msg := fmt.Sprintf("claude could not fork session %s, so the agent starts a new session without its context", c.forkOf)
				if c.lastStderr != "" {
					msg += ": " + c.lastStderr
				}
				c.forking, c.forkOf = false, ""
				evs = append(evs, c.text(rec, event.KindError, "", msg))
			}
			if rw := c.going; rw != nil {
				// It never resumed: the conversation is the one before, and
				// what was sent to it went nowhere to go back to.
				c.going, c.lastEntry = nil, rw.before
				for i := range c.prompts {
					if c.prompts[i].src > rw.start {
						c.prompts[i].ok = false
					}
				}
				msg := "claude could not go back to the edited message, so the conversation is as it was"
				if c.lastStderr != "" {
					msg += ": " + c.lastStderr
				}
				c.errText = msg
				evs = append(evs, c.text(rec, event.KindError, "", msg))
			}
		}
	case shimproto.DirErr:
		c.lastStderr = rec.Line
	case shimproto.DirIn, shimproto.DirOut:
		var m clMessage
		if json.Unmarshal([]byte(rec.Line), &m) != nil {
			return nil
		}
		if rec.Dir == shimproto.DirIn {
			evs = c.observeIn(rec, m)
		} else {
			evs = c.observeOut(rec, m)
		}
	}
	return c.settle(rec, evs)
}

func (c *claude) observeIn(rec shimproto.Record, m clMessage) []event.Event {
	switch m.Type {
	case "user":
		var msg clContent
		json.Unmarshal(m.Message, &msg)
		if _, bs := blocks(msg.Content); slices.ContainsFunc(bs, func(b clBlock) bool { return b.Text == clForkNote }) {
			c.noted = true
		}
		// One written while a turn runs joins claude's queue, and where it
		// lands in the transcript is claude's to decide.
		c.prompts = append(c.prompts, prompt{src: rec.Seq, at: c.lastEntry, ok: c.pendingTurns == 0})
		c.taskSent(rec.Seq)
		c.pendingTurns++
		c.userTurn()
		e := c.text(rec, event.KindUser, "", blockText(msg.Content))
		_, bs := blocks(msg.Content)
		e.Images = imageNames(clFiles(bs))
		return []event.Event{e}
	case "control_request":
		var r struct {
			Subtype string `json:"subtype"`
			Mode    string `json:"mode"`
		}
		json.Unmarshal(m.Request, &r)
		switch r.Subtype {
		case "set_permission_mode":
			if a, ok := clMode(r.Mode); ok {
				c.switching = &clSwitch{id: m.RequestID, mode: a}
			}
		case "initialize":
			c.asked = true
		case "interrupt":
			// One that reaches claude after its turn ended stops nothing.
			c.stopping = c.busy
		}
	case "control_response":
		var r struct {
			RequestID string `json:"request_id"`
			Response  struct {
				Behavior     string `json:"behavior"`
				Interrupt    bool   `json:"interrupt"`
				UpdatedInput struct {
					Answers map[string]string `json:"answers"`
				} `json:"updatedInput"`
			} `json:"response"`
		}
		json.Unmarshal(m.Response, &r)
		if r.Response.Interrupt {
			c.stopping = c.busy
		}
		for i, p := range c.pending {
			if p.requestID != r.RequestID {
				continue
			}
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			c.blocked = c.hasOpenApprovals()
			if !p.approval {
				return nil
			}
			decision := "accept"
			if r.Response.Behavior != "allow" {
				decision = "decline"
			}
			e := c.ev(rec, event.KindApprovalDone)
			e.Approval = &event.Approval{ID: p.publicID, Decision: decision}
			if decision == "accept" {
				e.Approval.Answers = r.Response.UpdatedInput.Answers
			}
			return []event.Event{e}
		}
	}
	return nil
}

func (c *claude) hasOpenApprovals() bool {
	for _, p := range c.pending {
		if p.approval {
			return true
		}
	}
	return false
}

func (c *claude) observeOut(rec shimproto.Record, m clMessage) []event.Event {
	if (m.Type == "assistant" || m.Type == "user") && m.UUID != "" && m.ParentToolUseID == nil {
		c.lastEntry = m.UUID
	}
	switch m.Type {
	case "system":
		if m.Subtype == "compact_boundary" {
			c.compacted = rec.Seq
		}
		if m.Subtype == "background_tasks_changed" {
			c.setTasks(clTasks(m.Tasks), rec.Seq)
		}
		if m.Subtype == "task_notification" {
			c.taskNotified(json.RawMessage(rec.Line))
		}
		if m.Subtype == "task_notification" && m.ParentToolUseID == nil && !c.busy {
			// A task ended while claude was idle: it starts a turn of its
			// own to tell it, whose init comes after the task list is
			// already empty. Busy from here, so the agent is not taken for
			// idle in between and its process replaced as the turn begins.
			c.busy = true
		}
		if m.Subtype == "init" {
			// init opens every turn, also one claude starts itself when a
			// background task it ran ends.
			c.busy = true
			c.sessionUsed, c.forking = true, false
			c.terminal = m.Terminal
			c.usage.Model = cmp.Or(m.Model, c.usage.Model)
			c.usage.Cwd = cmp.Or(m.Cwd, c.usage.Cwd)
			if m.SessionID != "" {
				c.sessionID = m.SessionID
			}
			if rw := c.going; rw != nil {
				c.going = nil
				return c.wentBack(rec, rw)
			}
		}

	case "assistant":
		if m.ParentToolUseID == nil {
			c.usage.assistantUsage(m.Message)
		}
		var msg clContent
		json.Unmarshal(m.Message, &msg)
		_, bs := blocks(msg.Content)
		var evs []event.Event
		for i, b := range bs {
			item := fmt.Sprintf("%s:%d", msg.ID, i)
			switch b.Type {
			case "text":
				evs = append(evs, c.text(rec, event.KindAssistant, msg.ID, b.Text))
			case "thinking":
				if b.Thinking != "" {
					evs = append(evs, c.text(rec, event.KindReasoning, item, b.Thinking))
				}
			case "tool_use":
				e := c.ev(rec, event.KindToolStart)
				e.Item = b.ID
				e.Tool = &event.Tool{Name: b.Name, Input: b.Input, Summary: toolSummary(b.Name, b.Input)}
				evs = append(evs, e)
			}
		}
		return evs

	case "user":
		var msg clContent
		json.Unmarshal(m.Message, &msg)
		_, bs := blocks(msg.Content)
		var evs []event.Event
		for _, b := range bs {
			if b.Type != "tool_result" {
				continue
			}
			e := c.ev(rec, event.KindToolEnd)
			e.Item = b.ToolUseID
			e.Tool = &event.Tool{Output: blockText(b.Content), IsError: b.IsError}
			if m.ParentToolUseID == nil {
				c.noteTaskFiles(e.Tool.Output)
			}
			evs = append(evs, e)
		}
		return evs

	case "stream_event":
		var se struct {
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		json.Unmarshal(m.Event, &se)
		switch se.Type {
		case "message_start":
			c.streamMsg = se.Message.ID
		case "content_block_delta":
			if se.Delta.Type == "text_delta" && se.Delta.Text != "" {
				e := c.text(rec, event.KindDelta, c.streamMsg, se.Delta.Text)
				e.Ephemeral = true
				return []event.Event{e}
			}
		}

	case "rate_limit_event":
		c.usage.rateLimits(m.RateLimit)

	case "result":
		c.usage.resultUsage(m.CostUSD, m.ModelUsage)
		// Messages written while a turn runs may join it, so claude's own
		// count of the turns left is the one to keep where it gives it.
		if m.QueuedTurns != nil {
			c.pendingTurns = *m.QueuedTurns
		} else if c.pendingTurns > 0 {
			c.pendingTurns--
		}
		if c.pendingTurns == 0 {
			c.busy = false
		}
		c.taskTurnEnded()
		stopped := c.stopping && m.IsError && m.Subtype == "error_during_execution"
		c.stopping = false
		e := c.ev(rec, event.KindTurnEnd)
		e.Text = m.Subtype
		if stopped {
			e.Text = "interrupted"
		}
		evs := []event.Event{e}
		if m.IsError && !stopped {
			msg := m.Result
			if msg == "" {
				msg = "claude turn failed (" + m.Subtype + ")"
			}
			if strings.Contains(msg, "Not logged in") || strings.Contains(msg, "authenticate") {
				msg += "; " + c.loginHint(Claude)
			}
			c.errText = msg
			evs = append(evs, c.text(rec, event.KindError, "", msg))
		}
		return evs

	case "control_response":
		if evs := c.switched(rec, m.Response); evs != nil {
			return evs
		}
		c.answered(m.Response)

	case "control_request":
		var r struct {
			Subtype   string          `json:"subtype"`
			ToolName  string          `json:"tool_name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
		}
		json.Unmarshal(m.Request, &r)
		p := &clPending{requestID: m.RequestID, publicID: fmt.Sprintf("%d.%s", c.gen, m.RequestID),
			subtype: r.Subtype, input: r.Input}
		c.pending = append(c.pending, p)
		if r.Subtype != "can_use_tool" {
			return []event.Event{c.text(rec, event.KindNotice, "", "declined unsupported claude control request "+r.Subtype)}
		}
		p.approval = true
		c.blocked = true
		e := c.ev(rec, event.KindApproval)
		e.Item = r.ToolUseID
		if qs := askedQuestions(r.ToolName, r.Input); qs != nil {
			p.questions = qs
			var texts []string
			for _, q := range qs {
				texts = append(texts, q.Question)
			}
			e.Approval = &event.Approval{ID: p.publicID, Kind: "question", Summary: strings.Join(texts, " / "), Questions: qs}
			return []event.Event{e}
		}
		e.Approval = &event.Approval{ID: p.publicID, Kind: "tool", Summary: r.ToolName + ": " + toolSummary(r.ToolName, r.Input),
			Detail: string(r.Input)}
		return []event.Event{e}
	}
	return nil
}

// switched takes claude's answer to a set_permission_mode: the mode it runs
// in from now on, or, refused, the one it keeps until a new process starts
// with the agent's. nil for an answer to anything else.
func (c *claude) switched(rec shimproto.Record, raw json.RawMessage) []event.Event {
	var r struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
	}
	if json.Unmarshal(raw, &r) != nil || c.switching == nil || r.RequestID != c.switching.id {
		return nil
	}
	s := c.switching
	c.switching = nil
	if r.Subtype == "success" {
		c.running.Approvals = s.mode
		return []event.Event{c.text(rec, event.KindNotice, "", fmt.Sprintf("approvals are %s now, in the running claude", s.mode))}
	}
	c.refused = s.mode
	msg := fmt.Sprintf("claude could not switch to approvals %s while it runs", s.mode)
	if r.Error != "" {
		msg += " (" + r.Error + ")"
	}
	return []event.Event{c.text(rec, event.KindNotice, "", msg+"; it restarts with it when it is idle, with nothing in the background")}
}

// answered takes claude's commands and models from its answer to psps's
// initialize request.
func (c *claude) answered(raw json.RawMessage) {
	var r struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Response  struct {
			Commands []struct {
				Name         string `json:"name"`
				Description  string `json:"description"`
				ArgumentHint string `json:"argumentHint"`
			} `json:"commands"`
			Models []struct {
				Value       string `json:"value"`
				DisplayName string `json:"displayName"`
				Description string `json:"description"`
			} `json:"models"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Subtype != "success" || !strings.HasPrefix(r.RequestID, "psps-init-") {
		return
	}
	c.commands, c.models = nil, nil
	for _, cm := range r.Response.Commands {
		if cm.Name != "" {
			c.commands = append(c.commands, Command{Prefix: "/", Name: cm.Name, Description: cm.Description, Hint: cm.ArgumentHint})
		}
	}
	for _, md := range r.Response.Models {
		if md.Value != "" {
			c.models = append(c.models, Choice{Value: md.Value, Description: joinDesc(md.DisplayName, md.Description)})
		}
	}
}

// askedQuestions are an AskUserQuestion's, which Claude asks the person
// through the prompt tool and reads the answers to from the input it gets
// back; nil for any other tool, or one that asks nothing.
func askedQuestions(tool string, input json.RawMessage) []event.Question {
	if tool != "AskUserQuestion" {
		return nil
	}
	var in struct {
		Questions []struct {
			Question    string         `json:"question"`
			Header      string         `json:"header"`
			Options     []event.Option `json:"options"`
			MultiSelect bool           `json:"multiSelect"`
		} `json:"questions"`
	}
	json.Unmarshal(input, &in)
	var qs []event.Question
	for _, q := range in.Questions {
		if q.Question != "" {
			qs = append(qs, event.Question{Question: q.Question, Header: q.Header, Options: q.Options, MultiSelect: q.MultiSelect})
		}
	}
	return qs
}

// toolSummary picks the one input field a person scans a tool call for.
func toolSummary(name string, input json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	// skill is the Skill tool's: which skill was loaded.
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "skill", "description", "prompt"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// clTasks reads background_tasks_changed's tasks: local_agent is a
// subagent, local_bash a shell; another kind keeps claude's name.
func clTasks(raw []json.RawMessage) []Task {
	var out []Task
	for _, r := range raw {
		var t struct {
			ID          string `json:"task_id"`
			Type        string `json:"task_type"`
			Description string `json:"description"`
			Subagent    string `json:"subagent_type"`
		}
		json.Unmarshal(r, &t)
		kind := t.Type
		switch t.Type {
		case "local_agent":
			kind = TaskAgent
		case "local_bash":
			kind = TaskShell
		}
		out = append(out, Task{Kind: cmp.Or(kind, "task"), Description: t.Description, Subagent: t.Subagent, ID: t.ID})
	}
	return out
}
