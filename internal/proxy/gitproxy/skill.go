package gitproxy

import (
	"fmt"
	"strings"

	"github.com/hongzio/psps/internal/proxy"
)

// The skill is the only thing the agent reads before deciding what it may
// do, so it says why a 403 happens and that it is a decision, not a fault to
// route around.

const skillTemplate = `---
name: psps-git
description: How git and GitHub work inside this psps isolation. Use when a git
  clone, fetch or push fails with 403, when deciding whether a repository is
  reachable, or when GitHub API work is needed instead of git.
---

# git in this isolation

No GitHub token is stored in this isolation, but that does not mean you lack
access: a proxy outside it holds the credential and adds it on the way out.
Git reaches it because url.insteadOf rewrites https://github.com/... to the
proxy, so use normal GitHub URLs; the rewrite is automatic. What you may do is
what the list below grants — judge your access by it, not by the missing token,
and when unsure, try the call and read the refusal.

Credentialed from here (public repositories are read-only regardless):

%[2]s

**Public repositories clone normally.** The proxy forwards them with no
credential attached, exactly as an anonymous clone would, so no allowlist entry
is needed to fetch a dependency, an editor plugin or anyone's open source. They
are read-only that way, because pushing needs a credential.%[1]s

The allowlist governs the credential, so what it decides is which *private*
repositories open, and which repositories accept a push.

## When a clone or push is refused

The proxy answers with the reason, and git prints it after ` + "`remote:`" + `.

- ` + "`is not in any exposed git environment, and it is not public`" + ` — a private
  repository this isolation may not reach. You cannot add one; ask the operator
  to run ` + "`psps env edit git <env> --allow-repo owner/repo`" + `.
- ` + "`is public ... but pushing needs one`" + ` — you may read this repository but not
  write to it. Same request to the operator if writing is genuinely needed.
- an error naming a read-only environment — push is disabled for the env that
  repository belongs to. Commit locally and report that push was refused; do
  not try to work around it.
- a refusal of a push that changes files under .github/workflows/ comes from
  GitHub, not the proxy: the credential lacks the workflow scope, which only
  governs editing workflow files. Running a workflow is a separate grant, the
  API's ` + "`actions`" + ` write family. Report the refused push to the operator.

## Do not try to route around it

Rewriting the remote to a direct github.com URL, or using a different host
spelling, gains nothing on a private repository: there is no credential in this
isolation for git to send, so it only turns a clear error into a confusing one.
On a public one it is merely redundant — the proxy was already fetching it
anonymously.

%[3]s`

const apiSection = `## GitHub API work (pull requests, reviews, comments, releases)

As with git, no token is stored here: GITHUB_API_URL points at a proxy that
adds the credential on the way out, scoped to the same repositories as git
plus each environment's write families (the "api writes" in the list above —
` + "`actions`" + ` there means you can dispatch workflows, deploys included). ` + "`gh`" + ` cannot use this proxy (it
insists on TLS to a custom API host); plain curl works with no setup and needs
no Authorization header:

    # after pushing a branch, open the PR:
    curl -sS -X POST "$GITHUB_API_URL/repos/owner/repo/pulls" \
      -d '{"title": "...", "head": "branch", "base": "main", "body": "..."}'

    curl -sS "$GITHUB_API_URL/repos/owner/repo/pulls?state=open"
    curl -sS -X POST "$GITHUB_API_URL/repos/owner/repo/issues/7/comments" \
      -d '{"body": "..."}'

    # the actions family: dispatch, re-run or cancel a workflow
    curl -sS -X POST "$GITHUB_API_URL/repos/owner/repo/actions/workflows/deploy.yml/dispatches" \
      -d '{"ref": "main", "inputs": {}}'

    # the releases family: make a release (its tag too), then attach a file.
    # Upload through this proxy, not the upload_url GitHub answers with: that
    # host has no credential from here.
    curl -sS -X POST "$GITHUB_API_URL/repos/owner/repo/releases" \
      -d '{"tag_name": "v1.2.0", "target_commitish": "<sha>", "name": "...", "body": "..."}'
    curl -sS -X POST "$GITHUB_API_URL/repos/owner/repo/releases/<id>/assets?name=model.tar.gz" \
      -H "Content-Type: application/gzip" --data-binary @model.tar.gz
    # download an asset: follow the redirect to GitHub's storage
    curl -sSL -H "Accept: application/octet-stream" \
      "$GITHUB_API_URL/repos/owner/repo/releases/assets/<asset-id>" -o model.tar.gz

Reads (GET) are open for every repository an exposed environment lists, and
the proxy itself answers which those are, from the allowlist rather than
GitHub: name, full_name, owner.login, permissions.push and the env each is in.
Told only a repository's name, look its owner up here instead of guessing one:

    curl -sS "$GITHUB_API_URL/user/repos"                # every listed repository
    curl -sS "$GITHUB_API_URL/orgs/owner/repos"          # one owner's

Writes are matched verb by verb against the env's families (each line above
says which); a refusal names the family and the operator command that would
open it — a decision, not a fault to retry around. Only
/repos/{owner}/{repo}/..., those listings, /user and /rate_limit exist here;
/graphql does not. For a *public* repository outside the allowlist, query
https://api.github.com directly — anonymous reads work over the isolation's
own egress.
`

const apiOffSection = `## GitHub API work

The API side of this proxy is off for this isolation. Pushing still works where
the environments above allow it; opening the pull request is the operator's
step. Report the pushed branch rather than looking for another route to the
API.
`

func skillBody(v proxy.View, envs map[string]Env, s Settings) string {
	// Name repositories only while the list is short: fifty names would sit
	// in every session's context to say what one failed clone says better,
	// and the API side lists them on request.
	var lines []string
	for _, name := range v.Exposure.Envs {
		env, ok := envs[name]
		if !ok {
			continue
		}
		var summary string
		switch {
		case len(env.Repos) == 0:
			summary = "(no repositories)"
		case len(env.Repos) <= 10:
			summary = strings.Join(env.Repos, ", ")
		case s.API:
			summary = fmt.Sprintf("%d repositories; `GET $GITHUB_API_URL/user/repos` lists them", len(env.Repos))
		default:
			summary = fmt.Sprintf("%d repositories; try the clone and read the refusal if there is one", len(env.Repos))
		}
		mode := "read-write"
		if env.ReadOnly {
			mode = "read-only"
		}
		// With the API side off, a families list here would promise writes
		// the section below takes back.
		apiNote := ""
		if s.API {
			writes := "none"
			if w := WritesFor(env); len(w) > 0 && !env.ReadOnly {
				writes = strings.Join(w, ", ")
			}
			apiNote = "; api writes: " + writes
		}
		lines = append(lines, fmt.Sprintf("- `%s` (%s%s) — %s", name, mode, apiNote, summary))
	}
	envList := strings.Join(lines, "\n")
	if envList == "" {
		envList = "(none — public repositories still clone, but every private one is refused until the operator exposes an env listing it)"
	}
	publicNote := ""
	if !s.PublicReads {
		publicNote = "\n\n**Except here:** this isolation also refuses public repositories through the proxy, so only the repositories listed below clone."
	}
	section := apiOffSection
	if s.API {
		section = apiSection
	}
	return fmt.Sprintf(skillTemplate, publicNote, envList, section)
}
