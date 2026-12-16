package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
)

func (m *Model) View() string {
	if m.width == 0 || m.height == 0 {
		return ""
	}
	h := m.height - 1
	sw := m.sidebarWidth()
	mw := m.width - sw - 1
	box := func(w int) lipgloss.Style { return lipgloss.NewStyle().Width(w).MaxWidth(w).Height(h).MaxHeight(h) }
	divStyle := m.th.rule
	if m.focus == focusSidebar {
		divStyle = m.th.focusRule
	}
	div := divStyle.Render(strings.TrimSuffix(strings.Repeat("│\n", h), "\n"))
	body := lipgloss.JoinHorizontal(lipgloss.Top,
		box(sw).Render(m.renderSidebar(sw, h)), div, box(mw).Render(m.renderMain(mw, h)))
	return body + "\n" + m.renderStatus()
}

// truncate cuts to w display cells, keeping styles intact.
func truncate(s string, w int) string { return ansi.Truncate(s, max(w, 1), "…") }

// renderSidebar draws the sidebar h lines high, scrolled so the cursor
// while it has the keys, otherwise what the main pane shows, is in sight.
func (m *Model) renderSidebar(w, h int) string {
	th := m.th
	var b strings.Builder
	n := 0 // lines written
	blank := func() { b.WriteString("\n"); n++ }
	b.WriteString(" " + th.title.Render("psps") + "\n")
	n++
	blank()
	// row writes one sidebar entry. What the main pane shows is a solid bar;
	// the cursor, while the sidebar has the keys, an edge down its left on a
	// pale bar, till Enter opens what it is on. Either drops the entry's own
	// colors.
	cur := m.current()
	cursor := m.focus == focusSidebar
	target := cur
	if cursor {
		target = m.sel
	}
	top, bottom := -1, -1 // the target's lines
	row := func(sel string, lines ...string) {
		if sel == target {
			top, bottom = n, n+len(lines)-1
		}
		n += len(lines)
		for _, l := range lines {
			text := truncate(l, w-2)
			switch {
			case sel == cur:
				st := th.selectedDim
				if cursor {
					st = th.selected
				}
				edge := " "
				if cursor && sel == m.sel {
					edge = "▌"
				}
				b.WriteString(st.Width(w).Render(edge+ansi.Strip(text)) + "\n")
			case cursor && sel == m.sel:
				b.WriteString(th.cursorEdge.Render("▌") + th.selectedDim.Width(w-1).Render(ansi.Strip(text)) + "\n")
			default:
				b.WriteString(lipgloss.NewStyle().Width(w).Render(" "+text) + "\n")
			}
		}
	}
	row(selNew, "+ New agent")
	blank()
	archived := 0
	for _, a := range m.agents {
		if a.ArchivedAt != nil {
			archived++
		}
	}
	agentRow := func(a api.Agent, indent string) {
		meta := fmt.Sprintf("  %s · %s", shownID(a), a.Isolation)
		if a.Inbox > 0 {
			meta += fmt.Sprintf(" · ✉ %d", a.Inbox)
		}
		if a.Asks > 0 {
			meta += fmt.Sprintf(" · ? %d", a.Asks)
		}
		if a.Problem != "" {
			meta = "  " + th.err.Render("! ") + truncate(a.Problem, w-6-len(indent))
		}
		// A team's lead wears a crown; an agent it made, an arrow from it, as
		// does one an agent made through the control service.
		mark := ""
		switch {
		case a.Leads != nil:
			mark = "♛ "
		case a.MadeBy != "", a.MadeVia != "":
			mark = "↳ "
		}
		metaLine := indent + th.dim.Render(meta)
		// What it runs beside its turn, as marks alone at the line's end.
		if tm := taskMarks(a.State.Tasks, false); tm != "" && a.ArchivedAt == nil {
			room := w - 2 - lipgloss.Width(tm) - 1
			metaLine = truncate(metaLine, room)
			metaLine += strings.Repeat(" ", max(room-lipgloss.Width(metaLine), 0)+1) + th.user.Render(tm)
		}
		row(a.ID, indent+th.agentIcon(a, m.frame)+" "+mark+title(a), metaLine)
	}
	for _, g := range m.liveGroups() {
		if g.team == "" {
			agentRow(g.agents[0], "")
			continue
		}
		arrow, folded := "▾", m.foldedTeams[g.team]
		if folded {
			arrow = "▸"
		}
		head := th.dim.Render(arrow+" ") + th.title.Render(g.name) + th.dim.Render(fmt.Sprintf(" · %d", len(g.agents)))
		if folded {
			// Folded, a team shows each agent's icon, those that want a
			// look first, so none is out of sight.
			as := slices.Clone(g.agents)
			slices.SortStableFunc(as, func(x, y api.Agent) int { return lookRank(x) - lookRank(y) })
			var icons strings.Builder
			for _, a := range as {
				icons.WriteString(th.agentIcon(a, m.frame))
			}
			head += " " + icons.String()
		}
		lines := []string{head}
		for _, a := range g.agents {
			if r := a.Leads; r != nil {
				// The numbers first: the sidebar is narrow.
				run := "  " + tokenCount(r.Spent)
				if r.Budget > 0 {
					run += "/" + tokenCount(r.Budget)
				}
				if r.Best != nil {
					run += fmt.Sprintf(" · best %g", *r.Best)
				}
				lines = append(lines, th.dim.Render(run+" · "+r.Status))
			}
		}
		row(teamItem+g.team, lines...)
		if !folded {
			for _, a := range g.agents {
				agentRow(a, "  ")
			}
		}
	}
	blank()
	arrow := "▸"
	if m.showArchived {
		arrow = "▾"
	}
	row(selArchived, th.dim.Render(fmt.Sprintf("%s Archived (%d)", arrow, archived)))
	if m.showArchived {
		for _, l := range m.archivedLines() {
			indent := "  "
			if len(l.sessions) > 1 {
				arrow, open := "▸", m.openLines[l.line]
				if open {
					arrow = "▾"
				}
				cur := m.lineAgent(l)
				row(lineItem+l.line, th.dim.Render(fmt.Sprintf("  %s %s · %d sessions", arrow, shownID(cur), len(l.sessions))))
				if !open {
					continue
				}
				indent = "    "
			}
			for _, a := range l.sessions {
				row(a.ID, th.dim.Render(indent+title(a)+" · "+shownID(a)))
			}
		}
	}
	blank()
	row(selIsolations, "⚙ Isolations")
	row(selServices, "⚿ Services")
	return m.scrollSidebar(strings.TrimSuffix(b.String(), "\n"), h, top, bottom)
}

