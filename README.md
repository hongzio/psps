<p align="center">
  <img src="docs/assets/hero.svg" alt="psps: a lead agent runs a team of Claude Code and Codex agents toward an eval score, steered from the web, the TUI or a phone" width="100%">
</p>

<p align="center">
  <a href="#get-going-in-a-minute"><b>Quick start</b></a> ·
  <a href="#teams-that-run-themselves">Teams</a> ·
  <a href="#agents-that-talk-schedule-and-delegate">Mail · Cron · Control · Jobs</a> ·
  <a href="#safe-enough-to-leave-running">Safety</a> ·
  <a href="#questions-youre-probably-asking">FAQ</a> ·
  <a href="docs/REFERENCE.md">Reference</a>
</p>

<p align="center">
  <img alt="macOS on Apple silicon" src="https://img.shields.io/badge/macOS-Apple%20silicon-111?logo=apple&logoColor=white">
  <img alt="Claude Code" src="https://img.shields.io/badge/Claude%20Code-supported-d97757">
  <img alt="Codex" src="https://img.shields.io/badge/Codex-supported-10a37f">
  <img alt="Written in Go" src="https://img.shields.io/badge/Go-single%20binary-00add8?logo=go&logoColor=white">
</p>

---

**psps is an orchestrator for Claude Code and Codex.** Run as many agents as
your work needs, side by side, from one sidebar. Let them mail each other
and set their own schedules. Hand a goal and a scoring script to a lead
agent, and it hires a team, runs it round after round, and keeps whatever
scores best. You steer from a TUI, a web app or your phone. Every agent runs
in a fenced VM on your Mac, so you can leave them running unattended.

> [!TIP]
> If you've ever had six terminal tabs of `claude` open and caught yourself
> copy-pasting between them, psps is for you.

## You've become the scheduler

One coding agent is a great pair programmer. Five of them make you a
full-time dispatcher.

| Today, without psps | 😩 |
|---|---|
| **One tab per agent.** Which one finished? Which one is waiting on you? | You alt-tab to find out |
| **Agents can't talk to each other.** The refactor agent changes an interface, and the test agent never hears about it | You relay the message by hand |
| **Nothing happens while you're away.** No "check CI every morning", no "keep going until the benchmark passes" | The agents sit idle when you aren't there |
| **Claude or Codex?** Each CLI has its own UI, its own commands, its own login | You pick one and stick with it |
| **Unattended means risky.** Skipping permissions lets the agent do anything you can do | So you approve each step, and you're the bottleneck again |

**psps takes over the dispatching, so you can get back to the work.**

## Get going in a minute

```sh
brew trust hongzio/tap && brew tap hongzio/tap
brew install psps                    # brings its libkrun with it: nothing else to install

psps iso create dev                  # a fenced Linux VM for your agents
psps iso login dev claude            # and codex; also from the web, even on a phone
psps agent new --iso dev --kind claude "write a tiny HTTP server in Go, with tests"
psps agent new --iso dev --kind codex  "review what the other agent writes"
psps web                             # one sidebar for both
```

No sudo, no Docker: psps runs the VM itself and builds its image on the
first `iso create`. If you'd rather use Apple's `container`, install it
(`brew install container && container system start`) and the network fence
helper (`sudo psps pf install`, once), then create with `--runtime container`.
An isolation made that way can move to krun later with
`psps iso migrate dev`, keeping its sessions and workspaces.

## One sidebar for every agent

Claude Code and Codex agents sit in one list, grouped into teams, each with
a status dot. A grey dot means an idle agent wants a look. Tap it to park
the agent until its next turn.

<table>
<tr>
<td width="33%" valign="top">

### ⌨️ TUI
`psps tui`

Agents on the left, the conversation in the middle, settings behind
`ctrl+o`. `ctrl+a` answers an approval, `ctrl+t` shows what runs in the
background. Every key can be rebound.

</td>
<td width="33%" valign="top">

### 🌐 Web
`psps web`

`/` commands, an `@` file picker and Codex `$skills` as you type. `j`/`k`
move a cursor between agents and Enter opens one; vim keys scroll the conversation.

