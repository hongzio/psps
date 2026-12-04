package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
)

// The tasks page lists what the open agent runs in the background, and
// what ended since a turn it was sent, and shows the output of the one
// chosen: a shell's as it prints it, followed while it runs; a subagent's
// transcript as what it said and did. A shell that sends its output to a
// file shows that file; one that throws it away says so.

// tasksKeep is the most of an output the page keeps.
const tasksKeep = 2 << 20

type tasksPage struct {
	agent string
	// id is the task shown; file, where set, one its commands write to,
	// shown in place of its own output. auto: psps chose it, the task's
	// own being empty; noAuto: the person chose its own.
	id     string
	file   string
	auto   bool
	noAuto bool
	// out is the last read; text what was read so far, to is where in the
	// file it ends (-1: read the end afresh next).
	out     *api.TaskOutput
	text    string
	to      int64
	trimmed bool
	err     string
	reading bool
	gen     int
	// writes are where the task's own processes send their output.
	writes []string
	// follow keeps the end in view; back is how many lines up from it the
	// view is otherwise.
	follow bool
	back   int
	wrap   bool
	// endedRead: an ended task's output was read once since it ended.
	endedRead bool
}

type taskOutputMsg struct {
	agent, id, file string
	gen             int
	out             api.TaskOutput
	err             error
}

// taskList is an agent's tasks: those running, then those ended.
func taskList(a api.Agent) []driver.Task {
	var out []driver.Task
	for _, t := range append(slices.Clone(a.State.Tasks), a.State.Ended...) {
		if t.ID != "" {
			out = append(out, t)
		}
	}
	return out
}

func (m *Model) openTasks() tea.Cmd {
	a, ok := m.agent(m.openID)
	if !ok {
		m.setFlash("open an agent first", true)
		return nil
	}
	list := taskList(a)
	if len(list) == 0 {
		m.setFlash("nothing runs in the background", false)
		return nil
	}
	m.tasks = &tasksPage{agent: a.ID}
	return m.pickTask(list[0].ID, "")
}

// pickTask shows task id's output, or file's, read afresh.
func (m *Model) pickTask(id, file string) tea.Cmd {
	p := m.tasks
	writes, wrap := p.writes, p.wrap
	if id != p.id {
		writes = nil
	}
	*p = tasksPage{agent: p.agent, id: id, file: file, to: -1, follow: true, wrap: wrap, writes: writes, gen: p.gen + 1}
	return m.readTask()
}

func (m *Model) readTask() tea.Cmd {
	p := m.tasks
	if p == nil || p.reading {
		return nil
	}
	p.reading = true
	agent, id, file, gen := p.agent, p.id, p.file, p.gen
	from := p.to
	if p.out != nil && p.out.Rendered {
		from = -1
	}
	be := m.be
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := be.TaskOutput(ctx, agent, id, file, from)
		return taskOutputMsg{agent, id, file, gen, out, err}
	}
}

// takeTaskOutput folds a read into what the page shows.
func (m *Model) takeTaskOutput(msg taskOutputMsg) tea.Cmd {
	p := m.tasks
	if p == nil || msg.agent != p.agent || msg.id != p.id || msg.gen != p.gen {
		return nil
	}
	p.reading = false
	if msg.err != nil {
		p.err = msg.err.Error()
		return nil
	}
	p.err = ""
	r := msg.out
	text := cleanOutput(r.Text)
	if !r.Rendered && p.to >= 0 && r.From == p.to && p.out != nil && !p.out.Rendered {
		if !p.follow {
			p.back += strings.Count(text, "\n")
		}
		p.text += text
	} else {
		p.text, p.trimmed = text, r.From > 0 && !r.Rendered
	}
	if len(p.text) > tasksKeep {
		p.text, p.trimmed = p.text[len(p.text)-tasksKeep:], true
	}
	p.to = -1
	if !r.Rendered {
		p.to = r.To
	}
	p.out = &r
	if p.file == "" {
		p.writes = r.Writes
		// Its own output empty, its commands' going to a file: that file.
		if !p.noAuto && r.Running && r.Size == 0 {
			if files := taskFiles(r.Writes); len(files) > 0 {
				p.file, p.auto, p.to, p.out, p.gen = files[0], true, -1, nil, p.gen+1
				return m.readTask()
			}
		}
	}
	return nil
}

