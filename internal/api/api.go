// Package api holds the request and response types of the daemon's HTTP API,
// shared by the daemon and every client (CLI, TUI, web).
package api

import (
	"encoding/json"
	"time"

	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/customproxy"
	"github.com/hongzio/psps/internal/store"
)

// Version is the release this psps was built as, set by the build with
// -ldflags "-X github.com/hongzio/psps/internal/api.Version=0.1.0" (the
// Homebrew formula does); any other build is "dev".
var Version = "dev"

type Health struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	PID     int    `json:"pid"`
	// Web is the URL this daemon serves its web UI on, or empty with
	// WebError saying why it does not.
	Web      string `json:"web,omitempty"`
	WebError string `json:"web_error,omitempty"`
}

type Isolation struct {
	store.Isolation
	EnvKeys []string `json:"env_keys,omitempty"`
	State   string   `json:"state"`
	// Runtime is what runs its VM: "container" (Apple's) or "krun".
	Runtime string `json:"runtime"`
	// FenceState is "verified", "off", or why agents cannot start.
	FenceState string `json:"fence_state"`
	// Health, for a running isolation, is HealthMemoryFull or HealthStuck
	// when it runs but cannot work, empty when it can or was not looked
	// into; HealthDetail says what was seen.
	Health       string `json:"health,omitempty"`
	HealthDetail string `json:"health_detail,omitempty"`
	// Proxies is "up" while the credential proxies' tunnel is open, or
	// what is keeping it down.
	Proxies string `json:"proxies,omitempty"`
	// Accounts names the account each agent CLI uses, by CLI; a CLI with
	// none uses a login made inside the isolation.
	Accounts map[driver.Kind]string `json:"accounts,omitempty"`
	// DiskSize is how much its home holds at most, in bytes, and DiskUsed
	// how much of it the Mac holds: krun isolations only, read from the
	// volume on the Mac. DiskSize is the limit once the VM has applied it.
	DiskSize int64 `json:"disk_size,omitempty"`
	DiskUsed int64 `json:"disk_used,omitempty"`
}

// What keeps a running isolation from working (Isolation.Health).
const (
	HealthMemoryFull = "memory full"
	HealthStuck      = "not answering"
	// HealthPreparing is a VM readying its disks before anything runs in
	// it: a resize takes minutes. It is busy, not stuck.
	HealthPreparing = "preparing its disks"
)

type CreateIsolation struct {
	Name   string `json:"name"`
	CPUs   int    `json:"cpus,omitempty"`
	Memory string `json:"memory,omitempty"`
	// Swap is a swap file for the VM, like 8G; "" or "0" is none.
	Swap string `json:"swap,omitempty"`
	// Disk is the most its home holds, /tmp and /var/tmp with it, like 100G;
	// "" or "0" is no limit.
	// krun only.
	Disk string `json:"disk,omitempty"`
	// Fence is "on" (default) or "off".
	Fence string `json:"fence,omitempty"`
	// Runtime is what runs the VM: "krun" (libkrun, run by psps; the
	// default) or "container" (Apple's).
	Runtime string `json:"runtime,omitempty"`
}

// MigrateIsolation moves an isolation to another runtime, Runtime ("krun"
// only, from container), keeping its volumes; Purge deletes the ones it
// had in the old runtime once it runs in the new.
type MigrateIsolation struct {
	Runtime string `json:"runtime"`
	Purge   bool   `json:"purge,omitempty"`
}

// UpdateIsolation renames an isolation or resizes its VM; what it leaves out
// stays as it is. A new name changes nothing but the name: everything else
// knows the isolation by its ID, and agents keep running. A new size
// replaces the container (container cannot resize one): running agents end
// and start again on their next message; sessions and workspaces are kept.
// A new swap is turned on in the running VM, but the first one an
// isolation gets replaces the container too: swapon needs a capability
// psps gives only a container with swap. A new disk limit replaces the
// container as a new size does, and its VM resizes its home before
// anything runs in it; the answer waits for that, which takes minutes when
// a shrink moves much. A shrink is refused, before anything changes, when
// the home holds too much for it or the Mac has no room for what it moves.
type UpdateIsolation struct {
	Name   string  `json:"name,omitempty"`
	CPUs   *int    `json:"cpus,omitempty"`
	Memory *string `json:"memory,omitempty"`
	Swap   *string `json:"swap,omitempty"`
	Disk   *string `json:"disk,omitempty"`
}

// SetEnv sets (non-nil) or removes (nil) isolation environment entries.
type SetEnv map[string]*string

type Agent struct {
	store.Agent
	// Isolation is the name of the isolation it runs in.
	Isolation string       `json:"isolation"`
	State     driver.State `json:"state"`
	// Problem is an infrastructure error (isolation down, shim unreachable)
	// that the agent's own status cannot express.
	Problem string `json:"problem,omitempty"`
	// Inbox is how many mails from other agents wait for it.
	Inbox int `json:"inbox,omitempty"`
	// Crons is how many of its crons are on.
	Crons int `json:"crons,omitempty"`
	// Todos is how many prompts are put aside for it.
	Todos int `json:"todos,omitempty"`
	// Asks is how many of its open asks wait on the operator, AsksWaiting
	// how many on the agent (the operator replied).
	Asks        int `json:"asks,omitempty"`
	AsksWaiting int `json:"asks_waiting,omitempty"`
	// AskNotes is how many replies and additions its open asks hold: the
	// web reads them again when it changes.
	AskNotes int `json:"ask_notes,omitempty"`
	// Team is the name of the team its line is in, TeamID its ID; the
	// sidebar groups a team's live agents.
	Team   string `json:"team,omitempty"`
	TeamID string `json:"team_id,omitempty"`
	// Icon is the one the operator picked for its line, if any.
	Icon *store.Icon `json:"icon,omitempty"`
	// NoArchive: its line is kept from archiving, so it is not archived by
	// mistake; archiving it is refused until this is off.
	NoArchive bool `json:"no_archive,omitempty"`
	// Leads is the run of the team it leads, if it leads one.
	Leads *TeamBrief `json:"leads,omitempty"`
	// Host: it is the admin agent, on the Mac itself, in no isolation.
	Host bool `json:"host,omitempty"`
	// Watching is how many of its watches are open: it waits to hear what
	// came of what it sent. WatchedBy are those that wait on it, by the ID
	// they go by. WatchStalled is how many of either are stalled: the work
	// went with a process, and waits for the operator to resume it.
	Watching     int      `json:"watching,omitempty"`
	WatchedBy    []string `json:"watched_by,omitempty"`
	WatchStalled int      `json:"watch_stalled,omitempty"`
	// Compacting: the turn it is in is autocompact's /compact, not work:
	// its end is no turn of the operator's to look at.
	Compacting bool `json:"compacting,omitempty"`
}

