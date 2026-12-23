# DEVELOP.md — developer guide

How the daemon is built and how to extend it. User-facing behaviour lives in
[README.md](README.md) / [README.zh-CN.md](README.zh-CN.md); installation and
operations live in [DEPLOY.md](DEPLOY.md).

> **This file is part of the code.** When a change alters a stage, a phase, a
> queue, a prompt, a check, a label or a config key, update the matching section
> here in the same commit. §19 has the mapping.

---

## 1. Build, test, run

```bash
go build -o bin/issuekiller ./cmd/issuekiller
go vet ./...
go test ./...
gofmt -l .            # must print nothing
GOOS=windows GOARCH=amd64 go build ./cmd/issuekiller   # platform layer still compiles
pre-commit install    # optional: gofmt, vet, test, build, 1 MB file guard
```

The dashboard is a SvelteKit SPA in `frontend/`; `go build` embeds
`cmd/issuekiller/web/dist`. Build it once before building a release binary
(and always after changing `frontend/`), otherwise the binary serves a "build
the frontend" page:

```bash
npm --prefix frontend ci
npm --prefix frontend run check
npm --prefix frontend run build   # writes cmd/issuekiller/web/dist
go build -o bin/issuekiller ./cmd/issuekiller
```

The desktop shell is a separate module so the daemon keeps its single
dependency (`fsnotify`):

```bash
cd desktop && go build .        # Wails 3 window; needs the wails v3 module
cd desktop && go test .         # directory migration, env fallback
desktop/build/package.sh v1.2.3 # macOS .app + .dmg / Linux tarball; .ps1 on Windows
```

Go 1.27 (see `go.mod`). The only direct dependency is `github.com/fsnotify/fsnotify`;
everything else is the standard library, including Git invocation (`os/exec`),
Markdown, image composition and the HTTP API client.

Run it while developing:

```bash
./bin/issuekiller -f        # foreground, Ctrl+C to stop
./bin/issuekiller -once     # startup scan + one poll, then exit
./bin/issuekiller -status   # pid, config, log, state paths
./bin/issuekiller -logs     # follow the daemon log
```

End-to-end smoke test against a scratch repository:

```bash
scripts/smoke-test.sh owner/repo
```

It drives a real issue labelled `enhancement` through plan → approve →
implement → merge using the human `gh` account while the daemon uses the bot
token from the dashboard login (or `GH_AGENT_TOKEN` / the legacy `gh-agent`
hosts file). The label makes auto mode post the plan this script waits for; a
`mode: plan` repository would do the same.

## 2. Runtime layout

Everything lives under `~/.issuekiller` (`stateDir()` in `util.go`). The first
start after the rename adopts the old `~/.gh-issue-killer` directory with a
single `os.Rename` (`migrateStateDir`), so the token, `state.json`, clones and
worktrees survive an upgrade; if the move fails the daemon keeps the old
directory instead of starting empty. The desktop shell does the same for
`~/.gh-issue-killer` and `~/.config/gh-issue-killer` (`migrateHomeDirs` in
`desktop/engine.go`).

| path | contents |
| --- | --- |
| `state.json` | the single source of task state (`state.go`), atomically rewritten |
| `daemon.lock` | pid of the running daemon; `-stop`/`-status` read it |
| `token` | built-in GitHub login (`oauth.go`): access token, expiry and refresh token, mode 0600 |
| `logs/daemon.log` | rotating daemon log (10 MB × 5) |
| `repos/<owner>-<repo>/` | managed clone per watched repository |
| `worktrees/<owner>-<repo>/issue-<n>-<id>/` | one implementation worktree per issue |
| `tmp/` | detached plan worktrees and downloaded update archives |
| `runs/<owner>-<repo>/issue-<n>/` | per-run artifacts: `plan-*.log`, `implement-*.log`, `revise-*.log`, `ci-fix-*.log`, `checks.json`, `checks/`, `result.json`, `screenshots/` |
| `logs/desktop-engine.log` | stdout/stderr of the engine started by the desktop shell (created by `desktop/`) |

Only the daemon writes `state.json`; the web UI and CLIs read it. Treat
`Store` as the single writer (see §13).

## 3. Startup sequence (`main.go`)

1. Flags; `migrateStateDir` adopts `~/.gh-issue-killer` when the new directory
   does not exist yet; a bare run daemonizes itself (`startBackground` child
   mode) with `ISSUEKILLER_DAEMON_CHILD=1` (`GHIK_DAEMON_CHILD` is still
   accepted).
   `-embedded` is the desktop shell's engine: foreground, no detach, no
   process-group tricks on Windows, and an exit code 75 (`exitRestart`) when a
   config save or an update asks for a restart. `-web-port` overrides
   `config.webPort` for that run.
2. `ensureDirs`, logger, `loadConfig`, `parseProxy`. The startup log, the proxy
   prompts and the `parseProxy` error messages redact proxy passwords before
   displaying the URL; when the userinfo did not parse (a missing `//`) the URL
   prints as `invalid-proxy (redacted)`, and the error keeps the `net/url` cause
   (e.g. `invalid port`) without the raw URL.
3. `acquireLock` on `daemon.lock` — one daemon per machine, desktop engine
   included.
4. `NewGH`: resolves the credential in `GH_AGENT_TOKEN` → `~/.issuekiller/token`
   → the old `gh-agent` `hosts.yml` (read-only compatibility), refreshes it when
   it is close to expiry, and verifies the identity (never the human account).
5. For each repo: `GetRepo`, `resolveRepo` (managed clone under `repos/`) with a
   live token factory (`GH.currentToken`) and the refresh hook, then
   `EnsureLabels`. No child environment is built at startup: `AppContext.Env()`
   rebuilds it (proxy + live `GH_TOKEN`/`GITHUB_TOKEN`) on every use.
6. `LoadStore`, `NewRouter` (queues + worker goroutines), optional web server.
7. `router.StartupScan`: resumes interrupted work, applies pending closes,
   and picks up issues that already mention the agent.
8. `watchConfig` (fsnotify + debounce + 30 s safety poll) and, when
   `selfUpdate` is on, `watchSelfUpdates` (release polling).
9. Smee webhook per repo (`ensureSmeeHook`) plus one poller goroutine per
   repository. Each repo has its own 30 s ticker, so a slow or stalled API call
   in one repository does not delay the others. The SSE stream is recycled every
   `smeeRecycle` (30 min) because an idle connection can die silently and then
   every webhook is missed while the poller carries the load. The startup
   credential check is retried (`NewGHWithRetry`, 5 attempts, doubling from
   `ghStartupBackoff`) while the failure is a network one: a proxy that is not
   up yet used to make the process exit and stop every poller.
10. `startReleaseChecker`: one more goroutine per repo with `release.enabled`,
    checking at startup and hourly (the config interval throttles the API calls).
11. `SIGINT`/`SIGTERM` → wait for `router.Idle()` → shut down → `reexec` for
    config reloads and self-updates (pid is kept, so the lock stays valid).

**Setup mode.** `-embedded` with a missing or invalid config, or without a
GitHub token, does not exit and does not start a daemon loop: `serveSetup` runs
the dashboard on the requested port with an empty router, `configError` in
`/api/state`, and the settings + login panels. Saving a valid config or
finishing the login exits with 75 so the shell starts the real engine.

**Platform layer.** `process_unix.go` / `process_windows.go` own every
`syscall.Kill`, `Setsid`, `Setpgid`, `exec` and shell invocation:
`processAlive`, `terminateProcess`, `detachSysProcAttr`, `childSysProcAttr`,
`killChildTree`, `shellCommand`, `canExecInPlace` + `execInPlace`. The old
`gh-agent` wrapper is no longer created. Windows uses `OpenProcess`/`GetExitCodeProcess`,
`taskkill /T /F` for process trees, `cmd /C` for checks, and “start a new
process, then exit” instead of `syscall.Exec`.

## 4. Package map

All Go code is `package main` in `cmd/issuekiller`; `prompts` embeds the
Markdown prompts; `web` embeds the SvelteKit build in `web/dist`. `frontend/`
is the SvelteKit/Tailwind/shadcn-svelte source for that build, and `desktop/` is
a separate Go module (Wails 3) so the daemon does not inherit the GUI
dependencies.

| file | responsibility |
| --- | --- |
| `main.go` | flags, startup order, daemonize, lock, shutdown/reexec |
| `process_unix.go`, `process_windows.go` | the platform layer: liveness, terminate/process tree, detach, shell, `exec` |
| `config.go` | config parsing, normalization, per-repo defaults |
| `router.go` | job scheduler core: per-repo queues/workers, dedupe and per-PR locks, snapshot/idle, job keys and resume state, CI/cleanup setters |
| `commands.go` | comment/mention/quote/approval parsing, `HandleTrigger` command routing, unrouted-comment replies and extra notes |
| `dispatch.go` | first-stage choice and issue job dispatch (bug/plan/build, approve/cancel/web actions, fast/heavy merge lane) |
| `reactions.go` | 👍 reaction handling and status/review reaction polling fallback |
| `review_router.go` | review job queueing (manual/requested/auto/apply), PR feedback handlers and review-row cleanup |
| `lifecycle.go` | issue close/reopen handling, startup scan, comment recovery scan and the poll cycle |
| `actions.go` | the issue stages: plan, implement, revise, and their shared helpers |
| `review.go` | PR review flow, self-review rounds, PR modify and PR merge (`doModifyPR`, `doMergePR`) |
| `ci.go` | CI gate and repair, check-run evaluation, conflict resolution |
| `merge.go` | merge paths (fast/heavy), finish/cancel/close and `blockIssue` |
| `retry.go` | network-failure classification, the resume-after-outage backoff and which stage may be retried; blocked-CI/merge-prompt/notice retries and interrupted-merge resume |
| `security.go` | deterministic diff scan for malicious PRs: risk levels, pattern/path rules, merging the agent's `security` verdict, refusal comments |
| `checks.go` | `checks.json` detection/loading/execution, the summary line and check-run green helpers |
| `gh.go` | GitHub REST client: issues, comments, PRs, labels, reviews, check runs, workflow runs/jobs, hooks, tags, commits, releases, asset uploads; token resolution and the 401 refresh retry |
| `oauth.go` | built-in GitHub Device Flow, token file (`~/.issuekiller/token`, 0600), expiry/refresh, legacy `hosts.yml` reader |
| `git.go` | managed clone, worktrees, commit/push, diff/stat, env |
| `runner.go` | coding-agent registry (`opencode`, `claude`, `codex`) and process/JSON output handling |
| `state.go` | `Store`, `IssueState`, `RepoState`, atomic persistence |
| `watcher.go`, `watch.go` | config reload (fsnotify + digest polling) |
| `release.go` | opt-in periodic releases: version tag parsing, commit classification, bumping and publishing |
| `selfupdate.go` | release asset selection, checksum verification, binary replacement, 30 min polling |
| `logs.go` | rotating log file, `-logs` follower |
| `shots.go` | screenshot collection, before/after upload, markdown rendering |
| `proxy.go` | SOCKS5/HTTP proxies for HTTP clients, git and child processes |
| `wizard.go` | `-init` interactive setup |
| `web.go`, `web/dist` | loopback dashboard; embeds the SvelteKit build and serves it with an SPA fallback: `/api/state`, `/api/issue`, `/api/logs`, `/api/action`, `/api/open-url`, `/api/auth*` |
| `webauth.go` | dashboard login endpoints: Device Flow start/poll and pasted-token fallback |
| `openurl.go` | opens an external http(s) link in the platform browser (`open`/`xdg-open`/`rundll32`) |
| `webconfig.go` | settings API: `/api/config`, `/api/detect`, `/api/restart`, `/api/update` |
| `webprojects.go` | projects API: `/api/projects` lists the watched repos from the config alone (no GitHub calls), including whether `release.enabled` is on, `/api/projects/access` fills in the bot account's role (`admin`/`write`/`triage`/`read`/`none`) and webhook capability, POST adds or removes one repo, keeping the config's array/keyed shape and validating it through `loadConfig` |
| `messages.go` | scaffolding text (headings, hints, footers) in Chinese/English, `app.text`, language detection |
| `util.go` | paths (state-dir adoption, `envValue` for renamed variables), logger, atomic writes, `tailString`, small helpers |
| `prompts/*.md` | stage prompts (embedded via `prompts/embed.go`) |
| `docs/testerhome.md` | Chinese promo article for testerhome.com (not part of the build) |
| `docs/v2ex-share.md` | Chinese V2EX sharing draft plus a manual publishing checklist (not part of the build) |
| `docs/images/dashboard-*.png` | dashboard screenshots referenced by the V2EX draft, captured with sample data (not part of the build) |
| `assets/sponsor.png` | WeChat reward QR code shown at the end of `README.zh-CN.md` (not part of the build) |
| `desktop/` | separate Go module: Wails 3 shell (`main.go`, `engine.go`, `engine_test.go`, `process_*.go`) and `build/` packaging (icon rendered from `frontend/static/logo.svg`, `.app`, DMG) |
| `.agents/skills/modern-web-guidance/`, `skills-lock.json` | vendored GoogleChrome modern-web-guidance skill (SKILL.md + `guides/`) and its pinned commit, Apache-2.0 / CC-BY-4.0; search it before changing dashboard CSS, layout, tables, dialogs or theme handling |
| `frontend/` | SvelteKit SPA for the dashboard: Tailwind v4 + shadcn-svelte tokens, zh/en strings, routes and `$lib` API/i18n/theme/layout modules (`dialog.ts` wraps native dialogs and the light-dismiss fallback, `repos.ts` normalises the watched-repo list, `project-config.ts` reads/writes one project's overrides, `rounds.ts` holds the 1–20 round-count bounds plus the load-time fallback shared by the settings form, `parallel.ts` holds the 1–16 per-project concurrency bounds shared with `implementParallel`, `components/ui/select.svelte` is the dependency-free listbox select); `routes/projects/+page.svelte` is the projects screen (add/remove plus the bot's role per repo) and `components/project-settings-dialog.svelte` edits one project; `npm run build` writes `cmd/issuekiller/web/dist` |