</td>
<td width="33%" valign="top">

### 📱 Phone
`tailscale serve`

`psps web` prints the exact command. Approve a deploy from the train.
Answer Claude's question from the couch.

</td>
</tr>
</table>

You run the same agent lifecycle whichever CLI is underneath:

| | What it does |
|---|---|
| `/model` `/effort` `/approvals` | Changed per agent at any time. The change outlasts the process |
| `/stop` | Ends the turn now |
| `/new` | A fresh session that keeps the agent's ID, crons and waiting mail. The old one is archived |
| **Restore** | Goes back to an archived session, picking up where it left off |
| **Fork** | A new agent that starts from a copy of this one's conversation |
| `/btw <question>` | A subagent forked from this conversation answers on the side, with its tools, in the web drawer's Subagents. Deleted, not archived, unless moved out to the list |
| **Send when idle** | On the web, queue your next message. It goes when the current turn ends |

The web's drawer on the right (`]`) keeps what you'll want again:

- 🔖 **Bookmarks.** Keep any message, yours, a mail or a reply, with a note.
  Search them, filter them, and jump back to the spot in its conversation.
- 📂 **Files.** Browse the agent's workspace as the agent sees it, read-only.
  Markdown is drawn, HTML opens in a sandbox, images show, and a path an
  agent names in its reply is a link to the file.
- 🧵 **Subagents.** Every agent's `/btw` asides, the open agent's first.
  Move one out with ↖ to make it an agent of its own.
- 🖥️ **Tasks.** The shells and subagents the agent runs in the background,
  and what they print, followed as they run. A shell that sends its output
  to a log file shows that file.

Settings (the gear by the sidebar) has **Autocompact**, which sends
`/compact` to an agent that has sat idle for N minutes, and **Admin mode**:
one agent on the Mac itself, as you, with no fence, marked `HOST` above the
rest.

## Teams that run themselves

This is the main event. **Give a lead a goal, a budget and a scoring
script, then walk away.**

```sh
psps iso expose dev team
psps team lead lab tara --budget 5M \
     --eval-iso evaluator --eval 'sh /home/agent/evaluator/run.sh' --patience 3
psps agent send tara '/psps-team Build what SPEC.md describes.'
```

```mermaid
flowchart LR
  YOU(["you: goal, budget, eval"]) --> LEAD
  LEAD["🟣 lead<br/>plans the team"] -->|"hires"| A1["claude: api"]
  LEAD -->|"hires"| A2["codex: tests"]
  LEAD -->|"hires"| A3["claude: docs"]
  A1 & A2 & A3 -->|"turn ends: last answer"| LEAD
  LEAD -->|"round over"| EVAL["eval in an<br/>evaluator isolation"]
  EVAL -->|"SCORE only"| LEAD
  EVAL -.->|"best · target · patience · budget"| STOP(["psps stops the run"])
```