// Autocompact is autocompact: while on, psps sends /compact to an agent
// that is free and whose last message is Minutes old, unless that last
// request was /compact already.
type Autocompact struct {
	On      bool `json:"on"`
	Minutes int  `json:"minutes"`
}

// Watch is an open watch, as the operator and its sender see it: who
// waits on whom, and where the target is. State is "waiting" (it has not
// read the message), "reading" (it works on it), "background" (its turn
// ended with tasks in the background) or "stalled" (its process ended with
// them, and it waits for the operator to resume it).
type Watch struct {
	store.Watch
	SenderID        string        `json:"sender_id,omitempty"`
	TargetID        string        `json:"target_id,omitempty"`
	TargetName      string        `json:"target_name,omitempty"`
	TargetIsolation string        `json:"target_isolation,omitempty"`
	State           string        `json:"state"`
	TargetStatus    event.Status  `json:"target_status,omitempty"`
	Background      int           `json:"background,omitempty"`
	Tasks           []driver.Task `json:"tasks,omitempty"`
	// LastAnswer is the end of the last thing the target said in its
	// turn so far, or its last turn.
	LastAnswer   string     `json:"last_answer,omitempty"`
	LastActivity *time.Time `json:"last_activity,omitempty"`
}

// AgentWatches are an agent's open watches (Sent) and those on it.
type AgentWatches struct {
	Sent     []Watch `json:"sent"`
	Received []Watch `json:"received"`
}

// Admin is admin mode: on while an admin agent runs on the Mac itself, in
// no isolation, as the user. Kind and Dir are its; Recent are the
// directories admin agents were started in, the latest first; Home is what
// ~ stands for on the Mac. Account is the shared account its CLI uses,
// empty for the CLI's own login on the Mac.
type Admin struct {
	On      bool        `json:"on"`
	Agent   string      `json:"agent,omitempty"`
	Kind    driver.Kind `json:"kind,omitempty"`
	Dir     string      `json:"dir,omitempty"`
	Account string      `json:"account,omitempty"`
	Recent  []string    `json:"recent"`
	Home    string      `json:"home"`
}

// SetAdmin turns admin mode on, or starts its agent over in another
// directory or with the other CLI. Account is a shared account for the
// CLI to use; empty, its own login on the Mac. Another account alone
// keeps the conversation and restarts the CLI with it.
type SetAdmin struct {
	Kind    driver.Kind `json:"kind"`
	Dir     string      `json:"dir"`
	Account string      `json:"account,omitempty"`
}

// DeletedArchived is what deleting archived agents in bulk did: Deleted
// are the IDs that went, Failed those that stayed, each with why. Kept are
// the deleted whose workspace a purge left: psps did not make it, or
// another agent works there. Stopped is set when it was stopped before the
// end.
type DeletedArchived struct {
	Deleted []string        `json:"deleted"`
	Failed  []FailedDelete  `json:"failed,omitempty"`
	Kept    []KeptWorkspace `json:"kept,omitempty"`
	Stopped bool            `json:"stopped,omitempty"`
}

// FailedDelete is an archived agent a bulk delete left, and why.
type FailedDelete struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// KeptWorkspace is a deleted agent's workspace its purge left.
type KeptWorkspace struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
}

// DeletedAgent is what deleting one agent did: KeptWorkspace is its
// workspace if a purge left it.
type DeletedAgent struct {
	KeptWorkspace string `json:"kept_workspace,omitempty"`
}

// DeleteStep is a line of a bulk delete's progress, one per agent as it is
// done with it: Error if it stayed, KeptWorkspace if its purge left that.
type DeleteStep struct {
	ID            string `json:"id"`
	Error         string `json:"error,omitempty"`
	KeptWorkspace string `json:"kept_workspace,omitempty"`
}

// AgentOrder is a sidebar list's lines, from the top.
type AgentOrder struct {
	Lines []string `json:"lines"`
}

// AgentOrders are both sidebar lists' lines, from the top, with the
// dividers ("divider:<id>") among them and, in the live one, the teams
// ("team:<id>"), every one of which is in Teams. A team's agents come in
// /v1/agents in its order, where it is in the live list.
type AgentOrders struct {
	Live     []string `json:"live"`
	Archived []string `json:"archived"`
	Teams    []Team   `json:"teams"`
}

// Team is a team as the sidebar draws it, with its lead's run if it has a
// lead.
type Team struct {
	store.Team
	Run *TeamBrief `json:"run,omitempty"`
}

// TeamBrief is what a team's head says of its run.
type TeamBrief struct {
	// Lead is the lead's line.
	Lead string `json:"lead"`
	// Status is a sentence: what the run is doing now.
	Status string `json:"status"`
	// Spent is the tokens (driver.Tokens.New) used of Budget, 0 for none.
	Spent  int64    `json:"spent"`
	Budget int64    `json:"budget"`
	Best   *float64 `json:"best,omitempty"`
	// Eval is the eval as it is now, Last the one before it, if any.
	Eval *EvalNow   `json:"eval,omitempty"`
	Last *EvalBrief `json:"last,omitempty"`
}