// taskFiles are the files among writes, /dev/null left out.
func taskFiles(writes []string) []string {
	var out []string
	for _, w := range writes {
		if w != "/dev/null" {
			out = append(out, w)
		}
	}
	return out
}

// cleanOutput is printed text as it reads: terminal codes out, and of a
// line rewritten in place (a progress bar), its last state.
func cleanOutput(s string) string {
	s = strings.ReplaceAll(ansi.Strip(s), "\r\n", "\n")
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = l[strings.LastIndex(l, "\r")+1:]
	}
	return strings.Join(lines, "\n")
}

// tasksTick reads the task shown again: a running one's output grows, an
// ended one's once more.
func (m *Model) tasksTick() tea.Cmd {
	p := m.tasks
	if p == nil {
		return nil
	}
	a, ok := m.agent(p.agent)
	if !ok || p.agent != m.openID {
		m.tasks = nil
		return nil
	}
	list := taskList(a)
	i := slices.IndexFunc(list, func(t driver.Task) bool { return t.ID == p.id })
	if i < 0 {
		// It left the list: the first there, or none.
		if len(list) == 0 {
			m.tasks = nil
			return nil
		}
		return m.pickTask(list[0].ID, "")
	}
	if list[i].Status != "" {
		if p.endedRead && p.out != nil {
			return nil
		}
		p.endedRead = p.out != nil
	}
	return m.readTask()
}

func (m *Model) handleTasksKey(msg tea.KeyMsg) tea.Cmd {
	p, k := m.tasks, m.keys
	a, _ := m.agent(p.agent)
	list := taskList(a)
	i := slices.IndexFunc(list, func(t driver.Task) bool { return t.ID == p.id })
	switch s := msg.String(); {
	case k.Is(msg, "back"), k.Is(msg, "tasks"), s == "q":
		m.tasks = nil
	case k.Is(msg, "up"):
		if i > 0 {
			return m.pickTask(list[i-1].ID, "")
		}
	case k.Is(msg, "down"):
		if i >= 0 && i < len(list)-1 {
			return m.pickTask(list[i+1].ID, "")
		}
	case k.Is(msg, "page_up"):
		p.follow = false
		p.back += max(m.height/2, 1)
	case k.Is(msg, "page_down"):
		p.back = max(p.back-max(m.height/2, 1), 0)
		p.follow = p.back == 0
	case k.Is(msg, "top"):
		p.follow, p.back = false, 1<<30
	case k.Is(msg, "bottom"), s == "f":
		p.follow, p.back = true, 0
	case s == "w":
		p.wrap = !p.wrap
	case s == "o":
		// Its own output, then each file its commands write to.
		files := append([]string{""}, taskFiles(p.writes)...)
		next := files[(slices.Index(files, p.file)+1)%len(files)]
		if len(files) > 1 {
			cmd := m.pickTask(p.id, next)
			m.tasks.noAuto = true
			return cmd
		}
	}
	return nil
}