## 5. State model and phases

`IssueState` (`state.go`) is keyed by issue number inside
`Repos[fullName].Issues["<n>"]`. Important fields: `Phase`, `Plan`,
`SessionID` (the current coding-agent session), `SessionIDs` (every session the
task has created; codex opens a new thread per stage, so cleanup deletes the
whole list), `Branch`, `Worktree`, `PRNumber`, `PRURL`,
`PRCommentID` (the 👍 target), `StatusCommentID` (the last “needs you”
comment, also a 👍 target), `MergePromptPending` (a green CI gate whose merge
invitation the API refused; the poll reposts it), `NetworkRetryStage`/
`NetworkRetries`/`NetworkRetryAt` (a plan or first implementation a network
outage interrupted; the poll resumes it with a bounded backoff),
`BlockNoticePending` (the API refused the failure label or comment; the poll
reposts them; a 4xx label or comment error is not retried forever, because a
rejected request never delivers the notice; both sets of retry fields are
cleared when the stage succeeds or parks itself outside the network path),
`Checks`, `Screenshots`, `BlockedReason`,
`ProcessedComments`/`ProcessedFeedback`, `MergedAt`/`CancelledAt`,
`ReviewedSHA` (the PR head an automatic review already covered; a pull
request tracked only for review keeps phase empty — it is not an issue),
`ReviewPhase` (`reviewing`/`reviewed`/`reviewfailed`/`reviewflagged`) and
`SecurityRisk`/`SecurityReasons` (the stricter of the agent's and the
deterministic scan's assessment). `ReviewPhase` is a separate axis: the board
shows it as a review task while `Phase` stays empty, and it never enters the
issue phase machine. `reviewflagged` is a review stopped by the security scan:
the row stays visible (not part of the hide-finished set) and counts as waiting
for the approver. `reviewed` waits too: the posted review asks for a 👍 that
fixes and merges the PR, so the row is one of the board's “needs me” tasks and
is only dropped when the PR is no longer open (`clearReviewRow`, from the poll
listing, the startup scan's closed listing, or its one-off read of a row that
listing did not mention) — a merge done on GitHub, a closed PR or a PR GitHub
removed as spam never leaves a row nobody can settle. Once the 👍 is accepted,
`ReviewCommentID` stays stored until the `#reviewfix` job finishes, and the
dashboard renders the review row as `reviewfixing` (a working phase it derives
from that job key, not a stored `ReviewPhase`) instead of asking for the same
decision again.

| phase | meaning | who sets it |
| --- | --- | --- |
| `new` | mention/assignment seen, nothing started | router |
| `planning` | plan agent running in a detached worktree | `doPlan` |
| `awaiting_approval` | plan comment posted, waiting for lgtm | `doPlan` |
| `implementing` | coding agent running in the issue worktree | `doImplement` / `doRevise` |
| `pr_open` | PR open, waiting for the merge command (CI may be settling/repairing) | `doImplement` / `doRevise` / `settleCIGate` |
| `merging` | merge command accepted, re-checking CI | `doMerge` |
| `blocked` | needs a human: failed checks, exhausted repair budget, missing worktree, unreproducible bug — but a network retry still pending is `blocked` in state while it keeps `agent:working` and resumes on its own | several stages |
| `done` | squash-merged, issue closed, worktree and agent session removed | `doMerge` |
| `cancelled` | issue closed by a human; PR closed, worktree and agent session removed | `HandleClosed` / `doCancel` |

Lifecycle labels (`gh.go`) are two mutually exclusive states:
`agent:awaiting-approval` when the flow waits for the user, `agent:working`
while an agent or a CI settle/merge job runs. `agent:security-risk` is separate: it is added when a
review marks the PR malicious, survives lifecycle changes and is only removed
by a clean re-review or a human. `SetAgentState` is idempotent: it reads the
issue's labels and only deletes the stale lifecycle label and adds the wanted
one, so re-applying the same state never shows up as add → remove → add in the
issue timeline. A failed read falls back to the unconditional update so a stale
label cannot survive a transient error.

## 6. Events, commands, feedback

Sources: smee relay webhook (primary) and a 30 s poller (fallback). Every event
is re-read from the API before acting, and deliveries are de-duplicated. The
re-read is retried (`retryFetch`, 4 attempts, doubling from 1 s) because smee
never replays a webhook: dropping one on a proxy hiccup loses the command for
good. The poller is the second net (see the PR comment scan below).

`resolveCommand` (`commands.go`) accepts an approver mention followed by:

| input | command |
| --- | --- |
| `lgtm`, `continue`, `继续`, 👍 reaction on the plan/PR comment | approve / merge |
| `合并`, `merge`, `ship` | merge (the issue's PR, or a pull request the daemon does not own) |
| `cancel`, `stop`, `停止` | cancel |
| `review`, `review pr`, `cr`, `审查` (the target is a pull request) | review the PR and post a GitHub review |
| `apply`, `apply review`, `应用` (the target is a pull request) | apply the latest bot review's findings without a new review |
| `<approval word> <free text>` (`ok`, `yes`, `go`, …) | approve **and** forward the rest as `ExtraNotes` to the implementation |

Quoted lines are stripped before commands are parsed (`stripQuotedLines`): a
quote-reply that ends in `@agent continue` parses as the command, while a
mention inside a quote alone does not count. For non-command feedback on a
pending plan or open PR, an approver's prose after a bot quote counts as
feedback even without a fresh mention; a quote-only reply stays silent. The
full body is still what the coding agent sees in the issue comments.

Other rules:

- A mention on an issue in phase `new`/empty starts the issue flow; the first
  stage is mode-dependent (see below). `bug`-labelled issues skip the plan and go
  straight to implementation with reproduction instructions (`bugInstructions`).
  A mention on a pull request never plans.
- The repo's `mode` decides the first stage for a non-bug issue: `plan` always
  posts the plan comment, `build` goes straight to implementation, and the
  default `auto` builds by default. In `auto` the coding agent (`triage.md`)
  triages an issue without the `enhancement` label: it keeps the plan when the
  request is too vague to start, and the `enhancement` label forces the plan
  without a triage run. An explicit "plan first" comment also forces the plan,
  and a failed or unreadable triage builds directly. A bug label wins over all of
  that and is reproduced first. The `enhancement` label is read only when the
  first stage starts: adding it to a running task does not move it back to
  planning (the `bug` poll path is the only label change that restarts a stage).
  A build start sets `implementing` before the job is queued, so the poller
  cannot start a second first stage.
- `review` is the only command that targets a PR directly. It works for any PR
  in a watched repo, not only the daemon's own, and runs on the plan queue with
  its own job key (`<repo>#<pr>#review`).
- **Automatic review** (`enqueueAutoReview`) runs that same stage without a
  command. The webhook delivers `pull_request` events (`opened`, `reopened`,
  `synchronize`, `ready_for_review`; `dispatchPullRequest` re-reads the PR from
  the API first), and `PollOnce` is the fallback when the event was lost: it
  lists issues and PRs (`ListIssuesAndPRs`) and, for every updated PR in a repo
  with `autoReview` (default **on**; `autoReview: false` opts out per repo),
  fetches the PR and calls the same entry. Drafts, PRs authored by the bot
  itself and a head SHA equal to the stored `ReviewedSHA` are skipped. The SHA
  is recorded when the review is queued and again when `doReviewPR` succeeds,
  so a failed review of one head is not retried on every poll — a new push
  (new SHA) or a manual `@bot review` is the retry. The bot's own PRs are
  covered by the issue flow's CI gate instead. `issue_comment` events are still
  the primary source for PR comments, but `PollOnce` re-reads them too
  (`scanComments`): a webhook whose fetch failed is otherwise lost, and this is
  what makes such a drop recoverable. A PR costs one `GET /pulls/{n}` plus one
  `GET /issues/{n}/comments` per poll while it changes. Only comments inside
  `commentRecoveryWindow` (30 min) are acted on; anything older is marked as
  seen so a PR that predates the row is not replayed on every poll. Issues keep
  the whole-history scan: a mention is usually their first comment. The first
  poll of a repository without a stored `LastPollAt` has no `since` window and
  therefore reviews the current head of every open PR once. The review is a
  board task of its own: enqueue and the manual command set `ReviewPhase` to
  `reviewing`, success moves it to `reviewed`, a failed run to `reviewfailed`,
  a security stop to `reviewflagged`, and the dashboard keeps the PR title and
  link from `SetPRMeta`. `reviewed` waits for the approver's 👍; the row is
  cleared once the PR is merged or closed, both from the poll listing (`state`
  other than `open`) and from the startup scan's closed listing, which is also
  what reconciles rows left behind by a merge done outside the daemon.
  `reconcileReviewRows` closes the last gap at startup: a row that no listing
  mentions is re-read once, because a PR GitHub removed as spam answers 404 for
  its issue and would otherwise stay in “needs me” forever.
- **Requested review** (`enqueueRequestedReview`) is the third trigger:
  GitHub's “Request a review” with the bot as the reviewer delivers
  `pull_request` / `review_requested`, and `dispatchPullRequest` honors it when
  the requested reviewer is the agent and the sender is an approver. Unlike an
  automatic review it ignores `autoReview` and `ReviewedSHA`, because the head
  may be unchanged since the last pass and the requester asked again; drafts,
  closed PRs and the bot's own PRs are still skipped. The poll fallback also
  treats a pending `requested_reviewers` entry as a request (on repos with
  `autoReview` on, since the poller only fetches PRs there), but only once: a
  review submission clears the request on GitHub, while a failed review leaves
  it pending and the stored `reviewfailed` phase keeps the poller from retrying
  the same head forever.
- **Security scan** runs before the review agent, on the checked-out diff
  (`scanPullRequest` → `scanDiff`). Any hit skips the agent and its tests, so
  a malicious PR never executes; a clean PR keeps the normal review and still
  runs the project's tests. `malicious` findings (credential/state reads,
  `curl | sh`, install hooks, CI `write-all`, prompt files) add
  `agent:security-risk`, store `SecurityRisk`, move `ReviewPhase` to
  `reviewflagged`, post a separate alert and stop every automatic fix or merge.
  `suspicious` hits (large base64 blobs, paste/tunnel hosts, workflow or
  `.gitattributes` changes, ci permission additions) only add a banner to the
  review body; the normal 👍 flow continues. The agent's `security` block is
  merged with the scan by taking the stricter level, so a prompt-injected
  "approve" cannot clear a deterministic hit. Trusted passes are exempt: when
  the PR author is in `approvers`, or an approver explicitly requested the
  review (`@bot review` or GitHub "Request a review"), `reviewSkipsSecurityScan`
  skips `scanPullRequest` and drops the agent's `security` block. Approvers can
  already push and command the bot, and their legitimate workflow edits were
  the main false positive. Untrusted authors are scanned exactly as before.
- A non-command mention from an approver on a pull request the daemon does not
  own is a **modification request** (`doModifyPR`): edit the PR head, run the
  checks and push back to the head branch. Same-repository branches are pushed
  directly; a fork is pushed only when the PR has
  `maintainer_can_modify`, otherwise the daemon replies instead of failing.
- A non-command comment that mentions the agent, an inline review comment or a
  review body on an open PR becomes `doRevise` (feedback on the same branch).
- An `edited` issue comment is reprocessed only when its new body mentions the
  agent (`Trigger.Reprocess`), so adding the mention after the fact still
  reaches the daemon; other edits stay silent.
- Closing an issue cancels the task and closes the PR. Reopening a cancelled
  issue clears its cancelled state, PR/branch/worktree metadata and blocked
  reason, then starts a fresh planning pass even if an older plan exists;
  reopening a `done` issue starts from `new`.
- 👍 on the stored `PRCommentID` merges, but only while phase is `pr_open`.
- Accepting an approval or merge moves the phase immediately (`awaiting_approval`
  → `implementing`, `pr_open` → `merging`) before the job runs. The worker is
  often busy with another task, and without this the dashboard kept showing
  “waiting for confirmation” while the label already said working, and the
  poller re-approved the same 👍 on every scan.
- A 👍 on the last “needs you” message (`StatusCommentID`: the
  `Something went wrong`, `checks failed`, `CI blocked` and `merge failed`
  comments) retries the task exactly like `@agent continue`; the id is cleared
  when consumed so the poller cannot loop. This is what makes a blocked issue
  recoverable without typing a command. When the id is missing (state written by
  an older build), the poller adopts the newest comment carrying
  `<!-- issuekiller:agent -->` (or the pre-rename `<!-- ghik:agent -->`; both
  markers identify daemon output) before checking it.
- Every accepted 👍 is acknowledged with an 👀 reaction on that comment
  (`ackReaction`) before the job runs. The job may queue behind another task,
  and without the ack the approver cannot tell the reaction was seen.
- 👎 is ignored; 👍 on the review prompt comment (`ReviewCommentID`) means
  “apply this review”: the daemon rebuilds the instructions from the review body
  and its inline comments (`reviewInstructions`) and runs `doModifyPR` with
  `autoMerge` on the PR. An approving review with no findings (no inline
  comments and no fallback-findings heading in the body) has nothing to apply:
  its summary is praise, not an edit instruction, so the 👍 skips the agent
  and calls `mergeReviewedPR` directly. If listing the inline comments failed,
  the review is not assumed clean and keeps the modify path. This exists
  because GitHub has no reactions API for review bodies, so the daemon posts a
  small follow-up comment that carries the thumbs-up. The prompt id is kept
  until the `#reviewfix` job finishes: the work
  can queue behind another task, and a daemon restart empties both job maps, so
  the stored id is what lets `checkReactions` find the same 👍 again and
  re-enqueue the fix instead of losing an already approved review. While the job
  is queued or running, `checkReactions` skips the prompt (the job owns it), so
  the ack and the log line are not repeated every 30 s; a shutdown leaves the id
  in place for the next process, and any other return clears it (only if it still
  matches the prompt the job started for). The thumbs-up is the merge approval:
  once the fix is pushed and the gate passes, `mergeReviewedPR` lands the PR
  without a second confirmation (`doMergePR`), and `finishMergedPR` clears the
  labels and marks a tracked issue that opened the PR as `done`. Its
  session/worktree cleanup is queued on a dedicated cleanup worker, after that
  issue's work and CI jobs; the merge job never removes a worktree an active CI
  repair still uses. Closing the PR before the merge lands stops it. When
  `SecurityRisk` is `malicious`, `enqueueReviewFix`, `mergeReviewedPR` and
  `doMergePR` refuse and reply with the security block comment instead: a 👍 and
  an explicit merge command cannot override it.
- Reaction events are not always delivered, so `checkReactions` (30 s poller)
  re-checks 👍 on the plan comment, the PR announcement, the review prompt and
  a blocked task's status comment; reviewed PRs are not in a task phase, so the
  review check runs for any tracked issue with a stored `ReviewCommentID`.
  While `NetworkRetryStage` is set, the blocked-status branch is skipped: the
  row has no status comment on purpose, and adopting the newest bot comment
  would find the approved plan and bypass the backoff and attempt budget. A
  `BlockNoticePending` debt also skips the adoption when there is no stored
  status id, because the newest comment is still that plan and restarting the
  work would drop the notice. A stored `StatusCommentID` (a notice that landed
  but whose label failed) is still a valid retry target.
  `HandleReaction` applies the same guard: the reaction webhook can arrive
  before the next poll, and the stored status id may also be stale, so neither
  path may consume a 👍 while the retry is armed or a notice is owed.
  `checkReactions`, `checkPRFeedback`, `retryBlockedCI`, `repostMergePrompt` and
  `retryNetworkBlocked` walk `Store.IssueNumbers` instead of listing every open
  issue: with 7 repos the
  listing alone cost ~3200 requests/hour, the token hit its 5000/h core limit,
  and for the rest of that hour polls returned 403 so a 👍 stayed invisible.
- The bot answers instead of staying silent. 👀 means "seen": every approver
  comment on a tracked issue gets one, and so does any @-mention from anyone
  else. A text reply or an action still needs an approver @-mention
  (`handleUnroutedComment`): a bare `@agent` gets a short acknowledgment, a
  question on a blocked issue is answered with the last lines of the stored
  failure reason (bounded and fence-safe), other instructions on a blocked
  issue are appended to `ExtraNotes` for the retry, comments while work runs or
  merges get a short acknowledgment, and comments on a done or cancelled issue
  explain how to continue. A terminal `?`/`？` (excluding polite imperatives
  such as “Can you add a test?”, but not “Could you tell me why it failed?”) or
  a question particle counts as a question; URL query punctuation does not.
  Other substantive text is saved as notes; pure thanks/confirmation chatter on
  a blocked issue gets the retry hint instead of silence. A note keeps its
  newest 40 lines and `ExtraNotes` its newest 55 KB, and an edited comment that
  was already filed does not append the same text again. A comment that is only
  a quote has nothing new to answer and stays silent; quote replies with prose
  count as feedback without requiring a fresh mention, while commands are still
  parsed only from unquoted text.
  Reply bodies come from the `router.reply.*` scaffold keys, never from the
  comment text, so a stranger's words can never steer what the bot writes.

## 7. Job scheduler (`router.go`)

Per repository there are five queues, each with its own worker goroutines:

| stage | workers | used for |
| --- | --- | --- |
| `stagePlan` | `planParallel` (5) | planning (detached worktree) |
| `stageWork` | `implementParallel` (3) | implement, revise, heavy merge (conflicts / CI) |
| `stageMerge` | `mergeWorkers` (2) | fast-path merge of a clean, green PR |
| `stageCI` | `ciWorkers` (2) | post-push CI settle, including repairs |
| `stageCleanup` | `cleanupWorkers` (1) | post-merge session/worktree cleanup |

Rules that keep it safe:

- A job key is `<repo>#<issue>` (dedupe: a second command for a busy issue is
  skipped). The fast merge lane uses `<repo>#<issue>#merge`; it checks the work
  key too, so it cannot start while a work job owns the issue. If the lane has
  to fall back to `doMerge`, that job takes `<repo>#<issue>` on the work queue.
  CI jobs use `<repo>#<issue>#ci`; the plan-skipping starts use
  `<repo>#<issue>#bug` and `<repo>#<issue>#build`, so they still run on the
  work queue under the implementation slot; PR reviews (manual and automatic)
  use `<repo>#<pr>#review` on the plan queue.
- `cancelActive` cancels every key from `issueJobKeys` (plan/work, fast merge,
  CI and the plan-skipping `#bug`/`#build` starts); `HandleClosed` waits for all
  of them before the worktree is removed, so cleanup never races a running
  agent.
- A merge that needs the full flow waits for the issue's CI job (`waitCISettle`)
  before touching the worktree. Two agents never edit one worktree at the same
  time.
- Work jobs and fast merge jobs also hold a per-PR lock (`Router.serialize`):
  the issue flow (`<repo>#<issue>` revise/merge) and the PR flow
  (`<repo>#<pr>#reviewfix`, `<repo>#<pr>#mergepr`) reach the same branch under
  different keys, so a review fix and a revision used to push concurrently and
  the slower one was rejected as a non-fast-forward, parking the issue as
  `blocked`. The lock is taken when the job starts, after the state lookup that
  maps an issue to its PR. CI settle jobs are deliberately excluded: a merge
  job waits for its CI job, so both taking the lock would deadlock.
- The CI queue exists so a slow gate never occupies the implementation slot;
  the coding stage only enqueues and returns.
- The merge queue exists so a clean, green PR can land immediately instead of
  waiting behind a long implementation on the single work worker. The lane
  checks mergeability and checks itself; a conflict, pending/red CI, no check
  runs yet, a stranded worktree commit or an active CI/PR job hands the issue to
  the work queue for the full `doMerge` loop. A merge-API refusal also hands it
  back to the work queue, so the base moving between the check and the merge is
  still resolved.
- The cleanup queue exists so `finishMergedPR` (a PR `#mergepr` work job) never
  deletes an issue worktree or session while that issue's CI repair is still
  running. Its job waits for every `issueJobKeys` entry, rechecks the terminal
  phase, then calls `finishIssueCleanup`. It runs outside the work and CI queues,
  so waiting cannot starve or deadlock them.

**Release schedule** (`release.go`) is not a queue: every repo with
`release.enabled` gets one goroutine started from `main.go`. It checks at
startup, then sleeps until its own slot: `release.intervalDays` decides the
earliest local date and `release.time` (09:00 by default) the time of day, and
`nextReleaseCheck` returns the remaining time to that slot (capped at
`releaseTick`, one hour, as a clock-change safety net). The loop therefore
publishes at 09:00 rather than on the next hourly tick, which used to delay a
09:00 release until 09:53 when the daemon had started at :53. `releaseDue`
compares calendar days, not 24-hour steps, which keeps a 09:00 release at 09:00
across a daylight-saving change; a repo that was never checked waits for today's
slot. `RepoMeta.LastReleaseCheckAt` records a successful check (including “no
commits”), so the next wake is computed from it; a failed check leaves the
timestamp untouched, and the loop retries after `releaseRetry` (15 minutes)
instead of spinning. Publishing never enqueues a job and never touches an issue
worktree.

## 8. Stages (`actions.go`, `review.go`, `merge.go`)

Each stage gets `jobCtx` from the scheduler and writes `RunDir` artifacts under
`runs/<repo>/issue-<n>/`.

**Triage** (`shouldBuildDirectly`) — only in `mode=auto`, and skipped when the
issue carries `enhancement` (which forces the plan). Prompt `triage.md`, detached
read-only worktree from the base branch, `planTimeoutMin`. The prompt builds by
default and asks for `plan` only when the request is too vague to start. The
first line of the answer must be `plan` or `build`; decorations and trailing
punctuation are tolerated, anything else builds directly, as does a failed
triage. A failed comment read keeps the plan instead, because an explicit
request inside those comments could be missed. A human comment that asks to plan
first (`planFirstRe`) skips the agent run entirely and keeps the plan. The
triage worktree is removed afterwards.
`mode=plan`/`build` skip this stage, and in `auto` the `enhancement` label does
too. The one-off triage session is deleted right after the verdict (also when the
run failed), so it never shows up in the CLI's session list.

**Plan** (`doPlan`) — prompt `plan.md`, detached worktree from the base branch,
posts the plan comment, stores `Plan`, `PlanCommentID`, `SessionID`, sets
`awaiting_approval`. The plan session is tracked in `SessionIDs`; implement
starts a new session, so the old plan thread is deleted with the rest when the
task finishes. A failed or unusable plan run deletes its session immediately.

**Implement** (`doImplement`) — creates/reuses the worktree and branch, prompt
`implement.md` (includes comments, plan, `NOTES` from approval text and
`BUG_INSTRUCTIONS`), then:

1. `loadManifest(runDir)` reads `result.json` (summary, changes, tests,
   screenshots, `abort`).
2. `runChecksWithFixes` runs `checks.json` with up to `maxFixRounds` repair
   rounds using `fix.md`. Every fix round reports its session id, so codex's
   per-run threads are all kept in `SessionIDs` for the final cleanup.
3. Commit, then — when `autoReview` is on, the default — a read-only self-check
   runs in its own agent session with `self_review.md` over
   `git diff origin/<base>...HEAD`, writing `review.json` with the same
   verdict/summary/security/comments contract as the review stage. A finding or
   a `request_changes` verdict hands the findings to the implement session
   through `modify_pr.md`, reruns `runChecksWithFixes`, commits
   (`fix: address self-review findings for #n`) and reviews once more. That
   loop repeats while the review still raises a finding or asks for changes, up
   to `selfReviewRounds` repair rounds (default 1, config key; the review after
   the last repair ends the stage, and its findings are the “remaining” ones).
   Each round first posts a short
   progress comment on the issue (the PR does not exist yet); it is a plain
   comment, not a status comment, so a 👍 on it retries nothing. A round whose
   local checks fail
   blocks the issue like any failed check; a missing or unparsable
   `review.json` only warns in the PR body and never blocks. The manifest is
   read before this step so a repair round’s own `result.json` cannot replace
   the implementation summary. The outcome (clean, how many rounds ran,
   remaining findings, not reviewed) is appended to the PR body and the
   “实现完成” comment. Each review round is its own one-off session and is
   deleted immediately after its `review.json` is read; the repair round reuses
   the implement session where the CLI supports it, and any new id it creates is
   tracked for the final cleanup.
4. Push, create the PR (`Closes #n` in the body), post the “实现完成” comment,
   then hand CI to the `ci` queue (`app.EnqueueCI`).

A failed implement or revise run deletes the session it created when that id is
not the one the task kept; the old session survives so `continue` can still
resume it.

**Revise** (`doRevise`) — same worktree and agent session, prompt `revise.md`
with the feedback text, local checks with fixes, commit/push, comment, then the
same CI settle.

**Review** (`doReviewPR`) — read-only and independent of the issue flow. It
fetches `refs/pull/<n>/head` (works for fork PRs), checks it out in a detached
worktree and scans the diff before running anything: `scanDiff` matches added
lines and changed paths against the deterministic rules in `security.go`.
Any hit (`suspicious` or `malicious`) skips the agent entirely, so the PR's
tests and scripts never run; the review is built statically from the findings.
The gate is exempt for trusted passes: when the author is in `approvers` or an
approver explicitly requested the pass (`reviewSkipsSecurityScan`, with the
requester carried in `Trigger.Sender`), the scan is not run and the agent's
`security` block is dropped, so an approver's workflow edit still gets a real
review. The trust decision never applies to untrusted authors.
A clean diff runs the agent with `review.md` and reads `review.json`
(`verdict`, `summary`, `security`, `comments[]`). It runs on `reviewTimeoutMin`
(30) rather than the plan budget: a review compiles and tests both the base and
the head revision, and with 15 minutes a complete review was regularly killed a
few seconds before the CLI exited. When the agent is killed by the timeout or
the stall watchdog but `review.json` already holds a summary, that result is
posted and logged as a WARN (`reviewResultFromKill`): the file is the whole
point of the run, so a complete review beats a failed-review comment, while a
truncated or summary-less file still fails the stage. The posted summary gets a
one-line note (`review.interrupted_note` in both catalogs) so it does not read
like a review whose final verification completed. The run directory is per PR
rather than per run, so `doReviewPR` removes `review.json` before the agent
starts (`clearReviewResult`): an earlier pass's file must never be adopted by a
run that wrote nothing. The agent's `security`
verdict and the deterministic scan are merged by taking the stricter level,
then a GitHub review (`POST /pulls/{n}/reviews`) is posted with up to 10 inline
comments. Findings that point at a file or line outside the diff cannot be
attached inline (GitHub answers 422 “Path could not be resolved”), so they are
listed in the review body instead. A malicious result adds the
`agent:security-risk` label, stores `SecurityRisk`/`SecurityReasons`, sets
`reviewflagged`, posts a separate alert and skips the “Review 已提交” 👍 prompt.
Anything else posts that prompt and stores its id plus the review id in the
PR's `IssueState`, so a 👍 applies the findings through `doModifyPR`; when the
review approved with no findings at all, the 👍 goes straight to
`mergeReviewedPR` without running the agent (a failed inline-comment fetch
keeps the modify path). A clean re-review clears the old risk and label. On
success it also records the reviewed head in `ReviewedSHA`, which is what
deduplicates the automatic reviews. Nothing is ever pushed by the review itself
and the worktree is removed afterwards, along with the one-off review session.

**Merge PR** (`doMergePR`) — lands a PR the daemon does not own: fetch the head
into a branch worktree, resolve conflicts with `conflict_fix.md` (merge the base,
agent resolves, checks run, push to the head repo), wait for GitHub checks and
squash-merge. Uses `conflictTarget` so the same resolution code works for issue
worktrees (push to the base repo) and fork PRs (push to the fork). A PR-only
merge has no `IssueState`: the conflict resolver reports every session it (and
its fix rounds) creates to `RememberSession`, and `doMergePR` deletes that list
before removing the temporary worktree.

**Modify PR** (`doModifyPR`) — applies an approver's instruction to a PR the
daemon does not own. It fetches the PR head into a branch worktree, runs the
agent with `modify_pr.md`, runs `checks.json` (with repair rounds), commits and
pushes to `pr.Head.Ref` on `pr.Head.Repo` (`pushBranchTo`). `canPushToPR`
allows same-repository branches and forks with `maintainer_can_modify`; without
it the daemon comments that it cannot push. The worktree and local branch are
removed afterwards, and the modify agent's one-off session is deleted too. The
main run's id is reused by the fix rounds and all of their ids are deleted after
the checks finish, so a codex fix round cannot leave a thread behind. It
returns whether the branch was pushed, and with
`autoMerge` (the review 👍 path) `finishPRModify` posts the update comment and
runs `mergeReviewedPR`, which merges once the pushed head passes the gate. The
PR carries `agent:working` while the job runs and `agent:awaiting-approval`
when it waits for the approver; `doReviewPR` parks a freshly reviewed PR on
`agent:awaiting-approval` so the board shows the pending decision on PRs too.

**CI settle** (`settleCIGate`, runs on the CI queue) — if the repo has no
workflows it returns immediately; otherwise it waits briefly for the new check
runs, posts a “正在等待 CI” comment while they are pending, runs the gate with
repairs (§9), and then either posts the merge prompt or parks the issue as
`blocked`. The job owns the lifecycle label while it runs: it switches the issue
to `agent:working` when it starts and back to `agent:awaiting-approval` only
after the merge prompt is posted (or the gate gives up), so a long CI wait or a
repair round never looks like a pending 👍. The stage that opened the PR does
the same: with workflows it leaves `agent:working` for this job, without them it
sets `agent:awaiting-approval` because the merge prompt is in that comment. The
settle job runs once per push, so a merge prompt its `PostComment` could not
deliver sets `MergePromptPending`; the 30 s poll's `repostMergePrompt` reposts
the invitation (and the label) once the PR is open and every check is green,
then clears the flag. Without that debt a green PR would stay on `working` with
no comment to 👍 and nothing would resume it.

**Merge** (`doMerge`) — approved merges first go through the fast merge lane
(`enqueueIssueMerge` / `runMergeLane`). `fastMergeReady` accepts the shortcut
only when GitHub already reports the PR open, mergeable and conflict-free,
every gating check run is completed green, the head is known and the issue's
worktree holds no stranded commit; the lane also refuses while a work, CI or
review-fix job is pending. `doFastMerge` then sets the working label, calls
`MergePR` and finishes the issue through `finishMergedIssue`, skipping the
worktree and agent entirely. If `MergePR` refuses (for example the base moved
between the check and the merge) or any condition is missing, the lane enqueues
`enqueueHeavyMerge` on the work queue, which runs the loop below:

1. **Conflicts** — when `mergeBlockedByConflicts` sees `mergeable_state: dirty`
   (or an unmergeable PR), `resolveConflicts` fetches the base, runs
   `git merge origin/<base>` in the worktree and, if git left markers, runs the
   agent with `conflict_fix.md`, then the usual local checks, commit and push.
   `resolveMergeConflicts` announces each round; at most `maxFixRounds`. After a
   push it waits up to 45 s for the new head's check runs to appear (when the
   repo has workflows) so the gate sees them instead of “no CI”.