The lead **designs the team, not the code.** It picks the roles the work
needs, starts Claude and Codex agents for them, and hears from each one as
its turn ends. Once the round is over, psps scores it, and the lead uses
the score to design the next team. The way of working follows EAT (Evolving
Agent Teams, [arXiv 2610.36848](https://arxiv.org/abs/2610.36848)).

psps keeps the run within your terms:

- 🎯 **Scored where the agents can't reach.** Each round, psps copies the
  work into a separate evaluator isolation and runs your eval there, as a user
  that can't change the evaluator. The lead hears only the score.
- 💸 **Within a budget.** The run stops when the token budget is spent. On a
  subscription, `--plan-ceiling` stops the lead from starting agents once a
  plan window is nearly used up.
- 🛑 **It knows when to quit.** The run stops at `--target`, or after
  `--patience` evals in a row with no new best score.
- 🚦 **It stays within limits.** At most `--max-live` of the lead's agents
  run at once, and a turn that runs past `--turn-minutes` is stopped and
  asked for a report.
- ✋ **A second opinion before each score.** With `--approver vera`, another
  agent looks over each round before its eval and approves or rejects it,
  with a note for the lead. Use `--approve-mode notify` to only keep it
  informed.
- 🗜️ **A lead that stays fresh.** `--compact-first` compacts the lead before
  it hears a round's score.
- 👀 **You can watch it.** `psps team show lab`, the team's dialog on the
  web or its page in the TUI show the spend, every score and the lead's
  agents. **Run eval now**, **Resume** and **Reset best** are one click away.

## Agents that talk, schedule and delegate

Turn on each service per isolation. Each one installs a skill, so the agents
know how to use it.

<table>
<tr>
<td width="50%" valign="top">

### ✉️ Mail
```sh
psps iso expose dev mail
```
Every agent has an inbox. A message from a peer waits until the agent is
idle, then arrives as a turn of its own, marked as coming from another
agent and not from you. Isolations exchange mail only where you open a way
(`--to`). Rate limits wind down two agents that would otherwise keep
replying to each other.

</td>
<td width="50%" valign="top">

### ◷ Cron
```sh
psps agent cron ci-bot --add "*/30 9-18 * * 1-5" \
  "check CI; fix what is red"
```
Schedule your own messages, or let agents schedule their own with
`psps iso expose dev cron`. Supports `@every 2h`, `--once`, and `--wait` to
hold a run until the agent is idle. Runs missed while the Mac slept come
due once, not all at once.

</td>
</tr>
<tr>
<td colspan="2" valign="top">

### ❓ Ask: agents leave you what only you can decide
```sh
psps iso expose dev ask
psps ask reply 42 --pick 1
```
An agent posts a question, a go-ahead to give, or a thing to do by hand,
and goes on without waiting. The web counts open asks in the sidebar and
answers them in the drawer's Ask tab; your answer reaches the agent the next
time it is idle. Reply without closing one (`psps ask say 42 ...`) and the
agent adds to the same ask.

</td>
</tr>
<tr>
<td colspan="2" valign="top">

### 🎛️ Control: hand an agent part of the psps command
```sh
psps env add control ops --allow agent.ls,agent.log,agent.new,agent.send --max-live 3
psps iso expose dev control ops
```
Tick the actions an agent may take: list, create, message, fork or archive
agents, set crons, run evals. Anything an agent makes or sends is marked as
coming from it, and you can cut an agent it made loose from it in the
agent's Edit dialog. Credentials, approvals, making or removing isolations,
and the fence are never on the list.

</td>
</tr>
<tr>
<td colspan="2" valign="top">

### 🏭 Jobs: a command of yours, run on an agent's work
```sh
psps env add job sim --isolation sim --command '/home/agent/sim/run' \
  --about 'Replays the strategy on market tapes. Result: {"pnl":…}'
psps iso expose dev job sim
```
A runner is your command in an isolation of its own: a simulation, a
benchmark, a clean-room build. An agent asks for a job, psps copies its
directory over, runs the command within your limits on time, memory and
size, and hands back only what the command leaves. The agent never sees the
command, or what the runner's isolation can reach. A team's eval can run as
a job too (`--eval-job`).

</td>
</tr>
<tr>
<td colspan="2" valign="top">

### 🗂️ Kanban: boards your agents keep
```sh
psps env add kanban psps --slug PSPS --color violet
psps env add kanban infra --slug INFRA --color orange
psps iso expose dev kanban psps,infra
```
A board is an env, with a color of its own and a slug its cards are known
by (PSPS-12). An isolation is given one board or
several, and its agents make cards, move them through To Do, In Progress and
Done, take them and comment on them. Where an isolation sees several boards,
the web tells their cards apart by color. Every change, yours or an agent's,
is a line in the history, and nothing removes it: a deleted card or comment
keeps its lines. Kanban in the sidebar opens the boards.

</td>
</tr>
</table>

## Never lose a run

- **The daemon can crash.** The agents keep running under `psps-shim` inside
  the VM, which keeps a durable, sequenced log of everything they read and
  write. The daemon replays the log and catches up.
- **The Mac can reboot.** The turn that was running shows `interrupted`, and
  your next message resumes the same session.
- **psps can upgrade.** After `brew upgrade psps`, the next psps command
  moves the daemon onto the new version, and the agents carry on.
- **The Mac can be replaced.** `psps backup FILE` saves the store, config,
  credentials and skills in one file, and `psps restore FILE` puts them back.

## Safe enough to leave running

Orchestration only pays off if you can walk away. So every agent runs with
no one approving each step, inside a box that holds even if it misbehaves:

| | |
|---|---|
| 📦 **A VM per isolation** | Each isolation gets its own lightweight Linux VM: from libkrun, run by psps itself (the default, which gives the memory and disk a VM frees back to the Mac), or from Apple's `container` (install it yourself). It doesn't see your files unless you share a folder, read-only by default |
| 🧱 **A measured fence** | Each isolation reaches the internet but not the Mac or the LAN, over IPv4 and IPv6: a krun VM's own network drops the rest, and for a `container` VM pf does, through a small root helper. **The daemon tests the fence from inside** against every address your Mac has, and agents take no turns until the test passes |
| 🔑 **Credentials it can use but never read** | git, AWS, Postgres, Slack, Notion, Linear, 한국투자증권 (KIS) and more go through proxies on the Mac. Each proxy adds your credential and checks the request against an allowlist, so the agent never sees the token. On disk the credentials are encrypted |
| 🙋 **Approvals if you want them** | `never` · `auto` (a reviewer model checks each action) · `ask` · `default`, set per agent at any time |

```sh
psps env add git work --allow-repo acme/api     # only this repo
psps iso expose dev git work                    # dev's agents push with your token, never holding it
psps iso verify dev                             # check every guarantee, from inside, now
```

[How the fence and the proxies work →](docs/REFERENCE.md#network-fence)

## A day with psps

> **08:55.** A cron you set last week wakes `ci-bot`: *"check CI; fix what
> is red."* By 09:10 there's a green build and a PR.
>
> **11:30.** On the train, your phone shows Claude waiting on a question with
> three options. You tap one.
>
> **14:00.** A Codex agent takes the refactor and a Claude agent takes the
> tests. They mail each other about the interface. You don't relay a word.
>
> **18:00.** You hand `tara` a spec, a 5M-token budget and an evaluator. You
> close the laptop.
>
> **08:00 the next day.** `psps team show lab` lists six rounds, the best
> score after round 4, and how many tokens it spent. Nothing on your Mac was
> touched.

## How it compares

| | Tabs of CLIs | In-CLI subagents | Cloud agents | **psps** |
|---|:-:|:-:|:-:|:-:|
| Many agents, one place to watch and steer | ❌ | ⚠️ *(within one session)* | ✅ | ✅ |
| Claude Code **and** Codex together | ❌ | ❌ | ❌ | ✅ |
| Agents message each other | ❌ | ❌ | ❌ | ✅ |
| Agents on a schedule | ❌ | ❌ | ⚠️ | ✅ |
| A lead that runs rounds toward a score, within a budget | ❌ | ❌ | ❌ | ✅ |
| Runs unattended without risking your machine | ❌ | ❌ | ✅ | ✅ |
| Your machine, your files, your subscription | ✅ | ✅ | ❌ | ✅ |
| Steer from your phone | ❌ | ❌ | ✅ | ✅ |

## Questions you're probably asking

<details>
<summary><b>Do I have to use teams?</b></summary>

No. Most people start with a few agents side by side, plus a cron or two.
Teams are for when you can say what "better" means in a script that prints
`SCORE: <number>`. `psps team help` walks you through a first team.
</details>

<details>
<summary><b>How does a lead not burn through my subscription?</b></summary>

Set `--budget` (in tokens, not counting prompt-cache reads) and
`--plan-ceiling`, which defaults to 90% of a plan window. psps refuses to
run a lead without a budget on a pay-per-use API key.
</details>

<details>
<summary><b>Can I use my Claude subscription?</b></summary>

Yes. Run `claude setup-token` once (the token is valid for a year) and
`psps account add`. Any number of isolations can share it. Codex logs in
once per isolation, because a ChatGPT login can't be shared. You can finish
that login from any browser, including your phone's.
</details>

<details>
<summary><b>What stops two agents from mailing each other forever?</b></summary>

The skill tells them not to answer what needs no answer. An isolation sends
at most 20 mails a minute, and an inbox holds 50.
`psps agent inbox <id> --clear` ends a loop on the spot.
</details>

<details>
<summary><b>Can I see a dev server an agent runs?</b></summary>

`psps env add port web --port 5173` gives you `http://web.localhost:5173` on
your Mac, on the Mac's loopback only. Connections only ever start on the
Mac.
</details>

<details>
<summary><b>Can I give agents my own skills?</b></summary>

`psps env add skill pdf --path ~/skills/pdf` checks the skill the way both
CLIs read it, refuses a broken one rather than dropping it silently, and
installs it for Claude Code and Codex alike. `--github anthropics/skills`
fetches one from a GitHub repository instead (a private one with
`--git-env NAME`, a git env whose token opens it).
</details>

## The fine print

- **Apple silicon Macs only.** psps runs its VMs on the Hypervisor framework,
  through libkrun or Apple's `container`.
- **A `container` VM keeps the memory it has touched.** Its guest frees
  pages, but the Mac never gets them back until the VM stops: give
  container isolations less than the Mac has in all. A krun VM gives back
  what its guest frees, memory and disk alike. `psps iso migrate NAME`
  moves a container isolation to krun with its volumes.
- **A Mac out of disk breaks every isolation's disks at once.** Their disks
  are sparse files, so the Mac holds only what is written, but it can run
  out: then each VM's writes fail with I/O errors. Cap what an isolation
  writes (its home, `/tmp` and `/var/tmp`) with `psps iso set NAME --disk
  100G` (krun): it sets nothing aside, and at the limit only that
  isolation's writes fail, as on a full disk.
- **The CLI's own login lives in the VM.** Service credentials stay on the
  Mac, but Claude's account token or Codex's login is in the isolation,
  where the CLI needs it.
- **Admin mode has no fence.** Its agent runs on the Mac as you, so its
  approvals start at `default` and it asks before what your CLI settings say
  to ask about. Every other agent stays in a VM.
- **Agents in one isolation share a user.** Isolations are the trust
  boundary. A team's agents work in the lead's isolation.
- **A writable shared folder is a real hole.** Shares are read-only by
  default, and psps refuses `~/.ssh`, `~/.aws`, `~/Library` and the like.
- **The CLI versions are pinned.** psps parses what Claude Code and Codex
  print, so a new CLI version is checked before an image ships with it
  ([how](docs/REFERENCE.md#claude-code-and-codex-in-the-image)).

## Learn more

- 📖 **[The reference](docs/REFERENCE.md)**: every command, flag and guarantee, in depth
- ⚖️ [What each agent CLI supports](docs/CLI-SUPPORT.md): Claude Code, Codex, side by side
- 🤝 [Teams](docs/REFERENCE.md#teams) · [Mail](docs/REFERENCE.md#mail) · [Cron](docs/REFERENCE.md#cron) · [Todo](docs/REFERENCE.md#todo) · [Control](docs/REFERENCE.md#control) · [Jobs](docs/REFERENCE.md#jobs)
- 🌐 [Bookmarks](docs/REFERENCE.md#bookmarks) · [Files](docs/REFERENCE.md#files) · [Autocompact](docs/REFERENCE.md#autocompact) · [Admin mode](docs/REFERENCE.md#admin-mode)
- 🔒 [Runtimes: krun and container](docs/REFERENCE.md#runtimes-krun-and-container) · [Network fence](docs/REFERENCE.md#network-fence) · [Credential proxies](docs/REFERENCE.md#credential-proxies) · [Verify](docs/REFERENCE.md#verify)
- 🛠️ [Build from source](docs/REFERENCE.md#build): `mise install && mise run build`

<p align="center"><sub>Stop dispatching agents. Start leading a team.</sub></p>
