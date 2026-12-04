# What each agent CLI supports

psps runs coding agents through their own command-line programs, the agent
CLIs: an agent's kind (`psps agent new --kind`) says which. Most of what
psps does works the same whatever the CLI, because it does not depend on
it: teams, mail, cron, jobs, asks, the kanban, bookmarks, the file viewer,
isolations and credential proxies. This page lists what depends on the
CLI: the tables at a glance, then what is particular to each one.

A CLI psps adds gets a column in every table and a section of its own.

✅ supported · 🟡 partly, or in another way (see its section) · ❌ not supported · – not applicable

## At a glance

### Conversation

| Feature | Claude Code | Codex |
|---|---|---|
| Start and resume a session | ✅ | ✅ |
| Messages sent while a turn runs | ✅ | ✅ |
| Interrupt (`/stop`, `ctrl+x`) | ✅ | ✅ |
| Rewind (edit a message and send it again) | 🟡 | 🟡 |
| Fork, and `/btw` subagents | ✅ | ✅ |
| The CLI's slash commands and skills in the input | ✅ | 🟡 |
| `/compact`, and Autocompact | ✅ | ✅ |

### Approvals

| Feature | Claude Code | Codex |
|---|---|---|
| Modes: never, auto, ask, default | ✅ | ✅ |
| Accept, decline, cancel | ✅ | ✅ |
| What asks for approval | any tool call | commands, file changes |
| Questions the agent asks you | ✅ | ❌ |
| Change the mode while the agent runs | 🟡 | ✅ |

### Model and options

| Feature | Claude Code | Codex |
|---|---|---|
| Choose the model | ✅ | ✅ |
| Effort levels | low to max | low to xhigh |
| A new model or effort takes effect | when idle, by a restart | from the next turn |
| Models offered in the New agent form | ✅ | ✅ |

### Usage

| Feature | Claude Code | Codex |
|---|---|---|
| Tokens spent | ✅ | ✅ |
| Context and cache use | ✅ | ✅ |
| Cost in dollars | ✅ | ❌ |
| Plan limits (5-hour and 7-day windows) | ✅ | ✅ |

### Background tasks

| Feature | Claude Code | Codex |
|---|---|---|
| Shells and subagents run in the background | ✅ | ❌ |
| Tasks tab and `ctrl+t`: a task's output | ✅ | ❌ |
| Reload, restart and Autocompact wait for them | ✅ | – |

### Logins and accounts

| Feature | Claude Code | Codex |
|---|---|---|
| Log in inside an isolation | ✅ | ✅ |
| Say that the CLI is not logged in | 🟡 | ✅ |
| Shared accounts (`psps account`) | ✅ | ❌ |
| Admin mode (an agent on the Mac) | ✅ | 🟡 |

### Folders and tools

| Feature | Claude Code | Codex |
|---|---|---|
| Shared folders the agent may write to | ✅ | 🟡 |
| Credential proxies as MCP servers | ✅ | ✅ |
| Your skills | ✅ | ✅ |
| Team lead | ✅ | ✅ |

## Claude Code

- **Messages sent while a turn runs** go to Claude at once, and Claude
  queues them itself.
- **Rewind** cannot go back to a message from before a later `/compact`, nor
  to one sent while a turn ran: Claude decided where that one landed.
- **Slash commands and skills**: Claude's own, as it lists them, besides
  psps's.
- **Approvals**: auto is Claude's own classifier. Any tool call can ask.
- **Questions** (AskUserQuestion) are answered in the web and the TUI.
- **Changing the approval mode** between ask and auto takes effect at once;
  any other change to the mode, the model or the effort restarts Claude
  when it is idle with nothing in the background, resuming its
  conversation.
- **Not logged in** shows when a turn fails for it, with how to log in.
- **Shared accounts**: a Claude token (`claude setup-token`) or an
  Anthropic API key, defined once for any number of isolations.
- **Shared folders** are given to Claude with `--add-dir`.

## Codex

- **Messages sent while a turn runs** wait in psps and go one by one, each
  after the turn before it ends.
- **A thread that cannot be resumed** starts a new one, and psps says the
  earlier context is lost.
- **Rewind** cannot go back to a message that never started a turn.
- **Slash commands and skills**: `/compact` and Codex's `$skill` names,
  besides psps's. Any other slash command reaches the model as text.
- **Approvals**: auto is a sandbox that can write to the workspace, with
  Codex's auto-review, whose verdicts show as notices. Only commands and
  file changes ask; psps declines any other kind of request, with a
  notice. Codex has no questions for you to answer.
- **The mode, model and effort** go with each turn, so a change takes
  effect from the next one, with no restart.
- **Cost**: Codex reports tokens and plan limits, but no cost.
- **Background tasks**: psps shows none for Codex.
- **Not logged in** shows before a turn starts; after you log in, the next
  message starts it again.
- **Shared accounts**: none. A ChatGPT login cannot be shared: log Codex in
  inside each isolation. In Admin mode, Codex uses the Mac's own login.
- **Shared folders** are given to Codex only in auto, where its sandbox
  needs them. never and ask have no sandbox; default follows Codex's own
  config.
