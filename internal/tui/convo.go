package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
)

// A conversation is the agent's events folded into what a person reads:
// messages, tool calls with their results, approvals and their outcome.
// Streaming deltas grow a live entry that the final message replaces.

type entryKind int

const (
	eUser entryKind = iota
	eAssistant
	eReasoning
	eTool
	eApproval
	eNotice
	eError
	eInterrupted
	eRewound // an earlier version the agent went back over: text says how much
)

type toolState int

const (
	toolRunning toolState = iota
	toolOK
	toolFailed
)

type entry struct {
	kind entryKind
	// src is the shim log record the entry came from; a rewind names what
	// it took back by those.
	src  int64
	item string
	text string
	// from says who wrote a user entry that is mail from another agent;
	// text is then what the mail says.
	from     string
	live     bool
	tool     *toolEntry
	approval *event.Approval
	// drawn is the entry as last rendered, and drawnAs what it was
	// rendered from: an event redraws only the entries it changed.
	drawn, drawnAs string
}

type toolEntry struct {
	name, summary, output string
	state                 toolState
}

type convo struct {
	lastID  int64
	entries []*entry
	byItem  map[string]*entry
}

func newConvo() *convo { return &convo{byItem: map[string]*entry{}} }

// maxToolOutput bounds what a tool entry keeps; the full output is in the
// store and a tool result is rarely read beyond its first lines.
const maxToolOutput = 16 << 10

func (c *convo) apply(e event.Event) {
	if e.ID != 0 {
		if e.ID <= c.lastID {
			return
		}
		c.lastID = e.ID
	}
	add := func(en *entry) *entry {
		en.src = e.Src
		c.entries = append(c.entries, en)
		if en.item != "" {
			c.byItem[en.item] = en
		}
		return en
	}
	switch e.Kind {
	case event.KindUser:
		en := &entry{kind: eUser, text: event.WithImages(e.Text, len(e.Images))}
		if l, ok := mailproxy.ReadLetter(e.Text); ok {
			en.from, en.text = fmt.Sprintf("✉ Mail #%d from %s · %s", l.ID, l.From, l.Isolation), l.Body
		} else if l, ok := driver.ReadPeerLetter(e.Text); ok {
			en.from, en.text = "✉ Message from "+l.From, l.Body
		}
		add(en)
	case event.KindDelta:
		en := c.byItem[e.Item]
		if en == nil || en.kind != eAssistant || !en.live {
			en = add(&entry{kind: eAssistant, item: e.Item, live: true})
		}
		en.text += e.Text
	case event.KindAssistant:
		if en := c.byItem[e.Item]; en != nil && en.kind == eAssistant && en.live {
			en.text, en.live = e.Text, false
			return
		}
		add(&entry{kind: eAssistant, item: e.Item, text: e.Text})
	case event.KindReasoning:
		add(&entry{kind: eReasoning, text: e.Text})
	case event.KindToolStart:
		t := &toolEntry{state: toolRunning}
		if e.Tool != nil {
			t.name, t.summary = e.Tool.Name, e.Tool.Summary
		}
		add(&entry{kind: eTool, item: e.Item, tool: t})
	case event.KindToolOutput:
		if en := c.byItem[e.Item]; en != nil && en.tool != nil && len(en.tool.output) < maxToolOutput {
			en.tool.output += e.Text
		}
	case event.KindToolEnd:
		en := c.byItem[e.Item]
		if en == nil || en.tool == nil {
			en = add(&entry{kind: eTool, item: e.Item, tool: &toolEntry{}})
		}
		t := en.tool
		if e.Tool != nil {
			if e.Tool.Name != "" {
				t.name = e.Tool.Name
			}
			if e.Tool.Summary != "" {
				t.summary = e.Tool.Summary
			}
			t.output = e.Tool.Output
			if len(t.output) > maxToolOutput {
				t.output = t.output[:maxToolOutput]
			}
			t.state = toolOK
			if e.Tool.IsError {
				t.state = toolFailed
			}
		}
	case event.KindApproval:
		a := *e.Approval
		add(&entry{kind: eApproval, approval: &a})
	case event.KindApprovalDone:
		for _, en := range c.entries {
			if en.kind == eApproval && en.approval.ID == e.Approval.ID {
				en.approval.Decision = e.Approval.Decision
				en.approval.Answers = e.Approval.Answers
			}
		}
	case event.KindTurnEnd:
		if e.Text == "interrupted" {
			add(&entry{kind: eInterrupted})
		}
		// A turn that ended mid-stream leaves no live entry behind.
		for _, en := range c.entries {
			en.live = false
		}
	case event.KindStatus:
		// Drivers report blocked right after every approval and leave it only
		// when none is open, so any other status means nothing is pending —
		// including approvals whose process died before they were answered.
		if e.Status != event.StatusBlocked {
			c.voidApprovals()
		}
	case event.KindError:
		add(&entry{kind: eError, text: e.Text})
	case event.KindNotice:
		// Thread bookkeeping is for logs, not for the person reading.
		if strings.HasPrefix(e.Text, "thread/") {
			return
		}
		add(&entry{kind: eNotice, text: e.Text})
	case event.KindRewind:
		c.rewind(*e.Rewind)
	}
}

// rewind folds what the agent went back over into one line where it was.
// The web shows it unfolded on request; here it is only counted.
func (c *convo) rewind(r event.Rewind) {
	at, n := -1, 0
	kept := c.entries[:0:0]
	for _, en := range c.entries {
		if en.src < r.From || en.src >= r.To {
			kept = append(kept, en)
			continue
		}
		if at < 0 {
			at = len(kept)
		}
		if en.kind == eUser || en.kind == eAssistant {
			n++
		}
	}
	if at < 0 {
		return
	}
	note := &entry{kind: eRewound, src: r.From, text: fmt.Sprintf("↺ edited: the earlier version (%d messages) is gone from the agent's memory", n)}
	c.entries = append(kept[:at], append([]*entry{note}, kept[at:]...)...)
}