2. **CI** — `ciGateWithRepairs` (§9) on the (possibly new) head.
3. **Merge** — `MergePR`; a 405/409 “merge conflicts” at this point means the
   base moved after the check, so the loop resolves once more and retries
   (`isConflictError`). Other failures park the issue.

On success: squash-merge, delete the branch, delete every recorded agent
session, close the issue, remove the worktree and local branch, clear
`SessionID`/`SessionIDs`, set `done`. Cleanup rereads the store because conflict
and CI repair rounds can add a newer id after `doMerge` took its snapshot. The
cancel paths (`doCancel`, `cancelUnmergedPR`, `doCloseIssue`) do the same
cleanup and move to `cancelled`.

## 9. CI gate and repair (`ci.go`)

`waitForChecks` returns a `ciVerdict`:

- **fail fast** — a completed non-success check fails the gate immediately; it
  is no longer hidden behind a permanently pending one.
- **stuck detection** — a check that is still queued with no `started_at` after
  `checkStuckAfter` (5 min) is treated as a job that will never run (retired
  runner label). Message: `queued with no runner (check the workflow's runner label)`.
- **required checks only** — when the base branch has branch protection, only
  its required status checks gate; without protection every check gates.
- **base comparison** — failures that also fail on the base branch are marked
  `(also failing on <base>)`.