// scrollSidebar keeps the sidebar where it was unless the lines from top to
// bottom would leave sight, then moves it just enough to bring them back.
func (m *Model) scrollSidebar(s string, h, top, bottom int) string {
	lines := strings.Split(s, "\n")
	if top >= 0 && h > 0 {
		if bottom >= m.sideTop+h {
			m.sideTop = bottom - h + 1
		}
		if top < m.sideTop {
			m.sideTop = top
		}
	}
	m.sideTop = max(min(m.sideTop, len(lines)-h), 0)
	return strings.Join(lines[m.sideTop:min(m.sideTop+h, len(lines))], "\n")
}

// lookRank is how much an agent wants a look, the most first: asking,
// failed, interrupted, idle, working, parked.
func lookRank(a api.Agent) int {
	switch a.State.Status {
	case event.StatusBlocked:
		return 0
	case event.StatusError:
		return 1
	case event.StatusInterrupted:
		return 2
	case event.StatusWorking, event.StatusStarting:
		return 4
	}
	if a.Parked {
		return 5
	}
	return 3
}

func (m *Model) renderMain(w, h int) string {
	th := m.th
	if m.help {
		return m.renderHelp(w)
	}
	switch m.view {
	case viewNewAgent:
		if m.newForm == nil {
			break
		}
		f := m.newForm
		var b strings.Builder
		b.WriteString(th.title.Render("New agent") + "\n\n")
		b.WriteString(f.render(th, w))
		b.WriteString("\n" + th.dim.Render(fmt.Sprintf("  %s create · %s next field · ←/→ change · %s cancel",
			m.keys.Label("submit"), m.keys.Label("focus_next"), m.keys.Label("back"))) + "\n")
		switch {
		case f.busy:
			b.WriteString("\n" + th.working.Render(spinner[m.frame%len(spinner)]+" creating the agent…") + "\n")
		case f.err != "":
			b.WriteString("\n" + th.err.Render("  "+f.err) + "\n")
		}
		return b.String()
	case viewIsolations:
		if m.isoPage != nil && m.isoPage.expose != nil {
			return m.renderExpose(w)
		}
		if m.isoPage != nil && m.isoPage.clis != nil {
			return m.renderCLIs(w)
		}
		if m.isoPage != nil {
			return m.renderIsolations(w)
		}
	case viewServices:
		if m.svcPage != nil {
			return m.renderServices(w)
		}
	case viewTeam:
		if m.teamPage != nil {
			return m.renderTeam(w)
		}
	}
	if _, ok := m.agent(m.openID); ok {
		if m.tasks != nil && m.tasks.agent == m.openID {
			return m.renderTasks(w, h)
		}
		return m.renderAgent(w)
	}
	return m.renderLanding()
}