// pending returns approvals still waiting for a decision, oldest first.
func (c *convo) pending() []*event.Approval {
	var out []*event.Approval
	for _, en := range c.entries {
		if en.kind == eApproval && en.approval.Decision == "" {
			out = append(out, en.approval)
		}
	}
	return out
}

// voidApprovals clears approvals a dead process can no longer receive.
// psps's own (ssm) are the daemon's to hold, not the process's.
func (c *convo) voidApprovals() {
	for _, a := range c.pending() {
		if a.Kind != "ssm" {
			a.Decision = "void"
		}
	}
}

func (c *convo) render(width int, agentLabel string, th theme) string {
	if width < 10 {
		width = 10
	}
	var b strings.Builder
	prev := entryKind(-1)
	for _, en := range c.entries {
		// A blank line whenever the speaker changes; tool calls and notices
		// stay tight against what they belong to.
		if prev != -1 && (en.kind == eUser || en.kind == eAssistant || prev == eUser) {
			b.WriteString("\n")
		}
		prev = en.kind
		if as := en.drawnFrom(width, agentLabel); as != en.drawnAs {
			en.drawn, en.drawnAs = en.render(width, agentLabel, th), as
		}
		b.WriteString(en.drawn)
	}
	return strings.TrimRight(b.String(), "\n")
}

// drawnFrom is what the entry's rendering depends on. Text only grows or
// is replaced whole, so its length and its end stand for it.
func (en *entry) drawnFrom(width int, agentLabel string) string {
	tail := en.text[max(len(en.text)-32, 0):]
	as := fmt.Sprintf("%d|%s|%v|%d|%s", width, agentLabel, en.live, len(en.text), tail)
	if t := en.tool; t != nil {
		as += fmt.Sprintf("|%d|%s|%s|%d", t.state, t.name, t.summary, len(t.output))
	}
	if a := en.approval; a != nil {
		as += fmt.Sprintf("|%s|%d", a.Decision, len(a.Answers))
	}
	return as
}

func (en *entry) render(width int, agentLabel string, th theme) string {
	body := lipgloss.NewStyle().Width(width - 2).PaddingLeft(2)
	var b strings.Builder
	switch en.kind {
	case eUser:
		who := "You"
		if en.from != "" {
			who = en.from
		}
		b.WriteString(th.user.Render(who) + "\n")
		b.WriteString(body.Render(en.text) + "\n")
	case eAssistant:
		b.WriteString(th.agent.Render(agentLabel) + "\n")
		text := en.text
		if en.live {
			text += "▍"
		}
		b.WriteString(body.Render(text) + "\n")
	case eReasoning:
		b.WriteString(th.dim.Italic(true).Width(width-2).PaddingLeft(2).Render(clip(en.text, 4)) + "\n")
	case eTool:
		t := en.tool
		mark := th.working.Render("…")
		switch t.state {
		case toolOK:
			mark = th.ok.Render("✓")
		case toolFailed:
			mark = th.err.Render("✗")
		}
		head := fmt.Sprintf("  %s %s %s", mark, th.tool.Render(t.name), t.summary)
		b.WriteString(lipgloss.NewStyle().Width(width).MaxHeight(2).Render(head) + "\n")
		if out := strings.TrimRight(t.output, "\n"); out != "" {
			b.WriteString(th.dim.Width(width-4).PaddingLeft(4).Render(clip(out, 6)) + "\n")
		}
	case eApproval:
		a := en.approval
		line := th.warn.Render("⚠ approval") + "  " + a.Summary
		switch a.Decision {
		case "":
		case "accept":
			line += "  " + th.ok.Render("✓ accepted")
		case "void":
			line += "  " + th.dim.Render("(the process ended)")
		case "cancel":
			line += "  " + th.err.Render("✗ declined, turn stopped")
		default:
			line += "  " + th.err.Render("✗ declined")
		}
		b.WriteString(lipgloss.NewStyle().Width(width).PaddingLeft(2).Render(line) + "\n")
		if a.Kind == "ssm" && a.Detail != "" && a.Decision == "" {
			b.WriteString(th.tool.Width(width-4).PaddingLeft(4).Render(strings.TrimRight(a.Detail, "\n")) + "\n")
		}
		if a.Reason != "" && a.Decision == "" {
			b.WriteString(th.dim.Width(width-4).PaddingLeft(4).Render(a.Reason) + "\n")
		}
		for _, q := range a.Questions {
			if ans, ok := a.Answers[q.Question]; ok {
				b.WriteString(th.dim.Width(width-4).PaddingLeft(4).Render(q.Question+" → "+ans) + "\n")
			}
		}
	case eNotice:
		b.WriteString(th.dim.Width(width-2).PaddingLeft(2).Render("· "+en.text) + "\n")
	case eError:
		b.WriteString(th.err.Width(width-2).PaddingLeft(2).Render("✗ "+en.text) + "\n")
	case eInterrupted:
		b.WriteString(th.warn.Width(width-2).PaddingLeft(2).Render("⏸ this turn was interrupted; send a message to continue") + "\n")
	case eRewound:
		b.WriteString(th.dim.Width(width-2).PaddingLeft(2).Render(en.text) + "\n")
	}
	return b.String()
}

// clip keeps the first n lines and says how many it dropped.
func clip(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… %d more lines", len(lines)-n)
}