`ciGateWithRepairs` loops up to `maxFixRounds`:

1. `action_required` runs (first-time contributor approval) are approved via
   `ApproveWorkflowRun` and re-checked.
2. Otherwise `ciRepairRound` runs the coding agent in the same worktree with
   `prompts/ci_fix.md` — the blocking checks plus the tail (40 lines) of up to
   four failed job logs. The prompt tells the agent to fix the workflow when
   the same check fails on the base branch (retired runner, missing Python
   version, deprecated actions) and the code otherwise.
3. Local checks must pass, then the result is committed, pushed and re-gated.
   A round counts as changed when the worktree is dirty **or** the agent
   committed on its own (`HEAD` moved), so an agent that runs `git commit`
   cannot be mistaken for “nothing happened”. Before gating, a worktree that is
   ahead of the PR head (a stranded commit from an earlier round) is pushed
   first, otherwise the gate would keep checking the old head.

A round that truly produces no change annotates the verdict with
`（自动修复未产生改动）` and ends the loop. After a push the gate waits for the
PR head to report the new commit (`waitForPRHead`) before concluding that
nothing moved; a single read is racy. Exhausting the budget parks the issue
as `blocked` and the message says how many attempts ran.

CI-blocked tasks are marked with `BlockedByCI: true`. `retryBlockedCI`, part of
the 30 s poll, watches them: when the PR is open, not conflicting, and every
check run finished green, it queues the merge path but leaves the flag set until
that job runs. A lost queued job is therefore picked up by a later scan while
the phase is still `blocked`, provided `BlockedByCI` remains true. A phase
`merging` issue with a PR number is resumed regardless of `BlockedByCI` (plain
thumbs-up merges included), once no job owns the issue. That resume is one-shot
per daemon process and PR: the mark is written when the job actually re-enters
`doMerge`, and a job that exits through an early guard clears it, so a transient
`GetIssue`/`GetPR` failure stays retryable instead of consuming the attempt. If
the job leaves `merging` behind again after entering `doMerge` (a panic, a
persistent API error) later polls do not re-enqueue, so a broken merge cannot
restart every 30 s; a restarted daemon, or a new PR after a reopen, gets one
fresh attempt. The merge path finishes an already-merged PR exactly like a
successful merge: it closes the GitHub issue when still open, records
`MergedAt`, posts the merge-done comment and removes the worktree, so the next
poll does not mistake the still-open `done` issue for a reopen. The daemon's PR
body carries `Closes #N`, so GitHub closes the issue as soon as the merge lands;
the realistic crash state is therefore a closed issue with `phase=merging`. The
resume finishes that state through the merged PR, or cancels and cleans up a
closed issue whose PR did not merge. A closed issue is terminal in `blocked`
too: the retry completes a merged PR or cancels and cleans up an unmerged one,
so a missed `issue.closed` delivery cannot re-arm the job every poll. The flag
stays set when a retry for a still-open issue exits through an early guard (a
changed phase, a missing PR, a failed `GetIssue`) and when the merge re-blocks on
CI after running, so those outcomes remain retryable. `doMerge` owns the
terminal phase and flag: every non-CI outcome clears `BlockedByCI`, while a CI
re-block keeps it set for the next retry. A PR closed without merging while the
issue is still open cancels and cleans up the task instead of leaving a `done`
open issue for `wasReopened` to restart. Other blocked reasons (local checks, an
unreproducible bug, exhausted conflict rounds) never resume on their own; a
network outage during planning or the first implementation is the one exception
(`retryNetworkBlocked`, §13).

