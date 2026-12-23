<p align="center"><img src="frontend/static/logo.svg" width="88" height="88" alt="issuekiller"></p>

# issuekiller

[简体中文](README.zh-CN.md)

Watch GitHub issues and let a coding agent (opencode, Claude Code, Codex,
Pi, or Oh My Pi) plan → implement → test → screenshot → open a PR →
squash-merge them, driven entirely from issue comments.

## Workflow

```mermaid
%%{init: {"themeVariables": {"fontSize": "15px"}, "flowchart": {"nodeSpacing": 64, "rankSpacing": 56}}}%%
flowchart LR
    A(["Issue @agent"]) --> Q{"enhancement or vague?"}
    Q -- "yes" --> B("Plan comment")
    B -- "lgtm / 👍" --> C("Implement + checks")
    C --> D("PR open")
    D -. "feedback" .-> C
    D -- "merge / 👍" --> E{"CI"}
    E -- "green" --> F("Squash merge")
    Q -- "no" --> C

    classDef trigger fill:#1d4ed8,stroke:#1e40af,color:#ffffff
    classDef decide fill:#475569,stroke:#334155,color:#ffffff
    classDef plan fill:#6d28d9,stroke:#5b21b6,color:#ffffff
    classDef work fill:#0e7490,stroke:#155e75,color:#ffffff
    classDef ci fill:#b45309,stroke:#92400e,color:#ffffff
    classDef done fill:#15803d,stroke:#166534,color:#ffffff

    class A trigger
    class Q decide
    class B plan
    class C,D work
    class E ci
    class F done

    %% the dashed back edge (5th declared link) is the feedback loop
    linkStyle 4 stroke:#e11d48,stroke-width:1.5px
```

Failing checks are repaired automatically; only an exhausted budget parks the
issue as `blocked`. Closing it cancels the task and closes the PR; reopening a
cancelled issue starts fresh planning, even if an older plan exists, and
forgets the closed PR.