// EvalNow is a team's eval as it is now. State is one of:
//   - running: it runs (Started), as a job of Runner or in Isolation
//   - queued: its job waits on Runner, Place in line
//   - waiting: the round goes on (Waiting says on what); its end runs one
//   - approval: the round ended and waits for Waiting's verdict, asked at
//     Since (as Why)
//   - due: the round ended at Since and no eval has started; a minute of
//     that is something wrong
//   - idle: nothing has changed since the last eval
//   - none: the team has no eval, or its run is stopped
type EvalNow struct {
	State string `json:"state"`
	// Number is the number it will be kept as.
	Number  int64     `json:"number,omitempty"`
	Why     string    `json:"why,omitempty"`
	Since   time.Time `json:"since,omitzero"`
	Started time.Time `json:"started,omitzero"`
	Place   int       `json:"place,omitempty"`
	Job     string    `json:"job,omitempty"`
	Runner  string    `json:"runner,omitempty"`
	// Isolation is where a command eval runs ("" in the lead's).
	Isolation string `json:"isolation,omitempty"`
	Note      string `json:"note,omitempty"`
	// Usual is the median of what the last few took, Limit its limit.
	Usual   time.Duration `json:"usual,omitempty"`
	Limit   time.Duration `json:"limit,omitempty"`
	Waiting string        `json:"waiting,omitempty"`
	// Stoppable: the operator can stop it (a job's).
	Stoppable bool `json:"stoppable,omitempty"`
}

// EvalBrief is an eval that ended, as a team's head shows it.
type EvalBrief struct {
	ID      int64         `json:"id"`
	At      time.Time     `json:"at"`
	Took    time.Duration `json:"took"`
	Score   *float64      `json:"score,omitempty"`
	NotRun  bool          `json:"not_run,omitempty"`
	NewBest bool          `json:"new_best,omitempty"`
	// Note is why it has no score.
	Note string `json:"note,omitempty"`
}

// PutTeam makes a team, or renames one.
type PutTeam struct {
	Name string `json:"name"`
}

// PutLead makes an agent its team's lead, or sets its terms; a term left
// out keeps what it was, or its default. Setting it again resumes a run
// psps stopped.
type PutLead struct {
	Agent       string  `json:"agent"`
	Budget      *int64  `json:"budget,omitempty"`
	MaxLive     *int    `json:"max_live,omitempty"`
	PlanCeiling *int    `json:"plan_ceiling,omitempty"`
	TurnMinutes *int    `json:"turn_minutes,omitempty"`
	Eval        *string `json:"eval,omitempty"`
	EvalDir     *string `json:"eval_dir,omitempty"`
	EvalMinutes *int    `json:"eval_minutes,omitempty"`
	// EvalIsolation names the isolation the eval runs in, on a copy of
	// EvalDir; "" is the lead's own.
	EvalIsolation *string `json:"eval_isolation,omitempty"`
	// EvalJob names the runner the eval is a job of instead; "" is none.
	EvalJob  *string  `json:"eval_job,omitempty"`
	Target   *float64 `json:"target,omitempty"`
	NoTarget bool     `json:"no_target,omitempty"`
	Patience *int     `json:"patience,omitempty"`
	// CompactFirst: the lead's conversation is compacted before it hears
	// a round's score.
	CompactFirst *bool `json:"compact_first,omitempty"`
	// Approver names the agent a round is put to, "" for none;
	// ApproveMode is store.ApproveGate (the default) or ApproveNotify.
	Approver    *string `json:"approver,omitempty"`
	ApproveMode *string `json:"approve_mode,omitempty"`
}

// PostReview is the verdict on a team's round waiting for its approver:
// store.VerdictApprove or VerdictReject, with a note for the lead.
type PostReview struct {
	Verdict string `json:"verdict"`
	Note    string `json:"note,omitempty"`
}

// TeamRun is a team with a lead, as its operator and its lead see it.
type TeamRun struct {
	Team store.Team `json:"team"`
	// Lead is the ID the lead goes by, LeadLine its line.
	Lead     string             `json:"lead"`
	LeadLine string             `json:"lead_line"`
	Settings store.LeadSettings `json:"settings"`
	// EvalIsolation is the name of Settings.EvalIsolation.
	EvalIsolation string    `json:"eval_isolation,omitempty"`
	Since         time.Time `json:"since"`
	Stopped       string    `json:"stopped,omitempty"`
	// TeamsOff is the lead's isolation while it has no team service: the
	// run is paused, and news waits for the lead.
	TeamsOff string `json:"teams_off,omitempty"`
	Status   string `json:"status"`
	// Spent is what the lead and its agents used since it became the lead.
	Spent driver.Tokens `json:"spent"`
	// Plan are the plan windows of the CLIs its agents run on.
	Plan       []PlanWindow `json:"plan,omitempty"`
	Evaluating bool         `json:"evaluating,omitempty"`
	Eval       *EvalNow     `json:"eval,omitempty"`
	// Evals are the latest, oldest first; Best the best of all, and Stale
	// how many have come since without a new one.
	Evals []store.Eval `json:"evals"`
	Best  *store.Eval  `json:"best,omitempty"`
	Stale int          `json:"stale"`
	// Approver is the approver as it goes by now, ApproverLive whether it
	// has a live session; Review is the round waiting for its verdict,
	// Reviews the latest, oldest first.
	Approver     string         `json:"approver,omitempty"`
	ApproverLive bool           `json:"approver_live,omitempty"`
	Review       *store.Review  `json:"review,omitempty"`
	Reviews      []store.Review `json:"reviews,omitempty"`
	// Agents are the lead's live agents; Archived counts the rest.
	Agents   []TeamAgent `json:"agents"`
	Archived int         `json:"archived"`
}

// PlanWindow is a plan window of the account a kind of CLI runs on in an
// isolation.
type PlanWindow struct {
	Kind driver.Kind `json:"kind"`
	driver.Limit
}

// TeamAgent is an agent a lead made, as the run shows it.
type TeamAgent struct {
	ID          string        `json:"id"`
	Role        string        `json:"role"`
	Kind        driver.Kind   `json:"kind"`
	Model       string        `json:"model,omitempty"`
	Status      event.Status  `json:"status"`
	TurnSince   *time.Time    `json:"turn_since,omitempty"`
	TurnMinutes int           `json:"turn_minutes,omitempty"`
	Spent       driver.Tokens `json:"spent"`
	// Waits is what it waits for the operator to approve.
	Waits string `json:"waits,omitempty"`
	// Answer is its last answer, in the view of it alone.
	Answer string `json:"answer,omitempty"`
	// Watch is how its turns that end with tasks in the background are
	// held: "settle", at work until a turn ends with none, or "turn".
	// Background is how many it runs; InBackground, that it counts as at
	// work for them; Released, that its lead (or its turn's limit) counted
	// it done though they run on; Stalled, how many its process took with
	// it as it ended, waiting for the operator to resume it.
	Watch        string `json:"watch,omitempty"`
	Background   int    `json:"background,omitempty"`
	InBackground bool   `json:"in_background,omitempty"`
	Released     bool   `json:"released,omitempty"`
	Stalled      int    `json:"stalled,omitempty"`
}