## 10. Checks, manifest and screenshots

`checks.json` (written by the agent) wins; otherwise `detectDefaultChecks`
picks `go test`/`go vet`, `frontend/*` npm scripts, or `npm test`. Each check
runs with its own timeout, output tail and exit code, collected into
`[]CheckResult` and summarised by `checksSummary`.

`result.json` is the agent’s report (`uiChanged`, `summary`, `changes`,
`tests`, `screenshots`, `prTitle`, `prBody`, `abort`).

Screenshots are only expected for user-visible UI changes: the agent captures
the changed region before/after, `shots.go` uploads both images through GitHub’s
user-attachments endpoint as separate shots, and `screenshotsMarkdown` puts them
in the PR and the comment separated by a `---` rule (a tall composite is scaled
down until the UI is unreadable). Backend/docs/test changes must not produce
screenshots.

UI verification is tool-agnostic on purpose: prompts ask for real browser or
desktop automation (Playwright, cua-driver, the repo’s own E2E harness — whatever
is available) and never a specific API, so desktop apps and repositories without
Playwright can still prove a UI change. The agent exercises the changed control
and checks the console before writing `result.json`.

## 11. GitHub client and labels (`gh.go`)

`NewGH` builds an `http.Client` with the configured proxy, resolves the bot
token (env → token file → legacy hosts file, never the human’s), and exposes
typed helpers for the REST endpoints the
daemon needs. Retries: 429/5xx ×3 with backoff; a 401 from a refreshable token
file triggers one refresh and retry; other 4xx return `*APIError` (use
`isStatus`). Logging of every request is DEBUG level. The release checker
reads tags (`/repos/{repo}/tags`), compares a tag with the default branch
(`/repos/{repo}/compare/{base}...{head}`) or lists the branch’s commits when
there is no tag yet, and publishes with `POST /repos/{repo}/releases`
(`tag_name`, `name`, `body`, `target_commitish`, never a draft).

Hooks are created per repo (`hookEvents`): `issues`, `issue_comment`,
`reaction`, `pull_request`, `pull_request_review`,
`pull_request_review_comment`; `missingHookEvents` adds `pull_request` (and
any later event) to a hook created by an older build on the next
`ensureSmeeHook` pass. When webhooks are unavailable the poller is the
fallback; both funnel into `Router.Handle*`.

## 12. Git and worktrees (`git.go`)

- Managed clone per repo under `repos/`; `git fetch` before every plan and
  implementation.
- Implementation worktree: `worktrees/<owner>-<repo>/issue-<n>-<short id>` on
  branch `agent/issue-<n>-<short id>`; removed with `--force` after merge or
  cancel.
- Commits use the bot identity (`<id>+<login>@users.noreply.github.com`).
- Pushes use a one-shot `http.extraheader` with the live token, rebuilt for each
  git operation and for each child process when it is started, so a rotated token
  reaches the next daemon git command; nothing is written to any gitconfig. A
  child process keeps the snapshot it was started with: an agent whose `gh` or
  `git push` outlives a rotation still sees the old token (implement runs can
  last `ImplementTimeout`), and only the daemon's own git operations follow the
  rotation. Each authenticated git command captures the token embedded in its
  first environment and passes that exact value to `GH.refreshAfterUnauthorized`
  on a 401, avoiding a redundant refresh when another goroutine already rotated
  it. If refresh errors after a concurrent rotation, the command still retries
  once with the live token. The worktree-ahead check retries its branch fetch on
  auth failure, treats only `merge-base --is-ancestor` exit 1 as “not ahead”,
  and reports any other check or publish failure instead of gating the stale PR
  head. The initial managed clone uses the same live environment and retry, as
  does the `followMaster` watcher (§16), whose `ls-remote`, clone and fetch also
  follow a rotation.
- `plan` uses a temporary detached worktree under `tmp/`.
- `syncWorktreeBranch` fast-forwards an issue worktree to its branch head right
  before a revision edits it, because a review fix can have pushed to the same
  PR branch in the meantime. Only these branches are written by the daemon, so
  a fast-forward is enough; a diverged history is reported as a blocked error
  instead of being rebased or force-pushed.