With the default `mode: auto`, a non-`bug` issue is implemented straight away:
the agent triages it and only a request that is too vague to start, or one that
explicitly asks for a plan, gets a plan comment first. In `auto`, an issue
labelled `enhancement` always plans; `mode: plan` always posts the plan and
`mode: build` never does. See the
[configuration reference](DEPLOY.md#41-configuration-reference).

## What it solves

- **Issues pile up untouched.** Reading each one, planning, implementing and
  verifying takes whole afternoons, so PRs sit around.
- **Someone has to babysit checks and conflicts.** A red CI, a job stuck on a
  retired runner or a branch conflict means manual digging and manual fixes.
- **An agent loose in your checkout is risky.** A failed or interrupted run
  leaves your working tree dirty.
- **One slow repo blocks the rest.** A slow CI occupies every slot, so you end
  up running one daemon per repository.

## What it does

- **Plan only when it helps.** With the default `mode: auto` an issue goes
  straight to implementation; the agent triages it and keeps the plan only when
  the request is too vague to start or someone explicitly asks to plan first. In
  `auto`, an `enhancement` label always gets a plan comment you approve; `mode:
  plan` always plans and `mode: build` always implements. Issues labelled `bug`
  always skip the plan: reproduce, fix, add a regression test.
- **One worktree per issue.** Its own branch and bot-authored commits, so your
  working clone is never touched; a restart resumes it.
- **Cleans up after itself.** Finishing or cancelling a task removes its
  worktree and its coding-agent sessions; one-off triage, self-review, PR review
  and modify-PR sessions are deleted as soon as they finish. opencode uses its
  `session delete` command; Claude Code, Codex, Pi and Oh My Pi have no delete
  command, so only the recorded session files under their own store are removed.
  Codex starts a thread per stage, so every thread a task created is tracked and
  removed. `state.json` drops the session ids too, so `@agent continue` on a
  finished task starts with fresh context.
- **Verifies and repairs CI itself.** The coding agent writes the commands that
  prove its work (`checks.json`), the daemon runs them and hands failures back;
  a red or stuck PR check goes back to the agent too, and only an exhausted
  budget parks the issue as `blocked`. A task parked by failed checks resumes by
  itself once the PR's checks turn green. A plan or first implementation that a
  network outage interrupted while the agent, a fetch or a listing was running
  is retried automatically after 1, 2, 4 and 8 minutes (five attempts in all);
  a failure after the work already landed (commit, push, PR creation) is not
  replayed from the top. Only when the last attempt fails does it park as
  `blocked`, and the failure notice is posted even if the lifecycle label cannot
  be written. Before a PR opens, a read-only
  self-review of the branch runs in a fresh agent session; findings it raises
  are fixed automatically (one repair round by default, adjustable with
  `selfReviewRounds`), then re-reviewed and announced with a short progress
  comment on the issue — and the PR body says how many rounds ran and what is
  left over.
  A restart also resumes merges interrupted after they enter the `merging` phase
  (once per PR per daemon run), including merges started with 👍.
- **Driven by one comment.** Approve, change a PR, resolve conflicts, merge or
  cancel with a comment or 👍 — on any PR in a watched repo, not only its own.
- **Multi-repo, no cross-blocking.** Each repository has its own agent, model,
  approvers and queues; CI runs on a separate queue and a clean, green merge
  lands on its own lane, so one slow repo or implementation never blocks
  another or a ready merge.
- **Optional scheduled releases.** A repository can opt into publishing GitHub
  releases after its default branch moves: a `feat:` commit bumps the second
  version number, any other commit the third, once a day (or every few days) at
  a configured local time, 09:00 by default. Tags use a `v` prefix by default;
  a repository can opt out and publish bare `1.2.3` tags. Major versions stay a
  manual decision. Off by default and configured per repository.
- **Built-in GitHub login.** No `gh` or wrapper to install: the desktop app and
  dashboard use GitHub Device Flow to log in a bot account, store the token in
  `~/.issuekiller/token` (0600) and refresh it before expiry; a pasted
  token still works as a fallback.
- **One static binary.** Outbound HTTPS only; at runtime it needs `git`, one
  coding-agent CLI and a shell (`/bin/sh`, `cmd` on Windows). Releases ship
  macOS, Linux and Windows builds.

Set `webPort` for the live dashboard: a sticky header with the live counters,
per-repo queues and parallel meters (the PLAN/WORK limits apply per project),
stage progress, PRs, checks, screenshots and the daemon log, with plans rendered
as markdown. The task board keeps its columns on desktop and turns into labelled
cards on narrow screens; the repo overview and console are collapsible cards
that start collapsed, and the task/settings panels are native dialogs with
keyboard focus handling; the drawer's approve button starts the work on the
first click, while cancelling asks for confirmation. The
board follows the system theme or can be pinned to light/dark, the interface
switches between Chinese and English, and the header's icon toolbar links back
to this repository, shows its star count and switches the board between the wide
and narrow layout; tasks can be filtered by project (a keyboard-friendly
dropdown) or free text or hide finished/cancelled work, the console
colours the log by level, and the header counts the tasks waiting for you
(approval, merge, review or unblock), highlighting that number only when it is
above zero. The settings panel has three tabs (login, config, updates)
that show one card at a time. The config tab edits the global defaults (agent,
model, proxy, update mirror, board port, check and self-review repair rounds, and
per-project concurrency),
the updates tab shows the daemon's
version, pid, identity, transport and config path, and per-project values stay
out of the panel: each project has its own settings dialog. A separate
**Projects** page (the 看板/项目 switch in the header, `/projects`) lists every
watched repository instantly, shows whether its scheduled releases are enabled,
and checks the bot account's role in the background, adds or removes a project,
and flags the repositories where the bot lacks Write (no PRs) or Admin (no
webhook), with a direct link to the repository's collaborator settings. A project name opens the repository on
GitHub, and its **Settings** button opens a dialog that edits only that
project: coding agent, model, language and its release schedule, each with a
"follow global" choice that keeps the override out of the config file. Add and
remove keep the config file's existing shape, validate it like the settings
save, and restart the daemon.
The board is a
SvelteKit app in `frontend/` (Tailwind + shadcn-svelte theme); release binaries
embed its build output, and a source build needs
`npm --prefix frontend run build` first.

### Desktop app

No terminal needed: download the desktop bundle from
[Releases](https://github.com/uiautodev/issuekiller/releases) (macOS `.dmg`
or `.app`, Linux tarball, Windows zip) and launch it. The window is the same
dashboard, with a **Settings** panel for the global coding agent, model, proxy
and the release mirror, a **Projects** page that adds and removes repositories
and a settings dialog per project for its agent, model, language and release
schedule, plus a version card that
checks and installs updates. Links open in your default browser, including from
the desktop window. On first run it opens on the settings panel with the
GitHub login on top (use a bot account, not your main account); closing the
window stops the engine, so nothing is left in the background.
Details: [DEPLOY.md](DEPLOY.md#31-desktop-app--optional).

## Install with a coding agent

Give Claude Code, Codex, opencode, Pi, or Oh My Pi this repository and paste this into it:

```text
Deploy issuekiller on this machine by following DEPLOY.md §0–§5 (skip §6
unless I ask for boot persistence). Work autonomously and ask at most one
question, only if a value truly cannot be inferred.

Defaults, use them without confirming:
- repos: the origin remote of this git checkout; if there is none, ask me once
- approver: my GitHub login from `gh api user --jq .login`
- codingAgent: the first of opencode, claude, codex, pi, omp found on PATH
- model: the CLI default (leave it empty)
- proxy: $https_proxy or $ALL_PROXY if set, otherwise none
- binary: ~/.local/bin/issuekiller, config: ~/.config/issuekiller/config.json

Do not create GitHub accounts or tokens. Granting this bot push/admin on the
repos above with my gh is allowed (DEPLOY.md §2). If there is no bot credential
yet, use the built-in GitHub login (desktop/dashboard, token file at
~/.issuekiller/token) or prompt me to log in with a bot account; do not ask
me to install gh-agent.

Finish with the §10 checks and paste the status lines. Do not ask me to confirm
steps you can verify yourself.
```

The agent follows [DEPLOY.md](DEPLOY.md): it installs the binary, writes the
config, runs the smoke test, starts the daemon and reports the status lines. It
stops only when it needs you to log in with the GitHub bot account (the
built-in Device Flow).

**Manual install.** Requirements: Go 1.27+, `git`, one coding-agent CLI, and a
GitHub bot account (log in from the desktop app/dashboard, or set
`GH_AGENT_TOKEN`).

```bash
go build -o bin/issuekiller ./cmd/issuekiller
./bin/issuekiller -init      # wizard: GitHub login, repos, agent, approvers, proxy
./bin/issuekiller            # background daemon
./bin/issuekiller -status    # pid, config, log and state paths
```

Upgrading from `gh-issue-killer`? The first start moves `~/.gh-issue-killer` to
`~/.issuekiller` (the desktop also moves `~/.config/gh-issue-killer` to
`~/.config/issuekiller`), so the token, `state.json` and worktrees carry over.
The old `GHIK_*` variables (`GHIK_OAUTH_CLIENT_ID`, `GHIK_CONFIG`,
`GHIK_ENGINE`) are still read, but a pre-rename build cannot self-update across
the rename: install this release once by hand.

Full deployment, operations, upgrades and troubleshooting:
[DEPLOY.md](DEPLOY.md). Internals, the state machine, queues and the CI gate:
[DEVELOP.md](DEVELOP.md); contributor/agent rules: [AGENTS.md](AGENTS.md).

## Daily use

Open an issue that mentions the bot (or assign it to the bot). Then:

| comment | effect |
| --- | --- |
| `@agent lgtm`, `@agent continue`, `@agent 继续` | approve the plan (or retry after blocked) |
| `@agent 合并`, `@agent merge`, `@agent ship` | squash merge the PR, close issue + PR, clean the worktree |
| `@agent review`, `@agent cr` (on a pull request) | review that PR's diff and post a summary plus inline findings |
| `@agent <instruction>` (on a pull request) | change that PR: the agent edits the branch, runs the checks and pushes to the PR head |
| `@agent apply`, `@agent 应用` (on a pull request) | apply the findings of the latest bot review without running a new one |
| `@agent 合并`, `@agent merge` (on a pull request) | resolve conflicts, run the checks/CI and squash-merge that PR |
| `@agent cancel`, `@agent stop`, `@agent 停止` | abort the current task |
| 👍 on the plan comment | same as `@agent lgtm` |
| 👍 on the PR-announcement comment | same as `@agent 合并` |
| 👍 on the bot's “Review 已提交” comment | apply any findings, run the checks and merge the PR once they pass; a review that approved with nothing to change skips the fix and goes straight to the same check-and-merge gate (a tracked issue that opened that PR is marked done) |
| 👍 on the bot's “Something went wrong” / blocked comment | retry the blocked task (same as `@agent continue`) |

A new pull request in a watched repo is reviewed **automatically** (on by
default): every new head gets the same review with inline findings, while
drafts and the bot's own PRs are left alone. Requesting the bot as a reviewer
with GitHub's “Request a review” (by an approver) runs the same review on the
current head, even one that was already reviewed.
When the review findings are accepted with 👍, the bot fixes the PR, reruns the
checks and merges it in one go; if the review already approved the PR with
nothing to change, the 👍 skips the fix and runs the checks and merge directly.
The PR carries `agent:awaiting-approval` while it waits for that 👍 and
`agent:working` while it runs, so the labels show the state on the PR itself. A
repo that only wants the manual
command sets `"autoReview": false`; a failed review is retried by a new push or
`@agent review`, not by the poller. Reviews appear on the dashboard as their own
tasks (reviewing / reviewed / failed) with the PR title and link, next to the
issue tasks; a reviewed PR counts as waiting for you, because the review asks
for the 👍 that fixes and merges it, and its row leaves the board once the PR is
merged or closed. While that accepted fix is queued or running the row shows as
“Applying review” — running work, not another decision for you. A failed review
follows the hide-finished toggle.

Every review also runs a deterministic security scan on the diff before the
agent starts. A clean PR keeps the normal review and the project's tests. A diff
that matches a rule is not executed at all: the review is built statically, so
the PR's tests and scripts never run. A malicious match (reading credentials or
`~/.issuekiller`, piping a download into a shell, install hooks, CI permission
escalation, edits to the agent's own prompts) gets the `agent:security-risk`
label, a warning in the review and a dedicated dashboard row (**Security
risk**); its automatic fix and merge are refused until a maintainer clears the
label and re-reviews it. A suspicious-but-not-decisive match only adds a
warning banner and the normal 👍 flow continues. An approver's own PR, or a
pass an approver explicitly requested, skips the scan and the agent's security
verdict: their changes are reviewed like any other PR, so a legitimate workflow
edit still gets a real review.

Every accepted 👍 gets an 👀 reaction immediately, so you can see the daemon
picked it up while the work is still running.

Commands must come from an approver and mention the agent. Quoted lines are
ignored when parsing, so a quote-reply that ends in a command works; quote replies
with prose also reach the plan/PR feedback routes without a fresh mention.
The bot also answers approver comments that @ the agent and are not commands:
a bare mention is acknowledged, a question on a blocked task is answered with
the failure reason, substantive notes are filed for the retry, and thanks or
confirmation chatter gets the retry hint instead of silence.
@-mentions from anyone else only get an 👀 acknowledgment, never an action.
Approval words, status labels and review rules live in [DEPLOY.md](DEPLOY.md)
and [DEVELOP.md](DEVELOP.md).

## Configuration

```bash
./bin/issuekiller -init      # wizard: GitHub login, repos, agent, approvers, proxy
```

`-init` writes the config for you; a hand-written JSON uses the same `repos` /
`codingAgent` / `approvers` / `proxy` keys. Full reference (`language`, `mode`,
`autoReview`, `webPort`, `updateProxy`, per-repo overrides including the
opt-in `release` schedule, live reload):
[DEPLOY.md](DEPLOY.md#41-configuration-reference). With `selfUpdate` on, the
daemon installs new releases itself (checksums verified, `updateProxy` mirror
when github.com is unreachable); the dashboard can also check and install on
demand.

## Development

```bash
go test ./...
go build -o bin/issuekiller ./cmd/issuekiller
```

Internals and releases (a `v*` tag drives the workflow) are in
[DEVELOP.md](DEVELOP.md); contributor rules are in [AGENTS.md](AGENTS.md). The
repository vendors GoogleChrome's `modern-web-guidance` skill under
`.agents/skills/`; search it before changing the dashboard's CSS, layout, tables
or dialogs.

## Contributors

Found a bug or have an idea? [Open an issue](https://github.com/uiautodev/issuekiller/issues/new)
or send a pull request — the contributor rules are in [AGENTS.md](AGENTS.md).
Thanks to everyone who has contributed!

<a href="https://github.com/uiautodev/issuekiller/graphs/contributors">
  <img src="https://contrib.rocks/image?repo=uiautodev/issuekiller" alt="Contributors of issuekiller" />
</a>

## License
[MIT](LICENSE)