func (m *Model) renderTasks(w, h int) string {
	th, p := m.th, m.tasks
	a, _ := m.agent(p.agent)
	list := taskList(a)
	var b strings.Builder
	b.WriteString(th.title.Render("Running in the background") + th.dim.Render(" — "+title(a)) + "\n")
	lines := 1
	for _, t := range list {
		st := th.ok.Render("● running")
		switch t.Status {
		case "":
		case "failed":
			st = th.err.Render("failed")
		case "completed":
			st = th.dim.Render("done")
		case "killed", "stopped":
			st = th.dim.Render("stopped")
		default:
			st = th.dim.Render(t.Status)
		}
		kind := t.Kind
		if t.Kind == driver.TaskAgent {
			kind = cmp.Or(t.Subagent, "subagent")
		}
		row := fmt.Sprintf("%s %s  %s  %s", taskMark(t.Kind), cmp.Or(t.Description, "(no description)"), th.dim.Render(kind), st)
		if t.ID == p.id {
			b.WriteString(th.selected.Width(w).Render(truncate("› "+ansi.Strip(row), w)) + "\n")
		} else {
			b.WriteString(truncate("  "+row, w) + "\n")
		}
		lines++
	}
	i := slices.IndexFunc(list, func(t driver.Task) bool { return t.ID == p.id })
	if i < 0 {
		return b.String()
	}
	t := list[i]
	b.WriteString(th.rule.Render(strings.Repeat("─", w)) + "\n")
	lines++
	// What is shown, and why.
	var head []string
	r := p.out
	switch {
	case p.auto && p.file != "":
		head = append(head, th.warn.Render(fmt.Sprintf("It sends its output to %s, so its task output is empty: showing that.", p.file)))
	case p.file != "":
		head = append(head, th.warn.Render("Showing "+p.file+", which a command of it writes to."))
	}
	if files := taskFiles(p.writes); len(files) > 0 && p.file == "" {
		head = append(head, th.dim.Render("Its commands also write to "+strings.Join(files, ", ")+" (o shows it)."))
	}
	if r != nil {
		where := cmp.Or(r.Path, t.Output)
		info := []string{where, fmtSize(r.Size)}
		if !r.MTime.IsZero() {
			info = append(info, "updated "+since(r.MTime))
		}
		if p.follow && t.Status == "" {
			info = append(info, "following")
		}
		head = append(head, th.dim.Render(strings.Join(info, " · ")))
		if p.trimmed {
			head = append(head, th.dim.Render(fmt.Sprintf("Its first %s are not shown.", fmtSize(max(r.From, r.Size-tasksKeep)))))
		}
	}
	for _, l := range head {
		b.WriteString(truncate(l, w) + "\n")
		lines++
	}
	foot := th.dim.Render(truncate("↑↓ task · pgup/pgdn scroll · f follow · w wrap · o its files · esc close", w))
	room := max(h-lines-1, 1)
	var says string
	switch {
	case p.err != "":
		says = th.err.Render(p.err)
	case r == nil:
		says = th.dim.Render("Reading…")
	case p.text == "":
		if p.file == "" && slices.Contains(p.writes, "/dev/null") && len(taskFiles(p.writes)) == 0 {
			says = th.dim.Render("It sends its output to /dev/null, so there is nothing to show.")
		} else if t.Status != "" {
			says = th.dim.Render("It printed nothing.")
		} else {
			says = th.dim.Render("Nothing printed yet.")
		}
	}
	if says != "" {
		b.WriteString(truncate(says, w) + "\n")
		b.WriteString(strings.Repeat("\n", max(room-1, 0)))
		return b.String() + foot
	}
	out := outputLines(p.text, w, p.wrap)
	p.back = min(p.back, max(len(out)-room, 0))
	end := len(out) - p.back
	start := max(end-room, 0)
	for _, l := range out[start:end] {
		b.WriteString(l + "\n")
	}
	b.WriteString(strings.Repeat("\n", max(room-(end-start), 0)))
	return b.String() + foot
}

// outputLines are text's lines at width w: wrapped, or cut.
func outputLines(text string, w int, wrap bool) []string {
	text = strings.TrimSuffix(text, "\n")
	var out []string
	for l := range strings.SplitSeq(text, "\n") {
		l = strings.ReplaceAll(l, "\t", "    ")
		if !wrap {
			out = append(out, truncate(l, w))
			continue
		}
		out = append(out, strings.Split(ansi.Hardwrap(l, max(w, 1), true), "\n")...)
	}
	return out
}

func fmtSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// since is how long ago t was, roughly.
func since(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < 90*time.Second:
		return "just now"
	case d < 90*time.Minute:
		return fmt.Sprintf("%dm ago", int(d.Minutes()+0.5))
	case d < 36*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()+0.5))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24+0.5))
}