- `pushBranchTo` (and `pushBranch`, which goes through it) treats a
  non-fast-forward rejection (`[rejected]` with `fetch first` or
  `non-fast-forward`) as “the remote moved”: it fetches the remote branch head,
  merges it into the local branch with a merge commit, and retries the push (up
  to two merges) instead of failing the stage. Other push failures — protected
  branches, auth errors — are returned unchanged. A merge conflict aborts the
  merge and returns the failure, leaving the worktree clean and the remote
  untouched; it never force-pushes. Callers that report the pushed SHA
  (`ciGateWithRepairs`' stranded commit, `ciRepairRound`) recompute HEAD after
  the push because the merge can add a commit.

## 13. Coding agents (`runner.go`)

Registry: `opencode`, `claude`, `codex`, `pi`, `omp`; chosen per repo via
`codingAgent`, model via `model`. `Runner.Run` starts the CLI in the worktree,
streams the log file, enforces the stage timeout and parses the JSON event
stream for the final text and session id. Sessions are reused across
implement → revise → CI repair so the agent keeps context. Prompts are never
passed through the shell; they are a single argv entry. Pi and omp share one
JSONL parser (`piJSONAccumulator`): both emit a session header first, then
`message_end` events carrying the assistant text, and `auto_retry_end` with
`finalError` on a failed retry cap. Pi is always run with `--session-id`
(a fresh UUID, then the stored id): its `--resume` opens the interactive
session picker in print mode instead of resuming. omp has no `--session-id`
flag, so a fresh run takes its id from the session header and later stages
continue it with `--resume`. `agent_end` is one JSON line holding every message
of the run, so `runProcess` never stops at an oversized record: the line is cut
at 8MB, drained and the scan continues, and a truncated record is logged as a
WARN. A pi/omp run that decodes no JSON event at all fails the stage even when
the CLI exited 0 (`piStreamError`), because `omp --resume` can fall back to the
interactive session picker; text is not required, so a terse agent still
passes.

**Session cleanup.** A task's sessions are deleted when the task reaches
`done`/`cancelled`, before its worktree is removed; triage, self-review, PR
review and modify-PR sessions are one-off and are deleted as soon as the run
returns (also on failure). `trackSession` keeps the current `SessionID` and every
earlier id in `SessionIDs`, because codex opens a new thread for each stage and
fix round. `cleanIssueSessions` snapshots those ids and clears both fields in a
single `UpdateIssue` callback, then deletes the snapshot outside the lock; a
concurrent round can therefore not add an id that is erased without being
deleted. The finished task starts a fresh session on the next `@agent continue`.

Cleanup is best effort: `SessionCleaner` is optional, and a failure is only a
WARN — it never changes the phase. `cleanSessions` deduplicates the ids, opens
**one** 20 s deadline for the whole set, and uses `SessionBatchCleaner` when the
runner has it: the file stores walk each tree once and match any of the ids,
instead of re-walking the same tree per thread. Only ids the daemon recorded are
passed; a user's own sessions are never listed or touched.

| agent | cleanup |
| --- | --- |
| `opencode` | `opencode session delete <id>` (also removes child sessions) |
| `claude` | delete `~/.claude/projects/<project>/<id>.jsonl` and the `<id>/` tool-results directory; no CLI delete command |
| `codex` | delete `~/.codex/sessions/**/rollout-*-<id>.jsonl` (and `archived_sessions`) plus the matching row in `~/.codex/session_index.jsonl`; the id comes from `thread.started` in `codex exec --json`; no CLI delete command |
| `pi` | delete `<agent>/sessions/<project>/<timestamp>_<id>.jsonl`; no CLI delete command |
| `omp` | delete `<agent>/sessions/<project>/<timestamp>_<id>.jsonl`; no CLI delete command |

The file-based stores also honour their own relocation variables:
`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_DIR`,
`PI_CODING_AGENT_SESSION_DIR`, `PI_CONFIG_DIR` and, for omp,
`XDG_DATA_HOME`. `PI_CONFIG_DIR` is omp's documented config-root override and
accepts an absolute path, `~/...` or a directory relative to home. For omp the
default profile, named profiles under `profiles/*`, and the XDG layout are all
searched by session id. Pi's `settings.json` `sessionDir` is used when it is
absolute (or `~/...`); a relative value is resolved by Pi against the run cwd,
which cleanup does not carry, so set `PI_CODING_AGENT_SESSION_DIR` for that
case. Codex's `session_index.jsonl` row is removed with its rollout; its SQLite
thread list is left to codex's own reconciliation, which sees the missing
rollout.

The file walks check the cleanup context, so the 20 s budget bounds them too, not
just opencode's child process. The codex index is re-read immediately before its
rename and the pass retries if another codex appended in between; a write that
lands in the tiny window after that last read is still lost, so the index
cleanup stays best effort.

A failed CLI run must still say *why*. `runProcess` reports the plain exit as
`agentExitError`: `coding agent exited N` plus the stderr tail when the CLI wrote
one, `coding agent exited N (no stderr)` otherwise — never the old trailing
colon with nothing after it. A death by signal is named instead of rendering as
`exited -1`: `ProcessState.ExitCode` is -1 when the host killed the CLI (the OOM
killer, `docker stop`), so `exitSignal` reports
`coding agent killed by signal N`. `withAgentError` then appends the failure the CLI put on its JSON event
stream: opencode, claude, pi and omp deliver a dead model provider, a rejected
key or a 429 as an event on stdout and leave stderr empty, so the comment read
`coding agent exited 1:` and was indistinguishable from a bug in the runner.
Only a clean self-exit is annotated: a timeout, a stall or a kill keeps its own
message, and an event error from before the CLI was stopped would read as the
cause. Both halves land in a public GitHub comment, so each is flattened to one
line and capped (`oneLine`) — the stream detail at 500 runes, the 20-line stderr
tail at `agentStderrLimit` — and `sanitize` redaction runs *before* the cut: a
500-rune boundary inside a `ghp_…` token would leave a prefix too short for the
`{20,}` pattern and leak it. `blockIssue` fences `tailString(message, 12)` in
the comment and only logs a failed `PostComment`, so an uncapped stderr tail
could exceed GitHub's 65536-character limit and block the issue with no comment.

The streaming runners (opencode, pi, omp) also arm a stall watchdog:
`runProcess` records when the newest stdout or stderr line arrived and cancels
the run when none arrives for `runnerStallTimeout` (15 minutes), then kills the
process group before draining. A budget at or above the stage timeout is clamped
to `Timeout - runnerStallMargin` (one minute, or half the timeout when that is
smaller) so the watchdog can still fire first; a budget already below the
timeout is kept, because plan and review silence can legitimately be one long
build or test call. The review passes its own `reviewTimeoutMin` as the stall
budget, so that call gets the whole review window instead of being cut at 15
minutes. That is the fix for an agent stuck in a tool
call (a Playwright click that never resolves): the total stage timeout alone
would leave the issue at `agent:working` for the whole `implementTimeoutMin`
(60 minutes), and the plan budget used to equal the stall budget, so the two
cancels raced and a wedged CLI was always reported as a timeout. A stalled run
fails with `coding agent stalled: no output for 15m0s`, which goes through
`blockIssue` — phase `blocked`, label `agent:awaiting-approval` and the usual
error comment whose hint is `continue` — so the owner sees the hang and can
resume. The default threshold is a constant, not its own config key; only the
review scales it from `reviewTimeoutMin`. claude (`--output-format
json` writes one record at exit) and codex
stay exempt: for them a long generation looks exactly like a hang.

**A network outage is retried, not parked.** `blockIssue` separates a
connectivity failure (`isNetworkFailure`: typed `url.Error`/`net.Error`/
`DNSError`, the syscall errnos, and the markers the CLIs print such as
`ETIMEDOUT`, `Unable to connect` or `no such host`) from a failure of the work.
A wrapped `context.DeadlineExceeded` is checked after `*url.Error` and before
`net.Error`, so the job deadline is never mistaken for an outage while a real
HTTP timeout still retries.
Only the two long first-pass stages qualify: `planning` resumes the plan and
`implementing` without a PR resumes the implementation; a revise carries
feedback that lives only in the trigger, and a merge has a PR that
`retryBlockedCI` already watches. The failed step must also be replayable
without repeating work that already landed: the agent, fetch and list steps
qualify, while a `commit:`, `push:`, `create PR:`, `self-review repair:` or
`post plan:` failure is parked normally instead of spending five full
implementation runs on a worktree that already contains the fix. The row is
stored as `blocked` with
`NetworkRetryStage`/`NetworkRetries`/`NetworkRetryAt` but keeps
`agent:working`, and the poll's `retryNetworkBlocked` re-enqueues the stage
after 1, 2, 4 and 8 minutes — five attempts in all. The poll checks that no job
owns the issue key before treating a non-blocked phase as stale: a running
retry moves the phase to `planning`/`implementing`, and clearing its counters
there would reset the budget on every attempt that outlived one 30 s tick. A
cancelled job is never retried, and a stage timeout is not a network failure. When the budget runs out
the scan clears the fields and posts the usual failure notice with the attempt
count, plus `agent:awaiting-approval` so a manual `continue` can retry. A retry
that succeeds or parks itself (failed local checks, an unreproducible bug, a
CI-blocked PR) clears `NetworkRetryStage`/`NetworkRetries`/`NetworkRetryAt` and
`BlockNoticePending` at that transition: only the network scan may re-enqueue,
so a non-network outcome is never mistaken for the outage returning.

`blockIssue` also remembers a notice it could not write: `BlockNoticePending`
makes the poll repost the label and the failure comment. Without it an API
outage left an issue on `agent:working` with no comment to answer for days —
the state and the label disagreed, and nothing was retried (#88). The comment
is posted even when the label write fails: a 403, or a 422 when `EnsureLabels`
could not create `agent:awaiting-approval`, must not hide the failure from the
owner. A stored `StatusCommentID` makes a repost retry only the missing label
instead of duplicating the comment. A 4xx label or comment response is treated
as permanent so the poll does not repeat it every 30 s forever: a rejected
request will never deliver the notice by retrying it.

## 14. Config

Parsed in `config.go`, documented in DEPLOY.md §4.1. Defaults that matter to
the code: `pollIntervalSec` 30, `webhook` true, `maxFixRounds` 3 (local checks
**and** CI repair rounds; the pre-PR self-check has its own `selfReviewRounds`
key, default 1), `planParallel` 5, `implementParallel` 3,
`planTimeoutMin` 15, `reviewTimeoutMin` 30, `implementTimeoutMin` 60, `webPort` 0 (off), `selfUpdate`
false, `updateProxy` empty (direct downloads only; a wrong or unreachable
mirror is ignored), `worktreeRoot` = state dir, `language` `auto` (the coding
agent writes in the issue's or PR's language; a language tag forces one and is
passed to the prompts as `{{LANGUAGE}}`), `mode` `auto` (`plan` always posts a
plan comment, `build` implements directly, `auto` builds by default and lets the
coding agent triage an issue without the `enhancement` label into a plan only
when the request is too vague; `enhancement` forces the plan in `auto`; an
unknown mode is rejected at load time), `autoReview` **true** per repo (the
automatic PR review; an explicit `autoReview: false` opts a repo out).
`repos` also accepts an object for
per-repo `codingAgent`/`model`/`approvers`/`worktreeRoot`/`language`/`mode`/
`release`/`autoReview`.

`release` is an optional per-repo block — `enabled` (false), `intervalDays`
(1), `time` (`09:00`, local `HH:MM`; an invalid value fails the load with an
actionable error rather than silently moving the schedule) and `vPrefix` (true;
`false` publishes bare `MAJOR.MINOR.PATCH` tags instead of
`vMAJOR.MINOR.PATCH`). The bump part is not a config key: `release.go` bumps
minor when the batch
contains a `feat`/`feature` commit subject and patch otherwise, and never
publishes a major automatically. The newest version tag is the
version source, whichever prefix it uses; a repo without one publishes
`v0.1.0` first (`0.1.0` with `vPrefix: false`; the bump rule only
applies afterwards). Older files may still carry `bugBump`/`featureBump`; the
decoder ignores them and a dashboard save drops them. Publishing creates the tag
and the release in one call (`target_commitish` = default branch), so the token
needs `contents: write`, which the push-capable bot token already has.

The dashboard edits the same block per project, in the project settings dialog
(`project-settings-dialog.svelte`): `/api/config` sends the
one-day/09:00 defaults as `defaults.release` and the page renders one project's
switch, the interval, the time and the `v` prefix switch; the PUT rejects
`intervalDays` below 1 (or a non-integer), a `time` that is not `HH:MM` and a
non-boolean `vPrefix` before the temp-file `loadConfig`, instead of letting the
loader clamp or fall back, and strips the
removed bump keys. An empty `time` means “use the default” and is dropped, like
a null; `vPrefix` is written only when it differs from the default, like the
time, and a project left on the defaults has no `release` block in the saved
file. `repos` may be an array of names, an
array of objects (`{"repo": "owner/name", ...overrides}`) or a keyed object; the
page keeps the existing shape and the other repos' overrides, and turns a plain
name list into objects only when this project actually overrides something
(helpers in `frontend/src/lib/project-config.ts`).

A valid `config.json` save triggers a graceful re-exec: jobs finish, state is
saved, `syscall.Exec` replaces the process (same pid). Under `-embedded` the
process exits with 75 instead, because the desktop shell owns the child handle
and starts it again.

## 15. Web dashboard

Loopback only. Routes: `/`, `/projects`,
`/api/state`, `/api/issue`, `/api/logs`,
`/api/action` (approve/cancel), `/api/open-url` (open a dashboard link in the
system browser), `/api/auth` (login status), `/api/auth/device` (POST starts
Device Flow, GET polls), `/api/auth/token` (paste a PAT), `/api/config` (GET raw
file + defaults, PUT
validated save), `/api/projects` (GET the watched repos and the bot's role on
each, POST `add`/`remove` one repo), `/api/detect` (installed agents, model list,
optional proxy and repo-access probes; without a `repos` parameter the probe
uses the watched list from the config file), `/api/restart`, `/api/update` (GET checks
`releases/latest`, POST installs). The mutating routes require
a JSON content type and a loopback `Origin`; `/api/config` runs
`loadConfig` against a temp file before it writes, so an invalid agent, repo,
port, proxy, mirror, release interval or bump returns 400 and nothing is saved.
`/api/open-url` accepts only absolute http(s) URLs and starts the platform
helper (`open`/`xdg-open`/`rundll32`) without a shell. Queue depth in
`/api/state` includes `plan`, `work` and `ci`. `waiting` counts tasks whose phase
needs the approver (`awaiting_approval`, `pr_open`, `blocked`, `reviewed`,
`reviewflagged`, see `phaseNeedsUser`); the board can be filtered by phase, by
project (the repo dropdown) and by free text. Tasks have a `kind`: issue rows
come from `Phase`, review rows from `ReviewPhase` (`reviewing`, `reviewed`,
`reviewfailed`, `reviewflagged`) and carry the PR title/link. A review row whose
`#reviewfix` job is queued or running shows the derived phase `reviewfixing`
(“修复审查意见”): the approver already answered, so the row belongs to the
working set (and to the `active` filter) rather than to `waiting`. An issue row
counts both its work key and the fast merge key `<repo>#<issue>#merge` for
`Active`/`Queued`, so the fast merge lane keeps the row on the active filter and
its elapsed clock running. Finished rows
include `done`, `cancelled` and `reviewfailed`, so the hide-finished toggle also
clears review history; `reviewed` and `reviewflagged` rows are never hidden
because both wait for a human decision, and a reviewed row disappears only when
its PR is merged or closed.

The page is a client-rendered SvelteKit SPA in `frontend/` (Svelte 5 runes,
Tailwind v4, shadcn-svelte CSS tokens). `npm run build` writes it to
`cmd/issuekiller/web/dist`, which `web.go` embeds with
`//go:embed all:web/dist`; `dist` is not committed, so a release build must run
the frontend build first (CI and the release workflow do). `web.go` serves
`index.html` with `no-store`, hashed files under `/assets/` with an immutable
cache, other static files (for example `/logo.svg`) for an hour, and falls back
to `index.html` for unknown non-asset paths. A missing `/assets/*` file is a
404, and so is an unknown `/api/*` route. If `dist` contains no `index.html`
the server returns a page that explains how to build the frontend.

The layout is intentionally a two-row sticky masthead above a board: brand,
the board/projects switch and the primary actions on the first row, the live
counters on the second. The switch is one segmented `<nav>` (two plain links,
`aria-current="page"` for the selection) rather than a page-title link, so both
screens are one tap apart; the counters row belongs to the board and the
projects page passes `stats={false}` to drop it. The
right-hand toolbar is a compact icon group: the GitHub link carries the
repository's star count, then hairline dividers separate the settings, language
and theme buttons. The icons stay visible at every width (the language button
also shows `中`/`EN`), and the row wraps instead of overflowing on narrow
screens. The star count comes from one anonymous `api.github.com` request
(`stargazers_count`), cached in `localStorage` under `issuekiller-stars` for 24 hours;
a stale count is shown while it refreshes, and a failed or rate-limited request
leaves the GitHub icon alone. `formatStars` keeps counts below 1000 exact and
compacts the rest (`9.3k`). The layout button (`gallery-horizontal`,
`localStorage` key `issuekiller-layout`) mirrors shadcn-svelte's "Toggle layout": it
flips the shell between the full 1600px board and a centred 1100px column.
`app.css` keeps that width in `--page-max` and `.page-shell` is the single
container class used by the masthead rows, the board, the LINES band and the
console, so all of them move together. Version, pid, identity, transport and the
config path
moved into the settings dialog's System card so the header stays quiet. The
masthead switches between Chinese (default) and English (`localStorage` key
`issuekiller-lang`) and links to the project on GitHub. The theme button (`issuekiller-theme`)
cycles auto → light → dark and its icon and label follow the current mode:
`auto` follows `prefers-color-scheme`; `theme.svelte.ts` flips the `.dark` class
and the `<meta name="color-scheme">` hint together. `app.css` declares the
palette once with `light-dark()` and switches `color-scheme` on `<html>`, so a
token has a single definition and native controls (scrollbars, checkboxes)
follow the same theme. Without JS a `prefers-color-scheme` fallback still picks
the dark scheme. Every external link goes through `openExternal`: a normal
browser gets
`window.open`, while the desktop shell loads the page with `?surface=desktop`
and the click is posted to `/api/open-url`, because Wails' WKWebView drops
`target="_blank"`. Every string, including phases, filters, the drawer, the
settings panel and the empty states, lives in the `zh`/`en` tables in
`$lib/i18n.svelte.ts`; `/api/logs` stays plain text and the console colours
INFO/WARN/ERROR/DEBUG in the browser. The live counter strip gives the waiting
count a phase-work badge and a larger type only while it is above zero; at zero
it drops back to the muted size so an idle daemon stays quiet.

The board toolbar merges the phase filters, the hide-finished toggle, the repo
dropdown, the search field and the visible task count into one wrapping row.
The repo filter and the settings' coding-agent picker are the local
`components/ui/select.svelte`: a shadcn-style button trigger with a listbox
popup (arrow keys, Home/End, Esc, outside-click dismissal and focus return),
because the dashboard stays free of a UI dependency. It binds the same values
the native `<select>` did.
The task table keeps semantic `<table>`/`<thead>`/`<th scope="row">` markup and
a sticky header inside its scroll region; the scroll region is a named
container, so below 760 px the same table becomes stacked cards with the
column labels injected from CSS variables (translated by the current language)
instead of shrinking the columns. Repo overview (LINES) and the console are
collapsible cards that both start collapsed: the first screen keeps only the
counters and the board, and the console still polls `/api/logs` only after it is
expanded.
`planParallel` and `implementParallel` size each repository's own pool, so the
PLAN/WORK meters are rendered per repository line rather than globally. A board
toggle hides `done`, `cancelled` and failed-review tasks on top of the other
filters; it is on by default, so the board opens on active work. A `reviewed`
row is not “finished” for the toggle: it waits for the approver's 👍 like a
`pr_open` row waits for a merge, and the daemon removes it once the PR is no
longer open. While the accepted 👍 is being applied, `reviewfixing` keeps the
row on the board as running work.

The task drawer and the settings panel are native `<dialog>` elements opened
with `showModal()`: the browser owns focus containment, `Esc`, focus return and
the top layer, and `dialog.ts` only adds the outside-click fallback where
`closedby="any"` is missing (WebKit in the desktop shell). The drawer's action
bar submits approve (and retry after `blocked`) on the first click, because it
is the drawer's primary action; cancel keeps the native confirmation since it
terminates work in progress. `app.css` also
contains scroll chaining for the top layer. The settings button opens the
dialog with three mutually exclusive tabs (login / config /
updates), a scrolling body and a sticky action bar. One `role="tablist"` serves
both layouts — a vertical column from `md` up and a single scrolling row below
it — and drives the same selection; the tabs use the ARIA tabs pattern (tab
buttons with `aria-selected`, roving tabindex, arrow/Home/End keys, selection
following focus, panels as `role="tabpanel"` with `hidden`), written by hand
instead of with `focusgroup` so the desktop shell's WKWebView gets the same
behaviour without a polyfill. The selected tab also carries a bar on its left
edge (bottom edge in the narrow row) so the state is not signalled by colour
alone.

The repositories no longer live in the settings dialog: it edits global keys
only (agent, model, proxy, `webPort`, `maxFixRounds`, `selfReviewRounds`,
`implementParallel`, `selfUpdate`, `updateProxy`, `followMaster`)
and passes the document's `repos` through untouched. Per-project options are in
the project dialog below.

The projects page (`/projects`, the board/projects switch in the masthead) is the dedicated place to
add or remove a repository and to see whether the bot account can actually work
in it. The page renders twice: `GET /api/projects` answers from the config and
state alone, and `GET /api/projects/access` then asks GitHub for the token's
role per repo (`admin`/`write`/`triage`/`read`/`none`) plus whether it may
manage hooks, so the list is usable while the badges say “checking…”. Each row
also shows the project's scheduled release as enabled or disabled
(`releaseEnabled`, taken from `release.enabled` in the config), so the list
tells which projects publish on their own without opening each settings dialog.
The two
requests exist because the role check costs two GitHub calls per repo: nine
projects behind a proxy made the combined request take eight seconds. The
access check runs four repos at a time and keeps the config order. The page
explains the gap: without Write the bot cannot push branches or open PRs,
without Admin it cannot create its own webhook (an externally managed one
still streams). Missing access gets a guidance block with a button to the
repository's `settings/access` page and the bot login, so the main account knows
exactly whom to invite and with which role. Add verifies the repo is visible to
the token before writing, then saves through the same `loadConfig` validation
and restarts the daemon; remove keeps the other entries and their overrides.
Both POST as `{action, repo}` and share `writeConfigDocument` with the settings
save. Because the listener goes away for the restart, the page retries
`/api/projects` until the new process answers instead of showing a daemon-down
error. Every row links its name to `https://github.com/<repo>` through
`openExternal` and carries a **Settings** button that opens the project dialog.

The project settings dialog (`project-settings-dialog.svelte`) edits one
project's overrides, outside the global settings dialog: coding agent, model
and language (each with a "follow global" choice that deletes the key) plus its
scheduled release (`enabled`, `intervalDays`, `time`, a native
`<input type="time">`, the `v` prefix switch). It is mounted per open with the
repo name as a prop, so switching projects never reuses a stale draft; an
unknown repo (removed while the page was open) shows a plain message instead of
the form. The header repeats the global agent and model so "follow global" is
concrete, and the same repo name opens the repository on GitHub. Saving goes
through the same `PUT /api/config` as the settings dialog and retries
`/api/config` until the restarted process answers, then re-seeds the form and
asks the projects page to reload its list. The read/write helpers in
`$lib/project-config.ts` touch only this repo's keys, delete the ones left on
"follow global", drop an all-default release block, preserve every other
override and unknown key, and keep the `repos` shape (array, array of objects or
keyed object) — a plain name list only grows into objects when this project
writes an override. The helpers are covered by `$lib/project-config.test.ts`
under `npm run test`.

The config tab holds the global defaults and system knobs: coding agent (the
same select, populated from `/api/detect`, keeping a configured agent that is
not installed), model, proxy, `webPort`, `maxFixRounds`, `selfReviewRounds`,
`implementParallel`, `selfUpdate`, `followMaster` and `updateProxy`, and the
updates tab carries the version card, the update buttons and the System card.
The round fields validate 1–20 and the concurrency field 1–16 in the submit
handler, and the form is `novalidate` so the browser's own constraint bubble
cannot pre-empt the translated message and field focus; a hand-edited count
outside those bounds falls back to the daemon default on load instead of
blocking every save, and a count left at its default is omitted from the saved
document.
The login tab is the GitHub login: it shows the one-time
code and authorization link, polls `/api/auth/device`, and keeps a paste-token
fallback; a successful login writes `~/.issuekiller/token` and restarts
into the engine. When `/api/state` reports `configError` (first run, missing
token or a broken edit) the panel opens by itself on the login tab and the save
button starts the real engine.

## 16. Reload and self-update

`watchConfig` watches the config file with fsnotify plus a 30 s digest safety
poll and a 500 ms debounce; invalid edits are ignored with a warning.
`watchMaster` (`followMaster: true`) is the development counterpart of release
updates: it polls `master` every 30 s, rebuilds in a dedicated clone under
`$STATE/self` (frontend build included, `npm ci` only when the lockfile moves)
and fires a restart; it takes precedence over `selfUpdate`. It receives the
environment factory `AppContext.envWithToken` and its refresh hook rather than
one startup slice, so the `ls-remote` poll and the clone/fetch steps of a
rebuild retry a rotated bot token like job git operations do. A failed first
poll (an expired token at that instant, a proxy
hiccup) does not disable the watcher: it warns once and retries on the next
tick, so one bad read cannot switch `followMaster` off for the daemon's
lifetime. The watch baseline is the injected `main.commit`, not the remote head:
a restart queued behind a long job re-execs whichever binary was built earlier,
and seeding from the head would silently leave it one commit behind until the
next push. The
dashboard's PUT reuses the same loader and triggers the same reload, as do
`/api/restart` and a finished update. Both end in `reexec`, so the pid and the
lock stay valid; interrupted implementations resume from their worktree on the
next startup scan. Under `-embedded`, `reexec` exits with 75 and the desktop
shell restarts the engine with the same `-config` / `-web-port`.

`watchSelfUpdates` polls `releases/latest` (every 30 min, unauthenticated GitHub
API limits) and only acts when the tag parses and is newer than `version`; a
`dev`/local build never auto-installs (use the dashboard button). The installer:

1. picks `issuekiller_<tag>_<goos>_<goarch>.tar.gz` (`.zip` on Windows); the
   `issuekiller_` prefix keeps the desktop bundles out;
2. downloads `checksums.txt` and refuses to continue when it has no entry for
   the asset or the sha256 does not match — the running binary is untouched;
3. extracts only a regular file named `issuekiller` (`issuekiller.exe`);
4. renames it over the executable, or `.old` first on Windows where a running
   image cannot be replaced;
5. signals a restart. Release downloads try github.com directly and retry
   `<updateProxy>/<url>` when that fails; the API lookup only uses `proxy`.
   The asset names changed with the rename: a build before it looks for
   `gh-issue-killer_*` and cannot self-update across the rename, so that one
   upgrade is a manual binary swap (see DEPLOY.md §7).

In the desktop bundle this replaces the engine binary inside
`issuekiller.app/Contents/MacOS/` (or next to `issuekiller-desktop.exe`)
and the shell restarts it; the thin shell keeps its version. Replacing the file
invalidates a macOS signature, so a
`xattr -dr com.apple.quarantine` / re-download is needed if Gatekeeper refuses a
locally modified bundle.

The release workflow (`v*` tag) builds the daemon archives for Linux, macOS and
Windows, the desktop bundles per runner (macOS ships both a zip and a DMG, both
listed in `checksums.txt`), and publishes `checksums.txt` with
everything. A failed build in the desktop matrix blocks the release. The macOS
arm64 bundle comes from `macos-15` (the `macos-14` image was retired); the Linux
leg runs on `ubuntu-24.04` because Wails v3 links GTK4 and webkitgtk-6.0, which
Ubuntu 22.04 does not package. Linux ships only the tarball — the AppImage step
was best-effort and added a second toolchain for no extra coverage.

## 17. Testing

Unit tests live next to the code (`*_test.go`), all with in-package fakes —
`newFakeAPI` (`gh_test.go`) provides a `GH` pointed at `httptest`, `NewSilentLogger`
keeps tests quiet. Notable coverage:

| file | covers |
| --- | --- |
| `waitforchecks_test.go` | verdict, fail-fast, stuck, required checks, base flags, approval, log report |
| `git_test.go` | push to a differently named remote ref, non-fast-forward rejection classification, pushing behind a moved remote merges and retries (two-parent merge commit, both files present) while a conflict aborts cleanly without touching the remote, git environment follows token rotation, git-first 401 rotates and retries once (including the initial clone), non-auth failures do not, worktree branch sync fast-forwards or reports divergence |
| `conflict_test.go` | conflict detection, merge-API error classification, `conflictedFiles` on a real repo |
| `cirepair_test.go` | worktree-ahead detection used to publish a stranded repair commit, including fetch and merge-base failures instead of “not ahead” |
| `review_test.go` | review command parsing, `review.json` loading, adopting a finished `review.json` after a timeout or stall kill (with the interrupted note), clearing the stale file before a run, inline filtering, fallback body, clean-approval detection for direct merge (approve without findings vs inline/fallback findings and a failed comment listing), review API payload, the auto-review gate (draft/self/same head/opted-out repo), the requested-review bypass of that gate, the `pull_request` and `review_requested` webhook deliveries |
| `review_merge_test.go` | the review 👍's modify/merge wiring, a clean approving review entering the merge path instead of the modify agent, and the finish-modify / merged-PR label cleanup |
| `security_test.go` | the deterministic diff scan (credential/state reads, `curl \| sh`, install hooks, workflow permissions, prompt files, deleted `AGENTS.md`), no false positive on a routine refactor or documentation/prose, model/scan severity merge, the static review, the banner in the review body, and the refusal of a flagged PR in `enqueueReviewFix`, `mergeReviewedPR` and `doMergePR` |
| `modifypr_test.go` | which PR heads can be pushed (same repo, fork with allow-edits-by-maintainers) |
| `comment_edit_test.go` | edited comments are reprocessed, plain repeats stay deduped |
| `approve_phase_test.go` | 👍 and merge move the phase as soon as they are accepted |
| `fast_merge_test.go` | clean/green fast merge bypasses a busy work queue, conflicts / API refusals / pending work, CI and review-fix jobs fall back to the work queue, merged and closed PRs finish without the work queue, and fast-readiness rejects draft, conflict, pending, failed, missing and required checks plus a stranded worktree commit |
| `messages_test.go` | scaffolding catalogs, `app.text` resolution, language detection |
| `reactions_test.go` | polled 👍 on the review prompt (approver only, kept in the state until the fix job finishes so a restart can re-enqueue it, not re-read while the job is queued/running, the prompt re-read after the key is idle so a consumed id cannot re-enqueue the fix, and cleared after the job is done) |
| `reaction_ack_test.go` | 👀 acknowledgment, status comment id remembered, 👍 on it retries, an armed network retry is not bypassed by the approved plan's 👍 through either the poll or the reaction webhook, and neither path adopts the plan while a failure notice is still owed |
| `poll_scan_test.go` | periodic scans start from tracked issues and cost no request when nothing is pending; the poll auto-review fallback enqueues once per head, honors a pending review request once, and is skipped when the repo opts out; PR comments are re-read to recover a dropped webhook, stale PR comments are recorded without being acted on, issue comments are never skipped by age, and a reviewed row is dropped by the poll and by the startup scan once its PR is closed while an unlisted row is kept |
| `blocked_ci_test.go` | green-check detection, auto-resume of CI-blocked tasks and interrupted merges, guard exits staying retryable, the per-PR resume bound, a closed issue/closed PR ending the task with cleanup, and the merge-job flag rule, other reasons untouched |
| `retry_test.go` | network-failure classification (typed errors, CLI markers, cancellation, a wrapped job deadline and stage timeout excluded, a real HTTP timeout retried), the capped backoff, the plan/work-only and replayable-step rules, `blockIssue` arming a retry with `agent:working` and no comment vs. posting the notice for a real failure, the `BlockNoticePending` debt when the comment write fails transiently vs. a permanent 4xx left alone, the notice still posted when the label write is rejected, a label-only retry that does not duplicate the comment, the retry scan spinning up and backing off, leaving a running retry's counters alone, stopping at the budget, dropping stale bookkeeping, and clearing the retry when a job parks on failed checks or a CI block |
| `router_ci_test.go` | the CI queue does not block work; cancel stops CI jobs; the settle job owns the lifecycle label; a merge prompt the settle could not post is remembered and the poll reposts it once, clearing the debt |
| `gh_test.go` | label transitions and GitHub helpers, `transientGitHubError` (network and 5xx retried, 401/403 and a missing token not), `retryStartup` stopping at a rejected credential |
| `release_test.go` | version tag parsing, bump rules, commit classification, due check (calendar days and configured time), slot wake-up time (vs. the hourly cap), time parsing/defaults, release request body, disabled/not-due/no-commit skips |
| `main_test.go` | proxy/env parsing, repo normalization (names, objects, object arrays), mentions and commands, quote stripping, question heuristic, closable phases, state-dir adoption of `~/.gh-issue-killer`, legacy env fallbacks, the `autoReview` default and opt-out, the review timeout default and its own key |
| `comment_reply_test.go` | quote-reply commands, fall-through replies (bare mention, blocked question/notes/chatter, running/done/cancelled), note bounds and edit dedupe, non-approver mentions get 👀 only |
| `prompts_test.go` | every embedded prompt loads and keeps its placeholders, the self-review prompt stays read-only and untrusted-data aware |
| `selfreview_test.go` | the pre-PR self-check verdict rule (findings or `request_changes`), the repair loop capped by the configured rounds, one progress comment per repair round, remaining findings recorded after the budget is spent, a missing `review.json` continuing to the PR, a failed re-check stopping, repair errors surfaced, each one-off review session cleaned while the implement session survives, the rendered section in both languages, and an end-to-end `doImplement` whose PR body carries the section (clean, repaired, capped at 1 round by default, missing file, `autoReview` off) |
| `triage_test.go` | mode normalization, plan/build routing, the immediate-build default, `enhancement` forcing a plan (also over a triage build), `bug` winning over `enhancement`, a comment-read failure keeping the plan, a cancelled issue never building directly, the skip-plan reason distinguishing a triage verdict from triage failure and `mode=build`, triage answer parsing, explicit plan requests, direct-build start, and the one-off triage session being cleaned |
| `runner_test.go` | per-agent argv construction (including codex `--json` and the `thread.started` id), opencode's `session delete` argv, removal of only the recorded Claude/Codex/Pi/omp session file (and Claude's sidecar directory, Codex's `session_index.jsonl` row) with unrelated ids kept, a batch clean deleting several ids in one pass, missing session stores treated as success, omp `PI_CONFIG_DIR` absolute/`~`/relative roots, Pi's absolute `settings.json` `sessionDir`, a cancelled cleanup context stopping the walk, overlong-record draining, stage timeout and stall kill (the timeout result flag, and a clamp that only applies when the stall budget is at or above the timeout), an exit with no stderr (`exited 1 (no stderr)`), the stderr tail flattened and capped for the comment, a signal death (`killed by signal 9`), and the stream error the CLI reported being added to that exit error (opencode's `ECONNREFUSED` provider event) with the token redacted before the 500-rune cut |
| `session_cleanup_test.go` | done/cancel/closed-PR/reviewed-PR cleanup deletes every id in `SessionIDs`, the reviewed-PR path queues cleanup instead of deleting under a running job and falls back to direct cleanup without a router, the cleanup queue waits for an active CI job, rereads the store instead of a stale `doMerge` snapshot, clears both session fields, removes the finished worktree, and a failing delete still leaves the phase at `done`/`cancelled` |
| `shots_test.go` | separate before/after uploads, locale-suffixed captions, single-image and broken-pair handling, screenshot markdown with a `---` rule |
| `plan_test.go` | plan text trimming |
| `watch_test.go` | config reload fires on valid edits, ignores invalid ones |
| `watcher_test.go` | `Store` round-trip, `ReviewedSHA` persistence for auto-review dedup, `ReviewPhase` persistence with an empty issue phase, `retryFetch` recovering a transient webhook read and giving up after the last attempt or a canceled stream |
| `web_test.go` | dashboard snapshot only lists tracked tasks and lists review-only PRs as `kind: review` rows with their `ReviewPhase`, a `reviewed` PR counting as waiting while a failed review does not, an approved review's `#reviewfix` job rendering as `reviewfixing` (queued or active) and leaving `waiting`, the fast merge key counted as an issue row's `Active`/`Queued`, `/api/issue` serves those review rows, `/api/open-url` validation and browser handoff, embedded SPA serving (index, hashed assets, cache headers, 404s, SPA fallback, unbuilt-frontend hint) |
| `oauth_test.go` | Device Flow pending/slow_down/expired, token file 0600, refresh success/failure, credential precedence, 401 retry, login/paste endpoints, login panel markup |
| `openurl_test.go` | per-platform browser command, no shell, injected runner |
| `webconfig_test.go` | `/api/config` validation/round-trip/origin check, `release` defaults and rejection, `/api/detect` degradation and its fallback to the configured repo list, `/api/update` payload, snapshot without a router |
| `webprojects_test.go` | `/api/projects` role payload, access URL and per-project `releaseEnabled`, add verifies GitHub first and leaves the file untouched on failure, remove keeps the other repos and their overrides, all three `repos` shapes, origin check |
| `router_prlock_test.go` | one work job per PR at a time across the issue and PR keys, CI jobs skip the PR lock, key parsing |
| `selfupdate_test.go` | version ordering, asset selection, mirror/digest parsing, archive extraction, checksum mismatch keeps the binary, `followMaster` keeps polling after a failed first read and retries the head read after a token rotation |
| `wizard_test.go` | `-init` setup wizard flows |
| `logs_test.go`, `logging_test.go` | log rotation, follower, daemonize helpers |

Add a test for every new branch in the gate, a new command keyword, a new
phase transition, or a scheduler invariant. `go test ./...` and `go vet ./...`
must stay clean; `gofmt -l .` must print nothing. The separate desktop module
has its own tests for the directory migration and env fallback
(`cd desktop && go test ./...`).

The dashboard is tested with its own toolchain: `npm --prefix frontend run check`
(svelte-check), `npm --prefix frontend run test` (Node's test runner against
`frontend/src/lib/utils.test.ts` for the pure helpers such as `formatStars`,
`frontend/src/lib/repos.test.ts` for the repo-list normaliser,
`frontend/src/lib/phases.test.ts` for the waiting/finished phase rules shared
with `phaseNeedsUser`, `frontend/src/lib/project-config.test.ts` for the
per-project read/write rules, `frontend/src/lib/rounds.test.ts` for the
1–20 round-count bounds and load-time fallback shared with `selfReviewRounds`,
and `frontend/src/lib/parallel.test.ts` for the 1–16 per-project concurrency
bounds shared with `implementParallel`)
and
`npm --prefix frontend run build`. Before changing styles,
layout, tables, dialogs or theme handling, search the vendored
`.agents/skills/modern-web-guidance/` skill (for example
`npx -y modern-web-guidance@latest search "responsive data table"` then
`retrieve "responsive-table"`): its guides are the local standard and keep the
dashboard free of a UI dependency. Any change to `frontend/`
or to the dashboard handlers in `web.go` must also be driven with real browser or
desktop automation (Playwright, cua-driver, the repo’s own E2E setup — whatever
is available) before it is called done — open the page against a
running engine, exercise the changed component (both themes when colours
changed), read the browser console, and keep the before/after screenshots. A
green unit check does not cover the UI; skipping this step is not allowed.

## 18. Invariants and pitfalls

- One daemon per machine (lock file). Multiple daemons corrupt `state.json`.
  The desktop app runs the same engine, so it takes the same lock: never run
  the desktop app and the background daemon together.
- Conflicts are resolved by merging the base into the PR branch, never by
  rebasing or force-pushing; the merge commit is what keeps the branch honest.
- `Store` is the only writer of state; stages mutate it through
  `UpdateIssue`.
- Never run two agents in one worktree: the merge path waits for the CI job,
  cancel/close waits for both queues, and `finishMergedPR` queues its cleanup
  behind the issue's work/CI jobs instead of deleting under them.
- A network outage is not a task failure: `blockIssue` arms a plan/work retry
  instead of parking the issue, but only for steps that can be replayed without
  repeating landed work; the row keeps `agent:working` until the budget is
  spent, and any label or notice the API refused stays owed in
  `BlockNoticePending` for the poll (the comment is posted even when the label
  is rejected, and a 4xx label or comment response is permanent, not retried
  forever). A retry that succeeds or parks itself clears that bookkeeping,
  so only a real network failure is resumed.
- A prompt placeholder (`{{NAME}}`) must exist in the prompt and be provided by
  the caller, or the agent sees the raw token.
- Prompts are embedded (`prompts/embed.go`); a new file must match `*.md` and be
  added to `prompts_test.go` and to the doc.
- User-facing scaffolding never hardcodes a language: every heading, hint and
  footer goes through `app.text(number, "key")`, with the key present in both
  `scaffoldZH` and `scaffoldEN` in `messages.go`. The language comes from
  `language` (explicit) or from the issue/PR text (`detectLanguage`).
- GitHub check runs are not the same as workflow runs: check runs come from
  `/commits/{sha}/check-runs`, job logs from `/actions/jobs/{id}/logs` (the id
  is in the check run’s `details_url`).
- `action_required` means “waiting for maintainer approval”, not “failed”: it
  is approved through `/actions/runs/{id}/approve`.
- Never `pkill -f` a pattern from a prompt: the prompt is in the agent’s own
  argv.
- POSIX-only calls do not belong in shared files: every signal, process group,
  `exec` and shell invocation goes through `process_unix.go` /
  `process_windows.go`, or `GOOS=windows go build ./cmd/issuekiller` breaks.

## 19. Keeping this document in sync

| when you change… | update |
| --- | --- |
| a phase, its transitions, or `IssueState` fields | §5 |
| issue routing (`mode`, auto triage, plan vs build) | §5, §8, §14 and DEPLOY.md §4.1 |
| a command keyword, 👍 handling, lifecycle rules | §6 |
| the PR review command, `review.md`, review posting | §6, §8 and §17 |
| the pre-PR self-check, `self_review.md`, its repair rounds | §8 and §17 |
| the PR security scan, risk levels, `security` field or `agent:security-risk` | §5, §6, §8, §11, §15 and §17 |
| the PR modify flow, `modify_pr.md`, push-to-head rules | §6, §8 and §17 |
| thumbs-up semantics (`ReviewCommentID`) | §6 and §8 |
| queue stages, worker counts, job keys, cancel/wait rules | §7 |
| a stage’s steps or post conditions | §8 |
| the CI gate, stuck detection, repair loop, `ci_fix` prompt, CI auto-resume | §9 |
| network-outage retry, `blockIssue` notice debt, `retryNetworkBlocked` | §5, §6, §9, §13, §17 and §18 |
| conflict detection, `conflict_fix` prompt, merge retry rules | §8 and §9 |
| `checks.json` / `result.json` / screenshot rules | §10 |
| new GitHub endpoints, labels, hook events | §11 |
| webhook delivery, its retry, the poll fallback or the startup credential check | §3, §6 and §17 |
| worktree layout, branch naming, commit/push | §12 |
| agent CLIs, sessions, timeouts | §13 |
| a config key or default | §14 and DEPLOY.md §4.1 |
| the periodic release checker, version bumps, release notes | §7, §14 and §17 |
| a user-facing comment string | §18 (goes through `app.text` and `messages.go`) |
| web routes or API payloads | §15 |
| the dashboard frontend, its build output or `web.go` static serving | §1, §4, §15 and §17 |
| dashboard design tokens, layout primitives or the vendored modern-web-guidance skill | §15, §17 and AGENTS.md “Dashboard design work” |
| the login flow, token file or credential precedence | §3, §11, §15 and DEPLOY.md §2 |
| reload/self-update behaviour | §16 |
| the project name, binary/asset names, state or config paths, environment variables, repository links | §1, §2, §3, §4, §16, README.md, README.zh-CN.md and DEPLOY.md |
| new or renamed test files | §17 |
| startup order, flags, daemonizing, `-embedded`, platform process helpers | §3 and §1 |
| web routes or API payloads | §15 |
| the dashboard frontend, its build output or `web.go` static serving | §1, §4, §15 and §17 |
| the login flow, token file or credential precedence | §3, §11, §15 and DEPLOY.md §2 |
| the desktop shell, packaging, release assets | §1, §4, §15 and §16 |
| the file map itself | §4 |