func (m *Model) renderLanding() string {
	th, k := m.th, m.keys
	lines := []string{
		th.title.Render("No agent selected"),
		"",
		fmt.Sprintf("  %s  new agent", th.key.Render(k.Label("new_agent"))),
		fmt.Sprintf("  %s  isolations", th.key.Render(k.Label("isolations"))),
		fmt.Sprintf("  %s  services (credential proxies)", th.key.Render(k.Label("services"))),
		fmt.Sprintf("  %s  all keys", th.key.Render(k.Label("help"))),
	}
	if len(m.isolations) == 0 {
		lines = append(lines, "", th.dim.Render("  Start by creating an isolation: agents run inside one."))
	}
	return strings.Join(lines, "\n")
}

func (m *Model) renderAgent(w int) string {
	th, k := m.th, m.keys
	a, _ := m.agent(m.openID)
	c := m.convo(a.ID)

	status := th.agentIcon(a, m.frame) + " " + string(a.State.Status)
	if a.Parked && a.State.Status == event.StatusIdle {
		status = th.agentIcon(a, m.frame) + " parked"
	}
	if a.ArchivedAt != nil {
		status = th.dim.Render("archived")
	}
	if a.Inbox > 0 {
		status = th.dim.Render(fmt.Sprintf("✉ %d waiting  ", a.Inbox)) + status
	}
	if a.Asks > 0 {
		status = th.working.Render(fmt.Sprintf("? %d ask(s) for you: psps ask  ", a.Asks)) + status
	}
	facts := fmt.Sprintf("%s · %s · %s", a.Kind, a.Isolation, shownID(a))
	if a.Team != "" {
		facts += " · team " + a.Team
	}
	left := th.title.Render(truncate(title(a), w/2)) + "  " + th.dim.Render(facts)
	gap := max(w-lipgloss.Width(left)-lipgloss.Width(status)-1, 1)
	header := left + strings.Repeat(" ", gap) + status
	ruleStyle := th.rule
	if m.focus == focusConvo {
		ruleStyle = th.focusRule
	}
	second := ruleStyle.Render(strings.Repeat("─", w))
	if a.Problem != "" {
		second = th.err.Render(truncate("⚠ "+a.Problem, w))
	}

	var parts []string
	parts = append(parts, header, second, m.vp.View())

	if pend := c.pending(); len(pend) > 0 {
		ap := pend[0]
		more := ""
		if len(pend) > 1 {
			more = fmt.Sprintf(" (+%d more)", len(pend)-1)
		}
		line1 := th.warn.Render("⚠ "+ap.Kind+more+": ") + truncate(ap.Summary, w-lipgloss.Width(ap.Kind)-12)
		line2 := th.dim.Render(fmt.Sprintf("  %s to answer", k.Label("approvals")))
		switch {
		case m.approving && ap.Questions != nil:
			an := m.answeringFor(ap)
			q := ap.Questions[an.q]
			head := q.Question
			if q.Header != "" {
				head = q.Header + ": " + head
			}
			line1 = th.warn.Render(fmt.Sprintf("? (%d/%d) ", an.q+1, len(ap.Questions))) + truncate(head, w-10)
			var opts []string
			for i, o := range q.Options {
				mark := ""
				if q.MultiSelect {
					mark = "[ ] "
					if an.picked[i] {
						mark = "[x] "
					}
				}
				opts = append(opts, fmt.Sprintf("%d %s%s", i+1, mark, o.Label))
			}
			parts = append(parts, line1, "  "+truncate(strings.Join(opts, "  "), w-2))
			pick := "number picks"
			if q.MultiSelect {
				pick = "numbers pick · enter next"
			}
			line2 = th.selected.Render(fmt.Sprintf(" %s · %s decline (then say it in a message) · %s decline and stop · %s later ",
				pick, k.Label("decline"), k.Label("cancel_turn"), k.Label("back")))
			parts = append(parts, line2)
		case m.approving:
			line2 = th.selected.Render(fmt.Sprintf(" %s accept · %s decline · %s decline and stop · %s later ",
				k.Label("accept"), k.Label("decline"), k.Label("cancel_turn"), k.Label("back")))
			parts = append(parts, line1, line2)
		default:
			parts = append(parts, line1, line2)
		}
	}
	if m.settings != nil {
		parts = append(parts, th.title.Render("Agent settings"), strings.TrimRight(m.settings.render(th, w), "\n"))
		parts = append(parts, th.dim.Render(fmt.Sprintf("  %s save · %s close · ←/→ change", k.Label("submit"), k.Label("back"))))
	}

	if hint := "  " + k.Label("tasks") + " output"; tasksLine(a, w) != "" {
		parts = append(parts, th.user.Render(tasksLine(a, max(w-ansi.StringWidth(hint), 10)))+th.dim.Render(hint))
	}
	inRule := th.rule
	if m.focus == focusInput {
		inRule = th.focusRule
	}
	parts = append(parts, inRule.Render(strings.Repeat("─", w)))
	button := th.dim.Render("⚙ " + k.Label("agent_settings"))
	if m.settings != nil {
		button = th.user.Render("⚙ settings")
	}
	input := lipgloss.NewStyle().Width(w - 13).Render(m.input.View())
	parts = append(parts, lipgloss.JoinHorizontal(lipgloss.Top, input, " ", lipgloss.NewStyle().Width(12).Align(lipgloss.Right).Render(button)))
	return strings.Join(parts, "\n")
}

