// Package shimproto is the wire format between the psps daemon and psps-shim,
// the process that owns agents inside an isolation.
//
// A connection carries one Request line and one Response line. For attach it
// then stays open: the shim streams Record lines, and every line the daemon
// sends is written verbatim to the agent's stdin.
//
// The shim is deliberately protocol-agnostic. It never parses what an agent
// says; it only keeps a durable, sequenced log of both directions. Everything
// that understands Claude Code or Codex lives in the daemon, so the shim — the
// one component whose upgrade means restarting every agent — rarely changes.
package shimproto

import (
	"strconv"
	"time"
)

// Version is reported by ping so the daemon can tell an outdated shim apart.
// 2 added `psps-shim tunnel` and `psps-shim sync`, which the credential
// proxies need; 3 lets the tunnel connect the daemon to the isolation's own
// loopback, which forwarded ports need; 4 opens 3030 (Linear's) as well; 5
// syncs binary files and prunes what a skill no longer has; 6 manages paths
// named psps as well as gero, gero's name before; 7 opens 3031 (KIS's); 8
// mounts a krun VM's shared folders nosuid,nodev; 9 checks a krun VM's
// disks before mounting them, resizes them to their limit, puts /tmp and
// /var/tmp on its home, says how its start goes and unmounts them when it
// ends.
const Version = "9"

// ProxiesVersion and ForwardsVersion are the first shims that serve the
// credential proxies and forwarded ports, SkillsVersion the first that
// syncs the operator's skills whole: an isolation whose image predates one
// goes without it until `psps iso upgrade`. RenameVersion is the first that
// writes psps-* skills: one before has its skills under gero-* still.
// SharesVersion is the first that mounts a krun VM's shared folders
// nosuid: only its image's VMs show the files there as the agent's own
// (krun.Share.AsCaller), which makes a writable share writable by agents.
// DiskVersion is the first that resizes a krun VM's home volume to the
// isolation's disk limit (vmexec.PlanDisk): one before fills the volume.
const (
	ProxiesVersion  = "2"
	ForwardsVersion = "3"
	SkillsVersion   = "5"
	RenameVersion   = "6"
	SharesVersion   = "8"
	DiskVersion     = "9"
)

// Dir says which stream a Record came from.
type Dir string

const (
	DirOut Dir = "out" // a line the agent wrote to stdout
	DirErr Dir = "err" // a line the agent wrote to stderr
	DirIn  Dir = "in"  // a line written to the agent's stdin
	DirSys Dir = "sys" // shim lifecycle: started, exited, lost
)

type SysKind string

const (
	SysStarted SysKind = "started"
	SysExited  SysKind = "exited"
	// SysLost means the shim came back (container stop, reboot) and found the
	// agent recorded as running. The process is gone and its exit status is
	// unknown — to a reader of the log this is an exit that interrupted
	// whatever was in flight.
	SysLost SysKind = "lost"
)

// Record is one line of an agent's durable log. Seq is gapless and strictly
// increasing per agent, across every process the agent has ever had, so a
// reader can resume from the last Seq it processed.
type Record struct {
	Seq  int64     `json:"seq"`
	Time time.Time `json:"t"`
	Dir  Dir       `json:"dir"`
	Line string    `json:"line,omitempty"`
	Sys  *Sys      `json:"sys,omitempty"`
}

type Sys struct {
	Kind     SysKind  `json:"kind"`
	PID      int      `json:"pid,omitempty"`
	Argv     []string `json:"argv,omitempty"`
	ExitCode int      `json:"exit_code,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Spec is the process to run for an agent.
type Spec struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir,omitempty"`
	// Env entries (KEY=VALUE) are appended to the shim's base agent
	// environment, so they win over it.
	Env []string `json:"env,omitempty"`
}

type Op string

const (
	OpPing   Op = "ping"
	OpStart  Op = "start"
	OpAttach Op = "attach"
	OpList   Op = "list"
	OpSignal Op = "signal"
)

type Request struct {
	Op    Op     `json:"op"`
	Agent string `json:"agent,omitempty"`
	Spec  *Spec  `json:"spec,omitempty"`
	// After is the last Seq the caller has; attach replays everything later.
	After int64 `json:"after,omitempty"`
	// Signal is TERM, INT or KILL, delivered to the agent's process group.
	Signal string `json:"signal,omitempty"`
}

type Response struct {
	OK     bool        `json:"ok"`
	Error  string      `json:"error,omitempty"`
	Agent  *AgentInfo  `json:"agent,omitempty"`
	Agents []AgentInfo `json:"agents,omitempty"`
	// LastSeq, on attach, is the newest Seq at the moment the attach began.
	// Records up to it are catch-up; anything later is live.
	LastSeq int64  `json:"last_seq,omitempty"`
	Version string `json:"version,omitempty"`
}

type AgentInfo struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	PID     int    `json:"pid,omitempty"`
	LastSeq int64  `json:"last_seq"`
}

// The credential proxies' addresses inside an isolation. They are fixed, as
// in isolate, so the address an agent types never varies; `psps-shim tunnel`
// opens nothing outside this range.
const (
	TunnelPortLo = 3020
	TunnelPortHi = 3031
)

// PortVersion is the first shim whose tunnel opens port: the ones past
// 3029 came after the range first stopped there, and 3031 after it
// stopped at 3030.
// AtLeast is whether shim version v is want or later. Versions are numbers
// written as text, so they are compared as numbers: "10" comes after "9".
// A v that is not one ("", for a shim not heard from) is not; a caller that
// takes an unknown shim to be current says so itself.
func AtLeast(v, want string) bool {
	n, err := strconv.Atoi(v)
	w, werr := strconv.Atoi(want)
	return err == nil && werr == nil && n >= w
}

func PortVersion(port int) string {
	switch {
	case port > 3030:
		return "7"
	case port > 3029:
		return "4"
	}
	return ProxiesVersion
}

// SyncRequest is what `psps-shim sync` makes true inside the isolation: the
// files psps manages there (skills, the proxies' environment, git's URL
// rewrite) and the ones it no longer wants. It is idempotent; the daemon
// sends the whole desired set every time.
type SyncRequest struct {
	Files  []SyncFile `json:"files"`
	Remove []string   `json:"remove,omitempty"`
	// Prune names DIR/PREFIX: everything in DIR whose name starts with
	// PREFIX, and anything under it, goes unless it is one of Files or holds
	// one. A skill taken away, or a file a skill no longer has, is removed
	// although nothing remembers it was there.
	Prune []string `json:"prune,omitempty"`
}

type SyncFile struct {
	Path    string `json:"path"`
	Mode    uint32 `json:"mode"`
	Agent   bool   `json:"agent,omitempty"` // owned by the agent user, not root
	Content string `json:"content"`
	// Base64 says Content is base64: a file that is not UTF-8 text, which
	// JSON's strings cannot carry.
	Base64 bool `json:"base64,omitempty"`
}

type SyncResult struct {
	Written []string `json:"written,omitempty"`
	Removed []string `json:"removed,omitempty"`
}
