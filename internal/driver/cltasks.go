package driver

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Claude writes each background task's output to a file of its own,
// <folder>/tasks/<task id>.output: a shell's stdout and stderr together, a
// subagent's transcript. It names the file in the tool result that starts
// the task and in the notification of its end.

// clTaskFile is a task output file named in claude's text.
var clTaskFile = regexp.MustCompile(`(/[^\s"'<>\\]+/tasks/)([A-Za-z0-9_-]+)\.output\b`)

// clEnded is a task that ended, with the log record that said so.
type clEnded struct {
	Task Task  `json:"task"`
	Seq  int64 `json:"seq"`
}

// clTaskState is what the claude driver keeps of its tasks' output.
type clTaskState struct {
	// outputs are the output files claude named, by task id; dir is the
	// folder of the last one, where the others are too.
	outputs map[string]string
	dir     string
	// ended are tasks gone from claude's list, until a turn sent after
	// they ended ends; status is how one ended, from its notification,
	// which may come before it leaves the list.
	ended  []clEnded
	status map[string]string
	// sent is the record of the first message written to claude since its
	// last turn ended: the end of that turn drops what ended before it.
	sent int64
}

// noteTaskFiles learns the output files text names.
func (c *claude) noteTaskFiles(text string) {
	for _, m := range clTaskFile.FindAllStringSubmatch(text, -1) {
		if c.tk.outputs == nil {
			c.tk.outputs = map[string]string{}
		}
		c.tk.outputs[m[2]] = m[0]
		c.tk.dir = m[1]
	}
}

// taskOutput is task id's output file: the one claude named, else where it
// would be in the folder of another, else a glob of where claude keeps the
// session's.
func (c *claude) taskOutput(id string) string {
	if id == "" {
		return ""
	}
	if p := c.tk.outputs[id]; p != "" {
		return p
	}
	if c.tk.dir != "" {
		return c.tk.dir + id + ".output"
	}
	if c.sessionID != "" {
		return path.Join("/tmp/claude-*/*", c.sessionID, "tasks", id+".output")
	}
	return ""
}

// setTasks takes claude's list of tasks running now: one that left it has
// ended.
func (c *claude) setTasks(now []Task, seq int64) {
	// What claude left out of an entry it said before.
	for i, n := range now {
		if j := slices.IndexFunc(c.tasks, func(t Task) bool { return t.ID == n.ID }); j >= 0 && n.Description == "" {
			now[i] = c.tasks[j]
		}
	}
	for _, t := range c.tasks {
		if t.ID != "" && !slices.ContainsFunc(now, func(n Task) bool { return n.ID == t.ID }) {
			c.endTask(t, seq, "")
		}
	}
	// One that runs again (a subagent resumed) is no longer ended.
	c.tk.ended = slices.DeleteFunc(c.tk.ended, func(e clEnded) bool {
		return slices.ContainsFunc(now, func(n Task) bool { return n.ID == e.Task.ID })
	})
	c.tasks = now
}

// endTask keeps t among the ended, with how it ended where known.
func (c *claude) endTask(t Task, seq int64, status string) {
	status = cmp.Or(status, c.tk.status[t.ID], "ended")
	delete(c.tk.status, t.ID)
	t.Status = status
	c.tk.ended = slices.DeleteFunc(c.tk.ended, func(e clEnded) bool { return e.Task.ID == t.ID })
	c.tk.ended = append(c.tk.ended, clEnded{Task: t, Seq: seq})
}

// taskNotified takes a task_notification: the task's output file, and how
// it ended.
func (c *claude) taskNotified(raw json.RawMessage) {
	var n struct {
		TaskID     string `json:"task_id"`
		Status     string `json:"status"`
		OutputFile string `json:"output_file"`
	}
	if json.Unmarshal(raw, &n) != nil || n.TaskID == "" {
		return
	}
	if n.OutputFile != "" {
		if c.tk.outputs == nil {
			c.tk.outputs = map[string]string{}
		}
		c.tk.outputs[n.TaskID] = n.OutputFile
	}
	if n.Status == "" {
		return
	}
	for i := range c.tk.ended {
		if c.tk.ended[i].Task.ID == n.TaskID {
			c.tk.ended[i].Task.Status = n.Status
			return
		}
	}
	if c.tk.status == nil {
		c.tk.status = map[string]string{}
	}
	c.tk.status[n.TaskID] = n.Status
}