// TeamRelease is what a lead's agent was at as its lead released it.
type TeamRelease struct {
	ID         string        `json:"id"`
	Background int           `json:"background,omitempty"`
	Tasks      []driver.Task `json:"tasks,omitempty"`
	Stalled    int           `json:"stalled,omitempty"`
	// Answers are its last answers of the turns its lead did not hear
	// of, oldest first; LastAnswer the end of the last thing it said.
	Answers    []string `json:"answers,omitempty"`
	LastAnswer string   `json:"last_answer,omitempty"`
	Note       string   `json:"note"`
}

// TeamAgentNew is an agent a lead makes.
type TeamAgentNew struct {
	Role        string      `json:"role"`
	Kind        driver.Kind `json:"kind"`
	Prompt      string      `json:"prompt"`
	Model       string      `json:"model,omitempty"`
	Effort      string      `json:"effort,omitempty"`
	Workdir     string      `json:"workdir,omitempty"`
	TurnMinutes int         `json:"turn_minutes,omitempty"`
}

// Mail is one agent's mail to another. From and To are the two agents as
// they are called now (as it was called, for a sender that is gone), with
// the isolations the mail went between. Sent: the agent whose mail this
// was asked for wrote it.
type Mail struct {
	ID            int64  `json:"id"`
	From          string `json:"from"`
	FromIsolation string `json:"from_isolation"`
	To            string `json:"to"`
	ToIsolation   string `json:"to_isolation"`
	Sent          bool   `json:"sent,omitempty"`
	// State is MailWaiting, MailDelivered or MailDiscarded.
	State       string     `json:"state"`
	Text        string     `json:"text"`
	CreatedAt   time.Time  `json:"created_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	DiscardedAt *time.Time `json:"discarded_at,omitempty"`
}

// Mail states: in the recipient's inbox; handed to it as a turn; taken out
// of the inbox unread by the operator.
const (
	MailWaiting   = "waiting"
	MailDelivered = "delivered"
	MailDiscarded = "discarded"
)

// Cleared is how many mails a cleared inbox held.
type Cleared struct {
	Removed int `json:"removed"`
}

// UpdateAgent renames an agent, live or archived, or changes its own ID;
// what it leaves out stays as it is. Only what people call it changes: a
// running turn carries on.
type UpdateAgent struct {
	Name *string `json:"name,omitempty"`
	// Handle is the agent's own ID, unique among all agents; "" takes it
	// away, leaving the key psps gave it.
	Handle *string `json:"handle,omitempty"`
	// Parked parks an idle agent: it needs no look until it does something
	// again, which takes it out of being parked.
	Parked *bool `json:"parked,omitempty"`
	// Team puts its line, every session of it, in the team of that name,
	// made if there is none; "" takes it out of its team.
	Team *string `json:"team,omitempty"`
	// Icon gives its line, every session of it, that icon; one with no
	// name takes its icon away.
	Icon *store.Icon `json:"icon,omitempty"`
	// CutLoose takes its line, every session of it, from the agent that
	// made it, a team's lead or one through the control service: that one
	// no longer has it as its own.
	// NoArchive keeps its line, every session of it, from archiving, or
	// stops keeping it.
	NoArchive *bool `json:"no_archive,omitempty"`
	CutLoose  bool  `json:"cut_loose,omitempty"`
}

type CreateAgent struct {
	Isolation string      `json:"isolation"`
	Kind      driver.Kind `json:"kind"`
	Prompt    string      `json:"prompt"`
	Name      string      `json:"name,omitempty"`
	// Handle is an ID of the operator's for it, unique among all agents;
	// without one it gets an adjective-noun nobody else has.
	Handle string `json:"handle,omitempty"`
	Repo   string `json:"repo,omitempty"`
	// Workdir is where in the isolation it works, made if missing (Repo
	// cloned into it); ~ is the agent's home. Without one it gets a
	// workspace of its own under ~/work.
	Workdir string         `json:"workdir,omitempty"`
	Options driver.Options `json:"options"`
	// Team is the name of the team it starts in, made if there is none.
	Team string `json:"team,omitempty"`
}

// Dirs are the directories in an isolation a typed path could go on to:
// those in Parent whose names begin with what follows its last slash.
type Dirs struct {
	Parent string   `json:"parent"`
	Dirs   []string `json:"dirs"` // whole paths, each ending in a slash
	Home   string   `json:"home"` // what ~ stands for
}

// Models are the models an agent CLI offers in an isolation, as one of its
// processes there last said, for a new agent's to be picked from. From is
// the isolation that said them, when the one asked of has not yet. None
// when none has said.
type Models struct {
	Models []driver.Choice `json:"models"`
	From   string          `json:"from,omitempty"`
}

type Message struct {
	Text string `json:"text"`
	// Files go with Text, which may then be empty: images or any other
	// file.
	Files []Attachment `json:"files,omitempty"`
	// Key, if given, is the sender's own for this message: sent again with
	// it, as one does whose answer was lost, it is not a second one.
	Key string `json:"key,omitempty"`
}

// An Attachment is a file sent with a message: its name, which a file
// that is not an image is kept under, and its bytes (base64 in JSON).
type Attachment struct {
	Name string `json:"name,omitempty"`
	Data []byte `json:"data"`
}

// Sent is what came of a message. Done, for a message that was one of
// psps's commands, is what psps did instead of sending it; Agent, after
// /new, is the key of the agent that took its place.
type Sent struct {
	Done  string `json:"done,omitempty"`
	Agent string `json:"agent,omitempty"`
	// Side: Agent is a side agent, made by /btw.
	Side bool `json:"side,omitempty"`
}

// Commands are what may be typed in a message to an agent, for a message
// box to offer: psps's own first, then its CLI's.
type Commands struct {
	Commands []Command `json:"commands"`
}

type Command struct {
	driver.Command
	// Psps: psps does it itself, and the agent is not sent it.
	Psps bool `json:"psps,omitempty"`
}

// Files are the files in an agent's workspace, by their paths in it, for
// a message to name one. Asked for a folder (?dir=), Files is what is in
// it, a folder's path ending in /.
type Files struct {
	Files []string `json:"files"`
	// Ignored is what git ignores (out of a repository, node_modules): its
	// files, and its folders by their names alone, ending in /.
	Ignored []string `json:"ignored,omitempty"`
	// Truncated: there are more than these.
	Truncated bool `json:"truncated,omitempty"`
	// Root is the folder listed, whole: the workspace unless another was
	// asked for.
	Root string `json:"root,omitempty"`
	// Shallow: Root is out of a repository, and Files is what is in it
	// itself, a folder's name ending in /, listed when it is opened.
	Shallow bool `json:"shallow,omitempty"`
}

// File kinds: how the web's viewer shows a file.
const (
	FileText     = "text"      // Text holds it, the first FileTextMax bytes
	FileImage    = "image"     // Data holds it, base64
	FileBinary   = "binary"    // neither: not shown
	FileTooLarge = "too_large" // an image over FileImageMax: not sent
)

// The most of a file that is sent: of text, the rest cut off; an image
// larger is not sent at all.
const (
	FileTextMax  = 1 << 20
	FileImageMax = 8 << 20
	// FileDownloadMax is the most of a file that is downloaded whole.
	FileDownloadMax = 100 << 20
)

// File is a file in an agent's isolation, for the web's viewer to show.
type File struct {
	// Path is where it is, whole: a path asked relative is to the agent's
	// workdir, one starting with ~ to the home there.
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Kind  string    `json:"kind"`
	// Type is its media type, by its name or else what it starts with.
	Type      string `json:"type,omitempty"`
	Text      string `json:"text,omitempty"`
	Data      string `json:"data,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// StatFiles asks which of Paths are files in an agent's isolation.
type StatFiles struct {
	Paths []string `json:"paths"`
}

// FileStat is one of them that is a file: Path as it was asked, Abs whole.
type FileStat struct {
	Path  string    `json:"path"`
	Abs   string    `json:"abs"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// FileStats are those of the paths asked that are files.
type FileStats struct {
	Files []FileStat `json:"files"`
}

// Branch is the git branch an agent's workspace is on: a commit when it is
// on none, "" when it is no repository.
type Branch struct {
	Branch string `json:"branch"`
}

// Rewind replaces a message the agent got: Event is that message's event
// ID; the agent goes back to before it and gets Text instead.
type Rewind struct {
	Event int64  `json:"event"`
	Text  string `json:"text"`
}

// Crons are an agent's crons, with the time zone their schedules are read
// in: the Mac's.
type Crons struct {
	Zone  string       `json:"zone"`
	Crons []store.Cron `json:"crons"`
}

// ControlView is what the control service opens to an isolation's agents:
// its env's actions, on the agents of the isolations it reaches (by name,
// its own first), and how many agents they made through it are live, of
// how many they may.
type ControlView struct {
	Env     string   `json:"env"`
	Allow   []string `json:"allow"`
	Reach   []string `json:"reach"`
	Live    int      `json:"live"`
	MaxLive int      `json:"max_live"`
	// Elsewhere is the approvals of an agent made in another isolation:
	// ask, or auto when the operator gave it and the maker has as much.
	Elsewhere string `json:"elsewhere_approvals"`
}

// ControlExec is what a command an agent ran in an isolation through the
// control service printed (stdout and stderr together, the end of it when
// Cut), and its exit code.
type ControlExec struct {
	Exit   int    `json:"exit"`
	Output string `json:"output"`
	Cut    bool   `json:"cut,omitempty"`
}

// PutCron sets a cron of an agent's: a cron expression or "@every 30m" for
// Schedule, the message, and store.CronSkip or store.CronWait for what a
// run that finds the agent busy does. What is left out stays as it is; a
// new cron is on, and skips.
type PutCron struct {
	Schedule *string `json:"schedule,omitempty"`
	Prompt   *string `json:"prompt,omitempty"`
	IfBusy   *string `json:"if_busy,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	// Once: sent once, then removed; it waits if the agent is busy.
	Once *bool `json:"once,omitempty"`
	// Compact: each run first sends the agent /compact, and the message
	// once it is idle after it.
	Compact *bool `json:"compact,omitempty"`
}

// AddTodo puts a prompt aside for an agent.
type AddTodo struct {
	Text string `json:"text"`
	// Auto sends it by itself, oldest first, one each time a turn of the
	// agent's ends in idle.
	Auto bool `json:"auto,omitempty"`
}

// PutTodo changes a todo; what is left out stays as it is.
type PutTodo struct {
	Auto *bool `json:"auto,omitempty"`
}

// AddBookmark keeps one of an agent's messages: Event is its event's ID.
type AddBookmark struct {
	Agent string `json:"agent"`
	Event int64  `json:"event"`
	Note  string `json:"note,omitempty"`
	// CreatedAt is when it was first kept, for one let go and taken back:
	// it keeps its place.
	CreatedAt time.Time `json:"created_at,omitzero"`
}

// PutBookmark changes a bookmark's note; empty, it has none.
type PutBookmark struct {
	Note *string `json:"note,omitempty"`
}

type Decision struct {
	Decision driver.Decision `json:"decision"`
	// Answers answer a question (an approval of kind "question"): each
	// question's text to an option's label, labels joined with ", " where
	// several may be picked, or an answer of the person's own. Accepting
	// one needs every question answered.
	Answers map[string]string `json:"answers,omitempty"`
}

type Error struct {
	Error string `json:"error"`
}

// Service describes one credential proxy, enough for a client to build its
// forms and flags.
type Service struct {
	Name     string        `json:"name"`
	Summary  string        `json:"summary"`
	Ports    []int         `json:"ports"`
	Fields   []proxy.Field `json:"fields"`
	Settings []proxy.Field `json:"settings"`
	// Secrets are the credential fields `psps env secret` asks for; Login
	// means a browser login writes them instead.
	Secrets []string `json:"secrets,omitempty"`
	Login   bool     `json:"login,omitempty"`
	// Replaces means turning it on or off for an isolation, or changing
	// one of its envs, replaces the isolation's container (share): running
	// agents end and start again on their next message.
	Replaces bool `json:"replaces,omitempty"`
	// Forwards means its envs are ports of the isolation's on the Mac's
	// 127.0.0.1 (port), which an Exposure lists with what listens.
	Forwards bool `json:"forwards,omitempty"`
	// OneEnv means an isolation has it with exactly one env (control).
	OneEnv bool `json:"one_env,omitempty"`
	// Custom means the operator installed it (psps svc); SecretFiles are
	// its secrets that span lines (a key), for forms to give a box.
	Custom      bool     `json:"custom,omitempty"`
	SecretFiles []string `json:"secret_files,omitempty"`
}

// Env is an env definition as clients see it: never the secret, only
// whether it is set.
type Env struct {
	store.Env
	// MissingSecrets names the credential fields not yet stored; empty when
	// the env's secret is complete or the service keeps none.
	MissingSecrets []string `json:"missing_secrets,omitempty"`
	SecretError    string   `json:"secret_error,omitempty"`
	// CredentialElsewhere: the env takes its credential from somewhere
	// other than a stored secret (git's token command), so none is missing.
	CredentialElsewhere bool     `json:"credential_elsewhere,omitempty"`
	ExposedTo           []string `json:"exposed_to,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
	// Status is what the service knows of the env beyond its definition
	// (a skill from GitHub: whether there is an update).
	Status *proxy.EnvStatus `json:"status,omitempty"`
}

// Exposure is one service's state for one isolation.
type Exposure struct {
	Service string `json:"service"`
	Enabled bool   `json:"enabled"`
	store.Exposure
	// Missing names exposed envs the registry no longer has.
	Missing []string `json:"missing,omitempty"`
	// Forwards are a forwarding service's ports; Error says why one is not
	// listening on the Mac.
	Forwards []Forward `json:"forwards,omitempty"`
	// Warning is what turning it on costs, said once it is on: a team's
	// eval its isolation runs is refused while it has the service.
	Warning string `json:"warning,omitempty"`
}

type Forward struct {
	proxy.Forward
	// URL is where it is opened on the Mac.
	URL   string `json:"url"`
	Error string `json:"error,omitempty"`
}

// Expose turns a service on for an isolation, or changes what it serves.
// A nil Envs keeps the current list.
type Expose struct {
	Envs     []string    `json:"envs"`
	Default  string      `json:"default_env,omitempty"`
	Settings proxy.Patch `json:"settings"`
}

// ChoicesRequest asks a service for a Lookup field's choices. Env names a
// stored env whose definition and secret are the starting point; Set and
// Secret are what a form has typed so far, which win.
type ChoicesRequest struct {
	Env    string            `json:"env,omitempty"`
	Set    map[string]any    `json:"set,omitempty"`
	Secret map[string]string `json:"secret,omitempty"`
}

type Check struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// Severities of a verify check. An isolation check failing means a
// guarantee is broken; a config check failing means something is set up
// wrong or not at all.
const (
	SevIsolation = "isolation"
	SevConfig    = "config"
)

// VerifyCheck is one measured guarantee.
type VerifyCheck struct {
	Check    string `json:"check"`
	OK       bool   `json:"ok"`
	Severity string `json:"severity"`
	Expected string `json:"expected,omitempty"`
	Got      string `json:"got"`
	Detail   string `json:"detail,omitempty"`
}

// Killed is `psps iso kill`: the Mac's processes that ended an isolation's
// container, its runtime helper and its VM; none when it was not running.
type Killed struct {
	Processes []int `json:"processes"`
}

// Verify is `psps iso verify`: an isolation's guarantees, measured now.
type Verify struct {
	Isolation string        `json:"isolation"`
	Checks    []VerifyCheck `json:"checks"`
}

// Exit codes of `psps iso verify`, as isolate's.
const (
	VerifyOK        = 0
	VerifyIsolation = 1
	VerifyConfig    = 2
)

func (v Verify) ExitCode() int {
	code := VerifyOK
	for _, c := range v.Checks {
		switch {
		case c.OK:
		case c.Severity == SevIsolation:
			return VerifyIsolation
		default:
			code = VerifyConfig
		}
	}
	return code
}

// CLI is an agent CLI in an isolation as an agent there finds it: its
// account and the isolation's environment applied.
type CLI struct {
	Tool     driver.Kind `json:"tool"`
	Version  string      `json:"version,omitempty"`
	LoggedIn bool        `json:"logged_in"`
	// Method is how it is logged in: "Claude subscription",
	// "CLAUDE_CODE_OAUTH_TOKEN", "ChatGPT", "API key", …
	Method string `json:"method,omitempty"`
	Email  string `json:"email,omitempty"`
	// Account is the account the isolation uses for it, if any.
	Account string `json:"account,omitempty"`
	// Error is why the state could not be read.
	Error string `json:"error,omitempty"`
	// Login is the login in progress, or the one that just ended.
	Login *CLILogin `json:"login,omitempty"`
}

// CLI login states.
const (
	CLILoginStarting  = "starting"  // the CLI has not said where to go yet
	CLILoginOpen      = "open"      // waiting for the browser
	CLILoginVerifying = "verifying" // Claude's code was handed over
	CLILoginDone      = "done"
	CLILoginFailed    = "failed"
)

// CLILogin is an agent CLI's own login, run by the daemon inside the
// isolation. Claude's ends on a page showing a code to paste back
// (NeedsCode); Codex's asks for Code to be typed at URL and notices by
// itself.
type CLILogin struct {
	Tool      driver.Kind `json:"tool"`
	State     string      `json:"state"`
	URL       string      `json:"url,omitempty"`
	Code      string      `json:"code,omitempty"`
	NeedsCode bool        `json:"needs_code,omitempty"`
	// Message is the CLI's last words once the login ended.
	Message string    `json:"message,omitempty"`
	Expires time.Time `json:"expires"`
}

// CLICode is the code Claude's login page shows.
type CLICode struct {
	Code string `json:"code"`
}

// AccountKind is a kind of agent CLI credential an Account can hold: one
// that stays valid wherever it is used at once, so any number of isolations
// can share it. (A ChatGPT login cannot: its refresh token is single-use,
// so Codex logs in inside each isolation.)
type AccountKind struct {
	Name string      `json:"name"`
	Tool driver.Kind `json:"tool"`
	// Env is the variable agents start with.
	Env     string `json:"env"`
	Summary string `json:"summary"`
	// Prefix is what every value of the kind starts with.
	Prefix string `json:"prefix,omitempty"`
}

var AccountKinds = []AccountKind{
	{Name: "claude-token", Tool: driver.Claude, Env: "CLAUDE_CODE_OAUTH_TOKEN", Prefix: "sk-ant-oat",
		Summary: "a token from `claude setup-token`: your Claude subscription, valid for a year"},
	{Name: "anthropic-api-key", Tool: driver.Claude, Env: "ANTHROPIC_API_KEY", Prefix: "sk-ant-api",
		Summary: "an Anthropic Console API key, billed per use"},
}

func AccountKindNamed(name string) (AccountKind, bool) {
	for _, k := range AccountKinds {
		if k.Name == name {
			return k, true
		}
	}
	return AccountKind{}, false
}

// Account is an account as clients see it: never the secret.
type Account struct {
	store.Account
	Tool driver.Kind `json:"tool"`
	// UsedBy are the isolations that use it.
	UsedBy []string `json:"used_by,omitempty"`
	// SecretError is why its secret cannot be read; empty when it can.
	SecretError string `json:"secret_error,omitempty"`
}

// PutAccount adds an account (Kind and Secret required) or replaces an
// account's secret.
type PutAccount struct {
	Kind   string `json:"kind,omitempty"`
	Secret string `json:"secret"`
}

// UseAccount sets the account an isolation's CLI uses; "" goes back to a
// login inside the isolation.
type UseAccount struct {
	Account string `json:"account"`
}

// LoginStart begins a browser login for a service whose credential is one.
// Redirect is a loopback address the caller may be listening on; empty
// picks one nobody is, and the operator pastes back where the browser
// landed.
type LoginStart struct {
	Redirect string `json:"redirect,omitempty"`
}

type Login struct {
	ID       string    `json:"id"`
	URL      string    `json:"url"`
	Redirect string    `json:"redirect"`
	Expires  time.Time `json:"expires"`
}

// EnvRename is an env's new name (POST /v1/envs/{service}/{name}/rename).
type EnvRename struct {
	Name string `json:"name"`
}

// LoginFinish carries the address the browser landed on, or its query.
type LoginFinish struct {
	Callback string `json:"callback"`
}

// EventsTail is the end of an agent's history (GET .../events?tail=N):
// Earlier is whether there are events before these.
type EventsTail struct {
	Events  []event.Event `json:"events"`
	Earlier bool          `json:"earlier"`
}

// ToolOutput is the start of what a tool call put out (GET
// .../outputs?events=ID), and how many lines come after it.
type ToolOutput struct {
	Text string `json:"text"`
	More int    `json:"more,omitempty"`
}

// Ask is an ask as the operator sees it: an agent's, by the ID it goes
// by now, with its name and isolation.
type Ask struct {
	store.Ask
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name,omitempty"`
	Isolation string `json:"isolation"`
	// Verdict is what became of it, in a few words.
	Verdict string `json:"verdict"`
	// Transfer is the file a transfer moves, its isolations by name.
	Transfer *Transfer `json:"transfer,omitempty"`
}

// Transfer is the file a transfer ask moves: from isolation From's Path to
// isolation To's Dest, Size bytes with SHA256, which it must still have
// when approved. Routed is whether the route from From to To is still
// allowed.
type Transfer struct {
	From     string     `json:"from"`
	Path     string     `json:"path"`
	To       string     `json:"to"`
	Dest     string     `json:"dest"`
	Size     int64      `json:"size"`
	SHA256   string     `json:"sha256"`
	Routed   bool       `json:"routed"`
	CopiedAt *time.Time `json:"copied_at,omitempty"`
}

// Route is a direction the operator allowed files to be transferred in,
// its isolations by name.
type Route struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	CreatedAt time.Time `json:"created_at"`
}