func (m *Model) renderStatus() string {
	th, k := m.th, m.keys
	var left string
	switch {
	case m.confirm != nil:
		left = th.warn.Render(" " + m.confirm.prompt)
	case m.prompt != nil:
		left = th.warn.Render(" "+m.prompt.label+" ") + m.prompt.in.View()
	case m.flash != "" && time.Now().Before(m.flashUntil):
		if m.flashErr {
			left = th.flashErr.Render(" " + m.flash)
		} else {
			left = th.ok.Render(" " + m.flash)
		}
	default:
		var hints []string
		switch m.focus {
		case focusSidebar:
			hints = []string{"↑↓ move", k.Label("open") + " open", k.Label("new_agent") + " new", k.Label("rename_agent") + " rename",
				k.Label("agent_id") + " ID", k.Label("archive") + " archive", k.Label("fork") + " fork", k.Label("restore") + " restore", k.Label("delete_agent") + " delete", k.Label("toggle_archived") + " archived",
				k.Label("focus_next") + " next pane"}
		case focusConvo:
			hints = []string{"↑↓ scroll", k.Label("page_up") + "/" + k.Label("page_down") + " page", k.Label("focus_next") + " next pane"}
		case focusInput:
			hints = []string{k.Label("send") + " send", k.Label("newline") + " newline", k.Label("agent_settings") + " settings",
				k.Label("interrupt") + " interrupt", k.Label("back") + " back"}
		case focusMain:
			hints = []string{k.Label("back") + " back"}
		}
		hints = append(hints, k.Label("help")+" keys")
		left = th.dim.Render(" " + strings.Join(hints, " · "))
	}
	right := th.dim.Render(fmt.Sprintf("%d agents ", len(m.agents)))
	if m.prompt != nil {
		right = th.dim.Render(fmt.Sprintf("enter save · %s cancel ", k.Label("back")))
	}
	if m.connErr != "" {
		right = th.err.Render("daemon unreachable ")
	}
	gap := max(m.width-lipgloss.Width(left)-lipgloss.Width(right), 1)
	return truncate(left, m.width-lipgloss.Width(right)) + strings.Repeat(" ", gap) + right
}

