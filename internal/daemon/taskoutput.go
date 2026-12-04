package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/store"
)

// The web and the TUI show what an agent's background tasks print. The
// agent's CLI keeps each task's output in a file in the isolation; a
// command run there may send its own elsewhere (> app.log, > /dev/null),
// which psps sees from where its processes' stdout and stderr point.

// taskOutputScript reads file $1 (a glob is its first match) from offset
// $2 to its size then, at most $3 bytes: the end of it where it holds
// more; -1 reads its end. With $4 set it also lists where the stdout and stderr of the
// processes under those writing to it point. It prints:
//
//	psps:path PATH
//	psps:ok SIZE MTIME FROM
//	psps:run            (some process writes to it)
//	psps:fd TARGET      (one per other target)
//	psps:data
//	base64 of the bytes
const taskOutputScript = `f=$1
case "$f" in *'*'*) for g in $f; do f=$g; break; done;; esac
if [ ! -e "$f" ]; then echo psps:none; exit 0; fi
if [ ! -f "$f" ] || [ ! -r "$f" ]; then echo psps:unreadable; exit 0; fi
r=$(readlink -f "$f" 2>/dev/null) && f=$r
s=$(` + statFmt + `) || exit 1
size=${s%% *}
from=$2; max=$3
if [ "$from" -lt 0 ] || [ "$from" -gt "$size" ]; then from=$((size - max)); fi
if [ $((size - from)) -gt "$max" ]; then from=$((size - max)); fi
if [ "$from" -lt 0 ]; then from=0; fi
echo "psps:path $f"
echo "psps:ok $s $from"
if [ -n "$4" ] && [ -d /proc/self/fd ]; then
	roots=""
	for d in /proc/[0-9]*; do
		for n in 1 2; do
			if [ "$(readlink "$d/fd/$n" 2>/dev/null)" = "$f" ]; then roots="$roots ${d#/proc/}"; break; fi
		done
	done
	if [ -n "$roots" ]; then
		echo psps:run
		cat /proc/[0-9]*/stat 2>/dev/null | sed -n 's/^\([0-9]*\) .*) . \([0-9]*\) .*/\1 \2/p' |
		awk -v roots="$roots" 'BEGIN { n = split(roots, r, " "); for (i = 1; i <= n; i++) in_[r[i]] = 1 }
			{ p[NR] = $1; q[NR] = $2 }
			END { ch = 1; while (ch) { ch = 0; for (i = 1; i <= NR; i++) if (!(p[i] in in_) && (q[i] in in_)) { in_[p[i]] = 1; ch = 1 } }
				for (k in in_) print k }' |
		while read -r p; do
			for n in 1 2; do
				t=$(readlink "/proc/$p/fd/$n" 2>/dev/null) && [ "$t" != "$f" ] && echo "psps:fd $t"
			done
		done | sort -u
	fi
fi
echo psps:data
if [ "$size" -gt "$from" ]; then tail -c "+$((from + 1))" "$f" | head -c "$((size - from))" | base64; fi`

// TaskOutput reads what the agent's background task id wrote: its own
// output file, or file, one its processes write to instead. from is the
// offset to read from, for what was added since; -1 reads the end.
func (m *Manager) TaskOutput(ctx context.Context, id, taskID, file string, from int64) (api.TaskOutput, error) {
	ag, err := m.Agent(id)
	if err != nil {
		return api.TaskOutput{}, err
	}
	all := append(slices.Clone(ag.State.Tasks), ag.State.Ended...)
	i := slices.IndexFunc(all, func(t driver.Task) bool { return t.ID == taskID })
	if taskID == "" || i < 0 {
		return api.TaskOutput{}, fmt.Errorf("task %q of agent %s: %w", taskID, ag.ID, store.ErrNotFound)
	}
	t := all[i]
	out := api.TaskOutput{Task: t}
	if t.Output == "" {
		return out, httpError{http.StatusNotFound, fmt.Errorf("where task %s writes its output is not known", taskID)}
	}
	a, container, home, err := m.viewerAgent(ag.ID)
	if err != nil {
		return out, err
	}
	p, procs := t.Output, "1"
	if file != "" {
		if p, err = agentPath(a, home, file); err != nil {
			return out, badRequest(err)
		}
		procs = ""
	}
	if t.Status != "" {
		procs = ""
	}
	if _, ok := driver.TaskText(ag.Kind, t, nil); ok && file == "" {
		from = -1
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := m.cli.RunAsAgent(ctx, container, "sh", "-c", taskOutputScript, "sh", p,
		strconv.FormatInt(from, 10), strconv.Itoa(api.TaskOutputMax), procs)
	if err != nil {
		return out, fmt.Errorf("reading %s: %w", p, err)
	}
	head, data, _ := strings.Cut(res, "psps:data")
	for l := range strings.SplitSeq(head, "\n") {
		switch {
		case l == "psps:none":
			return out, fmt.Errorf("%s: %w", p, store.ErrNotFound)
		case l == "psps:unreadable":
			return out, httpError{http.StatusForbidden, fmt.Errorf("%s: the agent may not read it", p)}
		case strings.HasPrefix(l, "psps:path "):
			out.Path = strings.TrimPrefix(l, "psps:path ")
		case strings.HasPrefix(l, "psps:ok "):
			var mtime int64
			if _, err := fmt.Sscanf(l, "psps:ok %d %d %d", &out.Size, &mtime, &out.From); err != nil {
				return out, fmt.Errorf("reading %s: %s", p, res)
			}
			out.MTime = time.Unix(mtime, 0)
		case l == "psps:run":
			out.Running = true
		case strings.HasPrefix(l, "psps:fd "):
			if w := strings.TrimPrefix(l, "psps:fd "); taskWrite(w) {
				out.Writes = append(out.Writes, w)
			}
		}
	}
	if out.Path == "" {
		return out, fmt.Errorf("reading %s: %s", p, res)
	}
	b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(data), ""))
	if err != nil {
		return out, fmt.Errorf("reading %s: %w", p, err)
	}
	if file == "" {
		if text, ok := driver.TaskText(ag.Kind, t, b); ok {
			out.Text, out.Rendered = text, true
			return out, nil
		}
	}
	// A character cut at the end is read whole next time.
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if c := b[len(b)-i]; c < utf8.RuneSelf {
			break
		} else if utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				b = b[:len(b)-i]
			}
			break
		}
	}
	out.To = out.From + int64(len(b))
	out.Text = strings.ToValidUTF8(string(b), "�")
	return out, nil
}

// taskWrite is whether a process's stdout or stderr pointing at target is
// where it sends its output: a file, or /dev/null; not a pipe, a socket or
// a terminal.
func taskWrite(target string) bool {
	if !strings.HasPrefix(target, "/") || strings.HasSuffix(target, " (deleted)") {
		return false
	}
	return !strings.HasPrefix(target, "/dev/") || target == "/dev/null"
}