// VolumeCheck is a read of the disk a shared folder is on that has waited
// two seconds or more: macOS asking on the Mac whether psps may read a
// removable volume, or a disk that stopped answering. What needs the folder
// waits with it, isolations starting among them, until it ends or the
// operator skips it; skipped, they go on without the folder until it ends.
// Shares are the share envs of the folder, Isolations those they are
// exposed to, by name.
type VolumeCheck struct {
	ID         string    `json:"id"`
	Path       string    `json:"path"`
	Since      time.Time `json:"since"`
	Skipped    bool      `json:"skipped"`
	Shares     []string  `json:"shares,omitempty"`
	Isolations []string  `json:"isolations,omitempty"`
}

// AnswerAsk closes an ask. Outcome is yes or no for a confirm, done or
// cant for a task, empty for a question (which takes Pick, from 1, or
// Text, or both), and dismiss for any: closed without an answer.
type AnswerAsk struct {
	Outcome string `json:"outcome,omitempty"`
	Pick    int    `json:"pick,omitempty"`
	Text    string `json:"text,omitempty"`
}

// ReplyAsk adds the operator's words to an open ask and keeps it open.
type ReplyAsk struct {
	Text string `json:"text"`
}

// KanbanBoard is a kanban env as a board: its color, the isolations given
// it, and whether it is an isolation's default.
type KanbanBoard struct {
	Name  string `json:"name"`
	Color string `json:"color"`
	// Slug names its cards: ACME-12.
	Slug       string   `json:"slug"`
	Default    bool     `json:"default,omitempty"`
	Isolations []string `json:"isolations"`
}