func (m *Model) renderHelp(w int) string {
	th := m.th
	var b strings.Builder
	b.WriteString(th.title.Render("Keys") + th.dim.Render("   (any key closes; rebind them in ~/.config/psps/keys.toml)") + "\n")
	ctx := ""
	for _, bd := range defaultBindings {
		if bd.context != ctx {
			ctx = bd.context
			b.WriteString("\n" + th.user.Render(ctx) + "\n")
		}
		keys := strings.Join(m.keys.keys[bd.action], ", ")
		b.WriteString(fmt.Sprintf("  %-22s %s\n", th.key.Render(truncate(keys, 22)), bd.help))
	}
	return b.String()
}

// tokenCount is n as people read it: 950, 12.3k, 4.1M.
func tokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// taskMarks are a mark per kind of task an agent's CLI runs beside its
// turn, subagents first, each with how many when counted.
func taskMarks(tasks []driver.Task, counted bool) string {
	var b strings.Builder
	for _, k := range taskKinds(tasks) {
		b.WriteString(taskMark(k))
		if counted {
			b.WriteString(strconv.Itoa(countKind(tasks, k)))
		}
		b.WriteString(" ")
	}
	return strings.TrimSpace(b.String())
}

func taskMark(kind string) string {
	switch kind {
	case driver.TaskAgent:
		return "◆"
	case driver.TaskShell:
		return "$"
	}
	return "•"
}

func taskKinds(tasks []driver.Task) []string {
	var ks []string
	for _, t := range tasks {
		if !slices.Contains(ks, t.Kind) {
			ks = append(ks, t.Kind)
		}
	}
	rank := func(k string) int {
		switch k {
		case driver.TaskAgent:
			return 0
		case driver.TaskShell:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(ks, func(x, y string) int { return rank(x) - rank(y) })
	return ks
}

func countKind(tasks []driver.Task, kind string) int {
	n := 0
	for _, t := range tasks {
		if t.Kind == kind {
			n++
		}
	}
	return n
}

// tasksLine is the line over the message box of what the agent's CLI runs
// beside its turn: how many of each kind, then what each is.
func tasksLine(a api.Agent, w int) string {
	tasks := a.State.Tasks
	if len(tasks) == 0 || a.ArchivedAt != nil {
		return ""
	}
	var what []string
	for _, k := range taskKinds(tasks) {
		for _, t := range tasks {
			if t.Kind == k {
				what = append(what, cmp.Or(t.Description, t.Kind))
			}
		}
	}
	return truncate(taskMarks(tasks, true)+" running: "+strings.Join(what, " · "), w)
}