// tasksLost ends every task with the process that ran them.
func (c *claude) tasksLost(seq int64) {
	for _, t := range c.tasks {
		if t.ID != "" {
			c.endTask(t, seq, "stopped")
		}
	}
	c.tasks = nil
}

// taskSent notes a message written to claude.
func (c *claude) taskSent(seq int64) {
	if c.tk.sent == 0 {
		c.tk.sent = seq
	}
}

// taskTurnEnded drops, once the turns claude was sent end, the tasks that
// ended before the first of them was sent. A turn claude starts itself on
// a task's end drops none.
func (c *claude) taskTurnEnded() {
	if c.busy || c.tk.sent == 0 {
		return
	}
	sent := c.tk.sent
	c.tk.ended = slices.DeleteFunc(c.tk.ended, func(e clEnded) bool { return e.Seq < sent })
	c.tk.sent = 0
}

// withOutput is tasks with their output files filled in.
func (c *claude) withOutput(ts []Task) []Task {
	out := slices.Clone(ts)
	for i := range out {
		out[i].Output = c.taskOutput(out[i].ID)
	}
	return out
}

func (c *claude) endedTasks() []Task {
	var out []Task
	for _, e := range c.tk.ended {
		out = append(out, e.Task)
	}
	return c.withOutput(out)
}

type clTaskSnap struct {
	Outputs map[string]string `json:"outputs,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Ended   []clEnded         `json:"ended,omitempty"`
	Status  map[string]string `json:"status,omitempty"`
	Sent    int64             `json:"sent,omitempty"`
}

func (s clTaskState) snap() *clTaskSnap {
	return &clTaskSnap{Outputs: s.outputs, Dir: s.dir, Ended: s.ended, Status: s.status, Sent: s.sent}
}

func (s *clTaskSnap) restore() clTaskState {
	if s == nil {
		return clTaskState{}
	}
	return clTaskState{outputs: s.Outputs, dir: s.Dir, ended: s.Ended, status: s.Status, sent: s.Sent}
}

// TaskText is what a task's output file says, to show a person: a
// subagent's transcript as what it said and the tools it called, one
// line each; ok is false where the file is to be shown as it is, as a
// shell's output is. data may start in the middle of a line.
func TaskText(kind Kind, t Task, data []byte) (text string, ok bool) {
	if kind != Claude || t.Kind != TaskAgent {
		return "", false
	}
	var b strings.Builder
	for _, line := range bytes.Split(data, []byte("\n")) {
		var m struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &m) != nil {
			continue // empty, or the end of a line cut off
		}
		var msg clContent
		json.Unmarshal(m.Message, &msg)
		s, bs := blocks(msg.Content)
		switch m.Type {
		case "user":
			if s != "" && b.Len() == 0 {
				fmt.Fprintf(&b, "%s\n\n", strings.TrimSpace(s))
			}
		case "assistant":
			for _, bl := range bs {
				switch bl.Type {
				case "text":
					if t := strings.TrimSpace(bl.Text); t != "" {
						fmt.Fprintf(&b, "%s\n", t)
					}
				case "tool_use":
					fmt.Fprintf(&b, "→ %s", bl.Name)
					if sum := toolSummary(bl.Name, bl.Input); sum != "" {
						fmt.Fprintf(&b, " %s", firstLine(sum, 160))
					}
					b.WriteString("\n")
				}
			}
		}
	}
	return b.String(), true
}

// firstLine is s's first line, at most n runes of it.
func firstLine(s string, n int) string {
	s, _, cut := strings.Cut(s, "\n")
	if r := []rune(s); len(r) > n {
		s, cut = string(r[:n]), true
	}
	if cut {
		s += "…"
	}
	return s
}