// KanbanCard is a card with what it is shown with: its key (K-12), its
// board's color and its assignee's name.
type KanbanCard struct {
	store.KanbanCard
	Key          string `json:"key"`
	Color        string `json:"color"`
	AssigneeName string `json:"assignee_name,omitempty"`
	// Tasks and TasksDone count the checklist in its body.
	Tasks     int `json:"tasks,omitempty"`
	TasksDone int `json:"tasks_done,omitempty"`
}

// Kanban is what an isolation sees (or, without one, every board): its
// boards and their cards, and what its agents may do on them.
type Kanban struct {
	Isolation string        `json:"isolation,omitempty"`
	Boards    []KanbanBoard `json:"boards"`
	Cards     []KanbanCard  `json:"cards"`
	Allow     []string      `json:"allow,omitempty"`
}

// KanbanEvent is a line of a board's history, with its card's key and
// title as they are now.
type KanbanEvent struct {
	store.KanbanEvent
	Key       string `json:"key"`
	CardTitle string `json:"card_title"`
	Color     string `json:"color"`
	// FromName and ToName are an assignee change's agents, by name.
	FromName string `json:"from_name,omitempty"`
	ToName   string `json:"to_name,omitempty"`
}

// KanbanCardDetail is a card with its comments and its history.
type KanbanCardDetail struct {
	KanbanCard
	Comments []store.KanbanComment `json:"comments"`
	History  []KanbanEvent         `json:"history"`
}

// NewCard makes a card; Status is todo when left out, Board the
// isolation's default (an agent's) when left out.
type NewCard struct {
	Board    string `json:"board"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Status   string `json:"status"`
	Assignee string `json:"assignee"`
}

// CheckTask checks the item-th item (from 0) of a card's checklist, or
// unchecks it; Text, when given, is the item's text as the caller saw it,
// so a checklist changed since is not checked in the wrong place.
type CheckTask struct {
	Item    int    `json:"item"`
	Checked bool   `json:"checked"`
	Text    string `json:"text"`
}

// KanbanText is a comment's text.
type KanbanText struct {
	Text string `json:"text"`
}

// TaskOutputMax is the most of a background task's output sent at once: the
// end of it, where there is more.
const TaskOutputMax = 1 << 20

// TaskOutput is what one of an agent's background tasks wrote, read from
// the file in its isolation that the agent's CLI keeps it in, or another
// file the task's processes write to.
type TaskOutput struct {
	Task driver.Task `json:"task"`
	// Path is the file read; Size and MTime are of it whole.
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	// From is where in the file Text starts: past its start where the file
	// is larger than TaskOutputMax, or at the offset asked for, to read
	// only what was added since.
	From int64  `json:"from"`
	Text string `json:"text"`
	// To is where in the file Text ends: the offset to read on from.
	To int64 `json:"to"`
	// Rendered: Text is the file made readable (a subagent's transcript),
	// not the file itself; it is the end of it whole each time.
	Rendered bool `json:"rendered,omitempty"`
	// Running: a process of the task is alive. Writes are the files its
	// processes write their output to besides Path, a log file or
	// /dev/null: where a command sent what it prints. Known only while it
	// runs, and only in a Linux isolation.
	Running bool     `json:"running,omitempty"`
	Writes  []string `json:"writes,omitempty"`
}

// CustomService is a service the operator installed, as `psps svc ls`
// shows it. Error is why its folder does not load now (it is not served);
// Changed, that its files were edited on the Mac since it was installed.
type CustomService struct {
	Name        string                `json:"name"`
	Summary     string                `json:"summary,omitempty"`
	Origin      customproxy.Origin    `json:"origin"`
	Manifest    *customproxy.Manifest `json:"manifest,omitempty"`
	Error       string                `json:"error,omitempty"`
	Changed     bool                  `json:"changed,omitempty"`
	Warnings    []string              `json:"warnings,omitempty"`
	Envs        []string              `json:"envs"`
	Running     int                   `json:"running,omitempty"`
	InstalledAt time.Time             `json:"installed_at"`
	UpdatedAt   time.Time             `json:"updated_at"`
	// Unchanged answers an update that found nothing new.
	Unchanged bool `json:"unchanged,omitempty"`
}

// CustomSource is a source to look in: a folder of the Mac's (absolute) or
// a GitHub repository, with the ref to read and the git env whose token
// reads a private one.
type CustomSource struct {
	Source string `json:"source"`
	Ref    string `json:"ref,omitempty"`
	GitEnv string `json:"git_env,omitempty"`
}

// CustomScan is what a source has.
type CustomScan struct {
	Where    string              `json:"where"`
	Services []customproxy.Found `json:"services"`
}

// SavedSource is a source kept to install from again: Source is
// owner/repo[/PATH] or a folder's path, Where what it is in words.
type SavedSource struct {
	ID      int64     `json:"id"`
	Source  string    `json:"source"`
	Ref     string    `json:"ref,omitempty"`
	GitEnv  string    `json:"git_env,omitempty"`
	Where   string    `json:"where"`
	AddedAt time.Time `json:"added_at"`
}

// SourceAdded is a source kept, and what it has.
type SourceAdded struct {
	Source SavedSource `json:"source"`
	Scan   CustomScan  `json:"scan"`
}

// CustomInstall installs the services named (all of them with All, the
// only one when the source has one) from a source.
type CustomInstall struct {
	CustomSource
	Names []string `json:"names,omitempty"`
	All   bool     `json:"all,omitempty"`
}

// CustomUpdate fetches an installed service again from where it came
// from: Ref follows another ref, GitEnv reads with another git env's token
// ("" unauthenticated), Force replaces an edit made on the Mac.
type CustomUpdate struct {
	Ref    string  `json:"ref,omitempty"`
	GitEnv *string `json:"git_env,omitempty"`
	Force  bool    `json:"force,omitempty"`
}

// CustomRunRequest is an action the operator runs, as an agent would.
type CustomRunRequest struct {
	Env    string          `json:"env"`
	Action string          `json:"action"`
	Input  json.RawMessage `json:"input,omitempty"`
	// Wait is how many seconds to wait for it to end (0: the default).
	Wait int `json:"wait,omitempty"`
}

// CustomRun is a run of an action, with what it printed. State is its
// status; ExitCode is the script's, once it has ended.
type CustomRun struct {
	Run       int64      `json:"run"`
	Service   string     `json:"service"`
	Env       string     `json:"env"`
	Action    string     `json:"action"`
	State     string     `json:"state"`
	ExitCode  *int       `json:"exit_code,omitempty"`
	Error     string     `json:"error,omitempty"`
	Stdout    string     `json:"stdout"`
	Stderr    string     `json:"stderr"`
	StdoutCut int64      `json:"stdout_cut,omitempty"`
	StderrCut int64      `json:"stderr_cut,omitempty"`
	Note      string     `json:"note,omitempty"`
	Isolation string     `json:"isolation,omitempty"`
	Agent     string     `json:"agent,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}
