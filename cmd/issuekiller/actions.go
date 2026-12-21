package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type AppContext struct {
	Cfg      *Config
	Repo     RepoConfig
	RepoInfo RepoInfo
	Local    *LocalRepo
	Identity User
	Proxy    *Proxy
	GH       *GH
	Store    *Store
	Log      *Logger
	// AgentLogin is the login of the bot account running the daemon.
	AgentLogin string
	// EnqueueCI schedules the post-push CI wait on the router's CI queue so the
	// implementation slot is released immediately. Nil when there is no router
	// (tests).
	EnqueueCI func(number int)
	// EnqueueCleanup schedules a finished issue's session/worktree cleanup on
	// its own queue, after any active work or CI job for that issue.
	EnqueueCleanup func(number int)
}

// Env rebuilds the child-process environment with the current token. The bot
// token rotates (GH refreshes it on 401), so an environment captured at
// startup would authenticate git and gh with an expired token. GH is the only
// source in production; a context without a client (tests) gets no token
// rather than a snapshot that could go stale.
func (a *AppContext) envWithToken() ([]string, string) {
	token := ""
	if a.GH != nil {
		token = a.GH.currentToken()
	}
	overrides := goProxyEnv(a.Proxy)
	overrides["GH_TOKEN"] = token
	overrides["GITHUB_TOKEN"] = token
	return mergeEnv(buildGitEnv(a.Proxy, token, a.Identity), overrides), token
}

func (a *AppContext) Env() []string {
	env, _ := a.envWithToken()
	return env
}

func (a *AppContext) refreshToken(ctx context.Context, failed string) bool {
	if a.GH == nil {
		return false
	}
	token, err := a.GH.refreshAfterUnauthorized(ctx, failed)
	if err != nil {
		live := a.GH.currentToken()
		if live != "" && live != failed {
			return true
		}
		if a.Log != nil {
			a.Log.Warn("git token refresh failed: %v", err)
		}
		return false
	}
	return token != "" && token != failed
}

// projectURL is shown on plan comments so readers can find the project.
const projectURL = "https://github.com/uiautodev/issuekiller"

type Trigger struct {
	Type        string
	IssueNumber int
	CommentID   int64
	CommentBody string
	Sender      string
	Key         string
	DeliveryID  string
	// Reprocess allows an edited comment that already ran to run again, so
	// adding the mention after the fact still reaches the agent.
	Reprocess bool
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(gho|ghp|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]{15,}`),
}

func sanitize(text string) string {
	out := text
	for _, pattern := range secretPatterns {
		out = pattern.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

// trimToPlan drops any narration printed before the plan itself. The plan
// starts at the first Markdown heading, even when the agent glued it to the end
// of a sentence ("...build the plan.## 问题分析"); without a heading the text is
// kept as is.
func trimToPlan(text string) string {
	trimmed := strings.TrimSpace(text)
	lines := strings.Split(trimmed, "\n")
	for i, line := range lines {
		if isMarkdownHeading(line) {
			if i == 0 {
				break
			}
			return strings.TrimSpace(strings.Join(lines[i:], "\n"))
		}
		if heading, ok := midLineHeading(line); ok {
			return strings.TrimSpace(strings.Join(append([]string{heading}, lines[i+1:]...), "\n"))
		}
	}
	return trimmed
}

var midLineHeadingRe = regexp.MustCompile(`[.。:：!?！？]\s*(#{1,3}[ \t])`)

func midLineHeading(line string) (string, bool) {
	match := midLineHeadingRe.FindStringSubmatchIndex(line)
	if match == nil {
		return "", false
	}
	candidate := line[match[2]:]
	if !isMarkdownHeading(candidate) {
		return "", false
	}
	return strings.TrimSpace(candidate), true
}

func isMarkdownHeading(line string) bool {
	line = strings.TrimSpace(line)
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level < 1 || level > 3 {
		return false
	}
	return level == len(line) || line[level] == ' '
}

func stripFences(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") && strings.HasSuffix(trimmed, "```") {
		lines := strings.Split(trimmed, "\n")
		if len(lines) >= 3 {
			return strings.TrimSpace(strings.Join(lines[1:len(lines)-1], "\n"))
		}
	}
	return trimmed
}

func commentsBlock(comments []Comment) string {
	if len(comments) == 0 {
		return "(no comments)"
	}
	parts := make([]string, 0, len(comments))
	for _, comment := range comments {
		parts = append(parts, fmt.Sprintf("--- @%s at %s:\n%s", comment.User.Login, comment.CreatedAt.Format(time.RFC3339), comment.Body))
	}
	return strings.Join(parts, "\n\n")
}

func issueMeta(issue Issue) *IssueMeta {
	labels := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		labels = append(labels, label.Name)
	}
	return &IssueMeta{
		Number: issue.Number,
		Title:  issue.Title,
		Body:   issue.Body,
		Author: issue.User.Login,
		URL:    issue.HTMLURL,
		Labels: labels,
	}
}

// rememberPRMeta stores the PR title/body so scaffolding language detection has
// a sample even for pull requests that never went through planning.
func rememberPRMeta(app *AppContext, pr PullRequest) {
	if app.Store == nil {
		return
	}
	app.Store.SetPRMeta(app.Repo.FullName, pr.Number, &IssueMeta{
		Number: pr.Number,
		Title:  pr.Title,
		Body:   pr.Body,
		Author: pr.User.Login,
		URL:    pr.HTMLURL,
	})
}

// promptLanguage is the language the coding agent writes in. The default,
// "auto", keeps the issue's or pull request's own language, which the agent can
// read from the prompt.
func promptLanguage(app *AppContext) string {
	lang := strings.TrimSpace(app.Repo.Language)
	if lang == "" && app.Cfg != nil {
		lang = strings.TrimSpace(app.Cfg.Language)
	}
	if lang == "" || strings.EqualFold(lang, "auto") {
		return "the same language as the issue or pull request"
	}
	return lang
}

func runDirFor(ctx *AppContext, issueNumber int) string {
	dir := filepath.Join(runsDir(), fmt.Sprintf("%s-%s", ctx.Repo.Owner, ctx.Repo.Name), fmt.Sprintf("issue-%d", issueNumber))
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// trackSession records the session a task is using and keeps the previous ones
// in SessionIDs. codex starts a fresh thread for every stage and fix round, so
// the latest id alone would leave the earlier threads behind at cleanup.
func trackSession(st *IssueState, sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	if current := strings.TrimSpace(st.SessionID); current != "" && current != sessionID {
		st.SessionIDs = appendUniqueString(st.SessionIDs, current)
	}
	st.SessionIDs = appendUniqueString(st.SessionIDs, sessionID)
	st.SessionID = sessionID
}

func appendUniqueString(list []string, value string) []string {
	for _, item := range list {
		if item == value {
			return list
		}
	}
	return append(list, value)
}

// rememberIssueSession stores a session produced by a run so a later cleanup
// can delete it even after a newer session replaced it.
func rememberIssueSession(app *AppContext, number int, sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(st *IssueState) {
		trackSession(st, sessionID)
	})
}

// cleanSessions deletes every distinct id under one cleanup deadline. Runners
// with SessionBatchCleaner walk each file store once for the whole set instead
// of once per thread (codex can have dozens).
func cleanSessions(ctx context.Context, app *AppContext, ids []string) {
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return
	}
	runner, err := runnerFor(app.Repo.CodingAgent)
	if err != nil {
		if app.Log != nil {
			app.Log.Debug("session cleanup: %v; leaving %d session(s)", err, len(unique))
		}
		return
	}
	// One budget for the whole cleanup, not one per id: the file runners check
	// it during their walk and opencode's child process cannot exceed it.
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanTimeout)
	defer cancel()

	cleaner, ok := runner.(SessionCleaner)
	if !ok {
		if app.Log != nil {
			app.Log.Debug("session cleanup: %s has no session cleaner; leaving %d session(s)", app.Repo.CodingAgent, len(unique))
		}
		return
	}
	var errs []error
	if batch, ok := runner.(SessionBatchCleaner); ok {
		if err := batch.CleanSessions(cleanCtx, unique); err != nil {
			errs = append(errs, err)
		}
	} else {
		for _, id := range unique {
			if err := cleaner.CleanSession(cleanCtx, id); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, err))
			}
		}
	}
	if len(errs) > 0 {
		if app.Log != nil {
			app.Log.Warn("session cleanup for %s failed (%d session(s)): %v", app.Repo.CodingAgent, len(unique), errors.Join(errs...))
		}
		return
	}
	if app.Log != nil {
		app.Log.Debug("session cleanup: removed %d %s session(s)", len(unique), app.Repo.CodingAgent)
	}
}

// cleanIssueSessions snapshots the ids and clears them in one store update, so a
// concurrent stage cannot add an id between the read and the clear and have it
// erased without being deleted. The snapshot is then cleaned outside the lock.
func cleanIssueSessions(ctx context.Context, app *AppContext, number int) {
	var ids []string
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		ids = append(ids, state.SessionIDs...)
		if state.SessionID != "" {
			ids = append(ids, state.SessionID)
		}
		state.SessionID = ""
		state.SessionIDs = nil
	})
	cleanSessions(ctx, app, ids)
}

// cleanReplacedSession removes a failed run's id only when it is not the id the
// task still references; an agent that resumed the stored session must keep it
// for `@agent continue`.
func cleanReplacedSession(ctx context.Context, app *AppContext, kept, sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || sessionID == strings.TrimSpace(kept) {
		return
	}
	cleanSession(ctx, app, sessionID)
}

// finishIssueCleanup deletes a finished task's sessions and removes its
// worktree. Callers must not run it while an agent still owns that worktree:
// finishMergedPR hands it to the cleanup queue, and the terminal issue paths
// only run after the router cancelled and waited for those jobs.
func finishIssueCleanup(ctx context.Context, app *AppContext, number int) {
	cleanIssueSessions(ctx, app, number)
	st := app.Store.Issue(app.Repo.FullName, number)
	if st.Worktree != "" {
		removeWorktree(ctx, app.Local, st.Worktree, true)
		deleteLocalBranch(ctx, app.Local, st.Branch)
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Worktree = ""
		state.Branch = ""
	})
}

func react(ctx context.Context, app *AppContext, trigger Trigger, content string) {
	if trigger.CommentID > 0 {
		_ = app.GH.ReactComment(ctx, app.Repo.FullName, trigger.CommentID, content)
		return
	}
	if trigger.IssueNumber > 0 {
		_ = app.GH.ReactIssue(ctx, app.Repo.FullName, trigger.IssueNumber, content)
	}
}

func bugInstructions(issue Issue) string {
	if !hasLabel(issue, bugLabel) {
		return ""
	}
	return `This issue is labelled "bug" and has no approved plan. Work in this order:
1. Reproduce the reported bug from the issue and comments. If it cannot be
   reproduced, do NOT change code: write result.json with
   {"abort": true, "summary": "<what you tried and what you saw>"} and stop.
2. If it reproduces, implement the smallest fix and add a regression test that
   fails before and passes after.
3. Run the checks; the harness repeats failing checks up to maxFixRounds.`
}

func doPlan(ctx context.Context, app *AppContext, trigger Trigger, issue Issue) {
	number := issue.Number
	if issueCancelled(app, number) {
		return
	}
	app.Log.Info("plan start for %s#%d", app.Repo.FullName, number)
	react(ctx, app, trigger, "eyes")
	app.Store.UpdateIssue(app.Repo.FullName, number, func(st *IssueState) {
		st.Phase = "planning"
		st.Issue = issueMeta(issue)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)

	comments, err := app.GH.ListComments(ctx, app.Repo.FullName, number)
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("list comments: %w", err))
		return
	}
	prompt, err := renderPrompt("plan", map[string]string{
		"REPO":     app.Repo.FullName,
		"NUMBER":   itoa(number),
		"TITLE":    issue.Title,
		"BODY":     firstNonEmpty(issue.Body, "(no description)"),
		"COMMENTS": commentsBlock(comments),
		"LANGUAGE": promptLanguage(app),
	})
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}

	if err := fetchBase(ctx, app.Local); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("fetch base: %w", err))
		return
	}
	planDir, err := createDetachedWorktree(ctx, app.Local, fmt.Sprintf("%s-%d-%s", app.Repo.Name, number, shortID(trigger.Key)))
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("create plan worktree: %w", err))
		return
	}
	defer removeWorktree(ctx, app.Local, planDir, true)

	runDir := runDirFor(app, number)
	runner, err := newCodingRunner(app.Repo.CodingAgent)
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:     planDir,
		Prompt:  prompt,
		Model:   app.Repo.Model,
		RunDir:  runDir,
		Env:     app.Env(),
		Timeout: app.Cfg.PlanTimeout,
		LogFile: filepath.Join(runDir, fmt.Sprintf("plan-%s.log", app.Repo.CodingAgent)),
		Log:     app.Log,
	})
	if err != nil {
		cleanSession(ctx, app, result.SessionID)
		blockIssue(ctx, app, number, fmt.Errorf("plan failed: %w", err))
		return
	}
	app.Log.Debug("plan result: session=%s chars=%d", firstNonEmpty(result.SessionID, "(none)"), len(result.Text))
	plan := trimToPlan(stripFences(result.Text))
	if len(plan) < 40 {
		cleanSession(ctx, app, result.SessionID)
		blockIssue(ctx, app, number, fmt.Errorf("plan is empty"))
		return
	}
	if lines := len(strings.Split(plan, "\n")); lines > 40 || len(plan) > 3000 {
		app.Log.Warn("plan for %s#%d is long (%d lines, %d chars); prompts/plan.md may need tightening", app.Repo.FullName, number, lines, len(plan))
	}
	if len(plan) > 55000 {
		plan = plan[:55000] + "\n\n" + app.text(number, "plan.truncated")
	}
	if issueCancelled(app, number) {
		cleanSession(ctx, app, result.SessionID)
		app.Log.Debug("skip plan comment for cancelled %s#%d", app.Repo.FullName, number)
		return
	}

	body := strings.Join([]string{
		app.text(number, "plan.title"),
		"",
		plan,
		"",
		"---",
		fmt.Sprintf(app.text(number, "plan.footer"), projectURL, app.AgentLogin, app.AgentLogin),
	}, "\n")
	posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, body)
	if err != nil {
		cleanSession(ctx, app, result.SessionID)
		blockIssue(ctx, app, number, fmt.Errorf("post plan: %w", err))
		return
	}

	lastComment := int64(0)
	if len(comments) > 0 {
		lastComment = comments[len(comments)-1].ID
	}
	if posted.ID > lastComment {
		lastComment = posted.ID
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(st *IssueState) {
		st.Phase = "awaiting_approval"
		st.ExtraNotes = ""
		st.Plan = plan
		st.PlanCommentID = posted.ID
		st.PRCommentID = 0
		trackSession(st, result.SessionID)
		st.LastCommentID = lastComment
		clearNetworkRetry(st)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
	app.Log.Info("plan posted for %s#%d (comment %d)", app.Repo.FullName, number, posted.ID)
}

// Triage answers are the only words the auto mode accepts.
const (
	triagePlan  = "plan"
	triageBuild = "build"
)

// planFirstRe matches an explicit request to plan before coding. Only human
// comments are checked: the triage prompt already weighs the issue body, and
// matching the body would also catch phrases like "no need to plan first".
var planFirstRe = regexp.MustCompile(`(?i)(先\s*(做|出|写|给|看|过)?\s*(一个|一份|个)?\s*(计划|规划|方案|plan)|(计划|方案)\s*先行|plan\s+(first|before\s+(code|coding|implementing))|first\s+(?:\w+\s+){0,3}plan)`)

// explicitPlanRequest reports whether a human comment asks for a plan first.
// It keeps auto mode deterministic when the requester already said what they
// want instead of spending an agent run on triage. The triage runs otherwise:
// only an explicit request or a too-vague issue keeps the plan.
func explicitPlanRequest(comments []Comment) bool {
	for _, comment := range comments {
		if isAgentComment(comment.Body) {
			continue
		}
		if planFirstRe.MatchString(comment.Body) {
			return true
		}
	}
	return false
}

// parseTriageVerdict normalizes the agent's answer. The prompt demands one word
// on the first line; Markdown decoration and trailing punctuation are tolerated
// so a chatty reply still routes, while anything unexpected stays unknown and
// builds directly.
func parseTriageVerdict(text string) (string, bool) {
	for _, line := range strings.Split(stripFences(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.ToLower(strings.Trim(line, "`*_#>-.:：。!！ \t"))
		switch line {
		case triagePlan:
			return triagePlan, true
		case triageBuild:
			return triageBuild, true
		}
		return "", false
	}
	return "", false
}

// shouldBuildDirectly runs the read-only auto-mode triage: true means the issue
// is clear enough to implement without a plan comment, with a short reason for
// the log. Only a triage that explicitly answers `plan` (or a human comment
// asking to plan first) keeps the approval gate. A failed or unreadable triage
// builds directly, but a failure to read the comments keeps the plan: without
// them an explicit "plan first" request could be missed.
func shouldBuildDirectly(ctx context.Context, app *AppContext, trigger Trigger, issue Issue) (bool, string) {
	number := issue.Number
	if issueCancelled(app, number) {
		return false, ""
	}
	comments, err := app.GH.ListComments(ctx, app.Repo.FullName, number)
	if err != nil {
		app.Log.Warn("triage %s#%d: list comments: %v; planning to keep an explicit request", app.Repo.FullName, number, err)
		return false, ""
	}
	if explicitPlanRequest(comments) {
		app.Log.Info("triage %s#%d: a comment asks for a plan first", app.Repo.FullName, number)
		return false, ""
	}
	prompt, err := renderPrompt("triage", map[string]string{
		"REPO":     app.Repo.FullName,
		"NUMBER":   itoa(number),
		"TITLE":    issue.Title,
		"BODY":     firstNonEmpty(issue.Body, "(no description)"),
		"COMMENTS": commentsBlock(comments),
	})
	if err != nil {
		app.Log.Warn("triage %s#%d: render prompt: %v; building directly", app.Repo.FullName, number, err)
		return true, "triage could not run"
	}
	if err := fetchBase(ctx, app.Local); err != nil {
		app.Log.Warn("triage %s#%d: fetch base: %v; building directly", app.Repo.FullName, number, err)
		return true, "triage could not run"
	}
	dir, err := createDetachedWorktree(ctx, app.Local, fmt.Sprintf("%s-%d-%s", app.Repo.Name, number, shortID(trigger.Key)))
	if err != nil {
		app.Log.Warn("triage %s#%d: create worktree: %v; building directly", app.Repo.FullName, number, err)
		return true, "triage could not run"
	}
	defer removeWorktree(ctx, app.Local, dir, true)

	runDir := runDirFor(app, number)
	runner, err := runnerFor(app.Repo.CodingAgent)
	if err != nil {
		app.Log.Warn("triage %s#%d: %v; building directly", app.Repo.FullName, number, err)
		return true, "triage could not run"
	}
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:     dir,
		Prompt:  prompt,
		Model:   app.Repo.Model,
		RunDir:  runDir,
		Env:     app.Env(),
		Timeout: app.Cfg.PlanTimeout,
		LogFile: filepath.Join(runDir, fmt.Sprintf("triage-%s.log", app.Repo.CodingAgent)),
		Log:     app.Log,
	})
	// Triage never runs again: remove its session even when the verdict failed.
	cleanSession(ctx, app, result.SessionID)
	if err != nil {
		app.Log.Warn("triage %s#%d failed: %v; building directly", app.Repo.FullName, number, err)
		return true, "triage failed"
	}
	verdict, ok := parseTriageVerdict(result.Text)
	if !ok {
		app.Log.Warn("triage %s#%d: unreadable answer %q; building directly", app.Repo.FullName, number, sanitize(tailString(result.Text, 2)))
		return true, "triage answer unreadable"
	}
	app.Log.Info("triage %s#%d: %s", app.Repo.FullName, number, verdict)
	if verdict == triageBuild {
		return true, "triage chose build"
	}
	return false, ""
}

func runChecksWithFixes(ctx context.Context, app *AppContext, runner CodingRunner, sessionID, worktree, runDir string, onSession func(string)) ([]CheckResult, bool) {
	checks := loadChecks(worktree, runDir, app.Log)
	checkResults, ok := runChecks(ctx, checks, worktree, runDir, app.Env(), app.Log)
	for attempt := 1; !ok && attempt <= app.Cfg.MaxFixRounds; attempt++ {
		app.Log.Warn("checks failed, fix round %d/%d", attempt, app.Cfg.MaxFixRounds)
		failures := make([]string, 0)
		for _, item := range checkResults {
			if item.OK {
				continue
			}
			failures = append(failures, fmt.Sprintf("### %s (exit %d)\n```\n%s\n```", item.Name, item.Code, tailString(item.OutputTail, 40)))
		}
		fixPrompt, promptErr := renderPrompt("fix", map[string]string{
			"RUN_DIR":      runDir,
			"ATTEMPT":      itoa(attempt),
			"MAX_ATTEMPTS": itoa(app.Cfg.MaxFixRounds),
			"FAILURES":     strings.Join(failures, "\n\n"),
			"WORKTREE":     worktree,
		})
		if promptErr != nil {
			app.Log.Warn("render fix prompt: %v", promptErr)
			break
		}
		result, runErr := runner.Run(ctx, RunnerOptions{
			Cwd:       worktree,
			Prompt:    fixPrompt,
			SessionID: sessionID,
			Model:     app.Repo.Model,
			RunDir:    runDir,
			Env:       app.Env(),
			Timeout:   app.Cfg.ImplementTimeout,
			LogFile:   filepath.Join(runDir, fmt.Sprintf("fix-%d-%s.log", attempt, app.Repo.CodingAgent)),
			Log:       app.Log,
		})
		// codex returns a new thread id per run; keep the latest for the next
		// round and report every id so cleanup can delete them all.
		sessionID = firstNonEmpty(result.SessionID, sessionID)
		if onSession != nil {
			onSession(result.SessionID)
		}
		if runErr != nil {
			app.Log.Error("fix round %d failed: %v", attempt, runErr)
		}
		checks = loadChecks(worktree, runDir, app.Log)
		checkResults, ok = runChecks(ctx, checks, worktree, runDir, app.Env(), app.Log)
	}
	return checkResults, ok
}

func reportCheckFailures(ctx context.Context, app *AppContext, number int, worktree string, checkResults []CheckResult) {
	var details []string
	for _, item := range checkResults {
		if item.OK {
			continue
		}
		details = append(details, fmt.Sprintf("<details><summary>%s</summary>\n\n```\n%s\n```\n</details>", item.Name, sanitize(tailString(item.OutputTail, 40))))
	}
	body := strings.Join([]string{
		app.text(number, "checks_failed.title"),
		"",
		checksSummary(app.language(number), checkResults),
		"",
		strings.Join(details, "\n"),
		"",
		fmt.Sprintf(app.text(number, "checks_failed.hint"), worktree, app.AgentLogin),
	}, "\n")
	postStatusComment(ctx, app, number, body)
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "blocked"
		state.BlockedReason = "checks failed"
		state.BlockedByCI = false
		state.Checks = checkResults
		clearNetworkRetry(state)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
}

func doRevise(ctx context.Context, app *AppContext, trigger Trigger, issue Issue, st IssueState) {
	number := issue.Number
	if issueCancelled(app, number) {
		return
	}
	if st.PRNumber == 0 || st.Branch == "" {
		blockIssue(ctx, app, number, fmt.Errorf("cannot apply feedback without an open PR"))
		return
	}
	worktree := st.Worktree
	if worktree == "" {
		blockIssue(ctx, app, number, fmt.Errorf("no worktree for feedback; reply @%s continue to restart", app.AgentLogin))
		return
	}
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("worktree %s is gone: %w", worktree, err))
		return
	}
	// The PR review flow may have pushed a fix to this branch since the
	// worktree was created; build on the current head instead of failing the
	// push at the end. The per-PR lock keeps the two from running at once.
	if err := syncWorktreeBranch(ctx, worktree, app.Local.HTTPSURL, app.Local.gitEnvWithToken, app.Local.refreshToken, st.Branch); err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	app.Log.Info("revise start for %s#%d (PR %d)", app.Repo.FullName, number, st.PRNumber)
	react(ctx, app, trigger, "rocket")
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "implementing"
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)

	runDir := runDirFor(app, number)
	_ = os.MkdirAll(filepath.Join(runDir, "screenshots"), 0o755)
	prompt, err := renderPrompt("revise", map[string]string{
		"REPO":     app.Repo.FullName,
		"WORKTREE": worktree,
		"RUN_DIR":  runDir,
		"NUMBER":   itoa(number),
		"TITLE":    issue.Title,
		"BODY":     firstNonEmpty(issue.Body, "(no description)"),
		"PLAN":     firstNonEmpty(st.Plan, "(missing plan)"),
		"PR":       fmt.Sprintf("#%d %s", st.PRNumber, st.PRURL),
		"FEEDBACK": firstNonEmpty(strings.TrimSpace(trigger.CommentBody), "(no text)"),
		"LANGUAGE": promptLanguage(app),
	})
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	runner, err := newCodingRunner(app.Repo.CodingAgent)
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:       worktree,
		Prompt:    prompt,
		SessionID: st.SessionID,
		Model:     app.Repo.Model,
		RunDir:    runDir,
		Env:       app.Env(),
		Timeout:   app.Cfg.ImplementTimeout,
		LogFile:   filepath.Join(runDir, fmt.Sprintf("revise-%s.log", app.Repo.CodingAgent)),
		Log:       app.Log,
	})
	if err != nil {
		cleanReplacedSession(ctx, app, st.SessionID, result.SessionID)
		blockIssue(ctx, app, number, fmt.Errorf("revision failed: %w", err))
		return
	}
	sessionID := firstNonEmpty(result.SessionID, st.SessionID)
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		trackSession(state, sessionID)
	})

	if early := loadManifest(runDir); early.Abort {
		summary := firstNonEmpty(strings.TrimSpace(early.Summary), "could not reproduce the reported bug")
		app.Log.Info("implementation aborted for %s#%d: %s", app.Repo.FullName, number, summary)
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.Phase = "blocked"
			state.BlockedReason = "bug not reproduced: " + summary
			state.BlockedByCI = false
			clearNetworkRetry(state)
		})
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			app.text(number, "bug.abort.title"),
			"",
			summary,
			"",
			fmt.Sprintf(app.text(number, "bug.abort.hint"), app.AgentLogin, app.AgentLogin),
		}, "\n"))
		return
	}

	checkResults, ok := runChecksWithFixes(ctx, app, runner, sessionID, worktree, runDir, func(id string) {
		rememberIssueSession(app, number, id)
	})
	if !ok {
		reportCheckFailures(ctx, app, number, worktree, checkResults)
		return
	}
	if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("chore: apply feedback for #%d", number)); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("commit: %w", err))
		return
	}
	if issueCancelled(app, number) {
		return
	}
	if err := pushBranch(ctx, worktree, app.Local, st.Branch); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("push: %w", err))
		return
	}

	manifest := loadManifest(runDir)
	var shots []Shot
	if manifest.UIChanged != nil && *manifest.UIChanged {
		shots = collectScreenshots(ctx, app, number, runDir, manifest)
	}
	ciEnabled := app.GH.HasWorkflows(ctx, app.Repo.FullName)
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "pr_open"
		state.Checks = checkResults
		// The new head needs its own invitation; the previous one is stale.
		state.MergePromptPending = false
		if len(shots) > 0 {
			state.Screenshots = shots
		}
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, agentLabelForPRPush(app, ciEnabled))

	body := []string{
		fmt.Sprintf(app.text(number, "revise.title"), st.PRURL),
		"",
		firstNonEmpty(manifest.Summary, app.text(number, "revise.default_summary")),
		"",
		checksSummary(app.language(number), checkResults),
	}
	if shotsMD := screenshotsMarkdown(shots); shotsMD != "" {
		body = append(body, "", app.text(number, "common.screenshots"), "", shotsMD)
	}
	if ciEnabled {
		body = append(body, "", app.text(number, "common.ci_running"))
	} else {
		body = append(body, "", mergePrompt(app, number))
	}
	if posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join(body, "\n")); err == nil {
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.PRCommentID = posted.ID
		})
	} else {
		app.Log.Warn("post revision comment: %v", err)
	}
	app.Log.Info("revision pushed for %s#%d (PR %d)", app.Repo.FullName, number, st.PRNumber)
	if ciEnabled && app.EnqueueCI != nil {
		app.Log.Info("queued CI settle for %s#%d", app.Repo.FullName, number)
		app.EnqueueCI(number)
	}
}

type reviewFinding struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

type reviewResult struct {
	Verdict  string          `json:"verdict"`
	Summary  string          `json:"summary"`
	Findings []reviewFinding `json:"comments"`
	// Security is the agent's independent risk assessment. The deterministic
	// scan is merged into it before the review is posted.
	Security *securityScan `json:"security,omitempty"`
}

func runDirForPR(app *AppContext, prNumber int) string {
	dir := filepath.Join(runsDir(), fmt.Sprintf("%s-%s", app.Repo.Owner, app.Repo.Name), fmt.Sprintf("pr-%d", prNumber))
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// doReviewPR reviews a pull request in a detached worktree and posts the result
// as a GitHub review. It never touches the PR branch, so it works for anyone's
// PR, not only the ones this daemon opened.
func doReviewPR(ctx context.Context, app *AppContext, trigger Trigger, pr PullRequest) {
	number := pr.Number
	app.Log.Info("review start for %s#%d", app.Repo.FullName, number)
	rememberPRMeta(app, pr)
	succeeded := false
	if app.Store != nil {
		app.Store.SetReviewPhase(app.Repo.FullName, number, "reviewing")
		// Every return before the success marker is a failed review: keep it on
		// the board instead of leaving the row stuck in "reviewing". A PR that
		// was already flagged stays flagged even when this run fails.
		defer func() {
			if !succeeded {
				phase := "reviewfailed"
				if securityRiskBlocked(app.Store, app.Repo.FullName, number) {
					phase = "reviewflagged"
				}
				app.Store.SetReviewPhase(app.Repo.FullName, number, phase)
			}
		}()
	}
	react(ctx, app, trigger, "eyes")
	runDir := runDirForPR(app, number)

	if err := fetchBase(ctx, app.Local); err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch %s: %w", app.Local.Base, err))
		return
	}
	ref, err := fetchPullRequestHead(ctx, app.Local, number)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch PR head: %w", err))
		return
	}
	worktree, err := createDetachedWorktreeAt(ctx, app.Local, fmt.Sprintf("review-%d", number), ref)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("review worktree: %w", err))
		return
	}
	defer removeWorktree(ctx, app.Local, worktree, true)

	// Scan before anything from the PR can execute. A hit skips the agent (and
	// therefore the project's tests) entirely; a clean diff keeps the normal
	// review with its tests, so ordinary PRs are still verified dynamically.
	// An approver's own PR, or a pass an approver explicitly requested, is
	// trusted: the gate and the agent's security verdict are skipped so a
	// legitimate workflow change still gets a real review.
	trusted := reviewSkipsSecurityScan(app, pr, trigger.Sender)
	scan := securityScan{Risk: riskNone}
	var review reviewResult
	if trusted {
		app.Log.Info("review %s#%d: approver-authored or approver-requested; skipping security gate", app.Repo.FullName, number)
	} else {
		scan = scanPullRequest(ctx, app, worktree, number)
	}
	if normalizeRisk(scan.Risk) != riskNone {
		app.Log.Warn("review %s#%d: security scan flagged %s; skipping agent execution", app.Repo.FullName, number, scan.Risk)
		review = staticSecurityReview(app, number, scan)
	} else {
		runner, err := newCodingRunner(app.Repo.CodingAgent)
		if err != nil {
			postReviewFailure(ctx, app, number, err)
			return
		}
		prompt, err := renderPrompt("review", map[string]string{
			"REPO":     app.Repo.FullName,
			"PR":       fmt.Sprintf("#%d %s", number, pr.HTMLURL),
			"NUMBER":   itoa(number),
			"TITLE":    pr.Title,
			"AUTHOR":   firstNonEmpty(pr.User.Login, "unknown"),
			"BODY":     firstNonEmpty(pr.Body, "(no description)"),
			"BASE":     app.Local.Base,
			"BRANCH":   pr.Head.Ref,
			"WORKTREE": worktree,
			"RUN_DIR":  runDir,
			"LANGUAGE": promptLanguage(app),
		})
		if err != nil {
			postReviewFailure(ctx, app, number, err)
			return
		}
		reviewTimeout := app.Cfg.ReviewTimeout
		if reviewTimeout <= 0 {
			reviewTimeout = defaultReviewTimeout
		}
		// The run directory belongs to the PR, not to this run, so a
		// review.json from an earlier pass must not be adopted when this one
		// writes nothing (or dies before it writes).
		clearReviewResult(runDir)
		result, err := runner.Run(ctx, RunnerOptions{
			Cwd:     worktree,
			Prompt:  prompt,
			Model:   app.Repo.Model,
			RunDir:  runDir,
			Env:     app.Env(),
			Timeout: reviewTimeout,
			// The review's last step is a build or test that can stay silent
			// longer than the default stall budget; scale it with the review
			// timeout instead. Non-streaming runners ignore it.
			StallTimeout: reviewTimeout,
			LogFile:      filepath.Join(runDir, fmt.Sprintf("review-%s.log", app.Repo.CodingAgent)),
			Log:          app.Log,
		})
		// The review session is read-only and never resumed; remove it even
		// when the run failed or was killed after writing review.json.
		cleanSession(ctx, app, result.SessionID)
		if err != nil {
			// The kill can land a second after the agent wrote its result,
			// which is exactly what a review looks like: the last step of the
			// budget is a test run, not a paragraph of prose. A complete
			// review.json is worth more than the failure comment, so adopt it.
			if adopted, ok := reviewResultFromKill(runDir, result, err); ok {
				app.Log.Warn("review %s#%d: %v, but the agent finished review.json; posting that review", app.Repo.FullName, number, err)
				review = reviewWithInterruptedNote(app, number, adopted)
			} else {
				postReviewFailure(ctx, app, number, fmt.Errorf("review agent: %w", err))
				return
			}
		} else {
			review = loadReviewResult(runDir, result.Text)
		}
		if trusted {
			review.Security = nil
		} else {
			merged := mergeSecurity(review.Security, scan)
			review.Security = &merged
		}
	}
	security := review.Security
	if security == nil {
		security = &securityScan{Risk: riskNone}
	}
	body := renderReviewBody(app, number, review)

	allowed := map[string]map[int]bool(nil)
	if files, filesErr := app.GH.ListPRFiles(ctx, app.Repo.FullName, number); filesErr != nil {
		app.Log.Warn("review %s#%d: list changed files: %v", app.Repo.FullName, number, filesErr)
	} else {
		allowed = diffRightLines(files)
	}
	inline, rest := inlineReviewComments(review.Findings, allowed)
	var posted Review
	if len(inline) > 0 {
		if created, err := app.GH.CreatePRReview(ctx, app.Repo.FullName, number, pr.Head.SHA, body+findingsFallback(app, number, rest), "COMMENT", inline); err == nil {
			posted = created
			app.Log.Info("review posted for %s#%d with %d inline comments", app.Repo.FullName, number, len(inline))
		} else {
			app.Log.Warn("inline review for %s#%d rejected (%v); posting findings in the body", app.Repo.FullName, number, err)
		}
	}
	if posted.ID == 0 {
		created, err := app.GH.CreatePRReview(ctx, app.Repo.FullName, number, pr.Head.SHA, body+findingsFallback(app, number, review.Findings), "COMMENT", nil)
		if err != nil {
			postReviewFailure(ctx, app, number, fmt.Errorf("post review: %w", err))
			return
		}
		posted = created
		app.Log.Info("review posted for %s#%d", app.Repo.FullName, number)
	}

	if normalizeRisk(security.Risk) == riskMalicious {
		// A malicious PR gets no 👍-to-apply prompt: the fix and merge paths
		// refuse it too, and the label is the visible block on the PR.
		recordReviewedPR(ctx, app, number, posted.ID, false)
		app.Store.SetSecurityRisk(app.Repo.FullName, number, riskMalicious, security.Reasons)
		app.Store.SetReviewPhase(app.Repo.FullName, number, "reviewflagged")
		// Do not leave an awaiting-approval label behind: it invites a 👍 that
		// the fix and merge paths will only refuse.
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
		app.GH.SetSecurityRiskLabel(ctx, app.Repo.FullName, number, true)
		postSecurityAlert(ctx, app, number, *security)
		app.Store.SetReviewedSHA(app.Repo.FullName, number, pr.Head.SHA)
		succeeded = true
		return
	}
	previous := app.Store.Issue(app.Repo.FullName, number).SecurityRisk
	risk := normalizeRisk(security.Risk)
	var reasons []string
	if risk != riskNone {
		reasons = security.Reasons
	}
	app.Store.SetSecurityRisk(app.Repo.FullName, number, risk, reasons)
	if normalizeRisk(previous) == riskMalicious {
		// The fix may have removed the risky code; do not leave a stale block.
		app.GH.SetSecurityRiskLabel(ctx, app.Repo.FullName, number, false)
	}
	recordReviewedPR(ctx, app, number, posted.ID, true)
	// The successful review covers this head; a failed run keeps the SHA
	// recorded at enqueue time so the same head is not retried forever, and a
	// manual `@bot review` remains the way to force a re-run.
	app.Store.SetReviewedSHA(app.Repo.FullName, number, pr.Head.SHA)
	// The prompt carries the thumbs-up, so the PR itself says it is waiting for
	// the approver; the fix job then switches the label to working.
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
	app.Store.SetReviewPhase(app.Repo.FullName, number, "reviewed")
	succeeded = true
}

// recordReviewedPR remembers the review a 👍 applies and posts the comment that
// carries that thumbs-up (GitHub has no reactions on review bodies). A
// security-blocked review passes askApply=false: it must not invite a 👍.
func recordReviewedPR(ctx context.Context, app *AppContext, number int, reviewID int64, askApply bool) {
	commentID := int64(0)
	if askApply {
		body := strings.Join([]string{
			app.text(number, "review.posted.title"),
			"",
			app.text(number, "review.posted.hint"),
		}, "\n")
		if posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, body); err == nil {
			commentID = posted.ID
		} else {
			app.Log.Warn("post review thumbs-up prompt for %s#%d: %v", app.Repo.FullName, number, err)
		}
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		// UpdateIssue creates new entries in phase "new" for issues; a reviewed
		// pull request is not a task, so keep it out of the phase machine.
		state.Phase = ""
		state.ReviewID = reviewID
		state.ReviewCommentID = commentID
	})
}

// reviewInstructions turns a posted review into an edit instruction. A zero
// reviewID falls back to the most recent review by the bot. directMerge is true
// only when the review approved the PR and found nothing to change: the 👍
// accepts the PR itself, so no coding agent needs to run.
func reviewInstructions(ctx context.Context, app *AppContext, pr PullRequest, reviewID int64) (instructions string, directMerge bool, err error) {
	review := Review{ID: reviewID}
	if reviewID != 0 {
		if fetched, err := app.GH.GetReview(ctx, app.Repo.FullName, pr.Number, reviewID); err == nil {
			review = fetched
		}
	}
	if review.ID == 0 {
		reviews, err := app.GH.ListReviews(ctx, app.Repo.FullName, pr.Number)
		if err != nil {
			return "", false, err
		}
		for i := len(reviews) - 1; i >= 0; i-- {
			if strings.EqualFold(reviews[i].User.Login, app.AgentLogin) {
				review = reviews[i]
				break
			}
		}
	}
	if review.ID == 0 {
		return "", false, nil
	}
	comments, err := app.GH.ListReviewComments(ctx, app.Repo.FullName, pr.Number)
	if err != nil {
		app.Log.Warn("apply review %s#%d: list inline comments: %v", app.Repo.FullName, pr.Number, err)
	}

	var out strings.Builder
	out.WriteString("Implement the fixes for the findings in your review of this pull request. Do not restate them: change the code.\n")
	summary := reviewSummary(review.Body)
	if summary != "" {
		out.WriteString("\n" + summary + "\n")
	}
	findings := 0
	for _, comment := range comments {
		if comment.PullRequestReviewID != review.ID {
			continue
		}
		location := comment.Path
		if comment.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, comment.Line)
		}
		out.WriteString(fmt.Sprintf("\n- %s — %s", location, comment.Body))
		findings++
	}
	// An approving review with no inline or fallback findings has nothing to
	// apply; its summary is praise, not an edit instruction. Parsing the
	// rendered body keeps this working for reviews stored before the daemon
	// knew their verdict. A failed comment listing is not proof of a clean
	// review, so it keeps the old modify path.
	if err == nil && postedReviewVerdict(review.Body) == "approve" && findings == 0 && !reviewBodyHasFindings(review.Body) {
		return "", true, nil
	}
	if findings == 0 && summary == "" {
		return "", false, nil
	}
	return out.String(), false, nil
}

// postedReviewVerdict reads the verdict badge renderReviewBody wrote. It scans
// from the end because the authoritative badge is appended after the model's
// free-form summary, which may itself quote or echo a **Verdict:** line. A
// zero verdict means the body was not rendered by this daemon.
func postedReviewVerdict(body string) string {
	lines := strings.Split(body, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "**Verdict:**") {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "**Verdict:**")))
		for _, word := range []string{"approve", "request changes", "comment"} {
			if strings.Contains(value, word) {
				return reviewVerdict(word)
			}
		}
		return ""
	}
	return ""
}

// reviewBodyHasFindings detects the fallback list findingsFallback appends
// when findings could not be attached inline. Check both languages: the
// prompt language can change between posting the review and the 👍.
func reviewBodyHasFindings(body string) bool {
	for _, lang := range []string{"zh", "en"} {
		if strings.Contains(body, scaffoldText(lang, "review.inline_title")) {
			return true
		}
	}
	return false
}

// reviewSummary strips the review wrapper (heading, verdict badge, security
// banner and footer) so only the reviewer's text is handed to the agent.
func reviewSummary(body string) string {
	lines := strings.Split(body, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "### 🤖 Review":
			continue
		case strings.HasPrefix(trimmed, "**Verdict:**"):
			continue
		case strings.HasPrefix(trimmed, "🤖 Generated by"):
			continue
		case strings.HasPrefix(trimmed, "> 🛡️"):
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// loadReviewResult reads review.json, falling back to the agent's final text.
func loadReviewResult(runDir, fallback string) reviewResult {
	result, ok := readReviewResult(runDir, fallback)
	if !ok {
		return reviewResult{Verdict: "comment", Summary: fallback}
	}
	if strings.TrimSpace(result.Summary) == "" {
		result.Summary = fallback
	}
	return result
}

// clearReviewResult removes the previous pass's review.json before a new run:
// the run directory belongs to the PR, not the run, so a stale file must not be
// adopted when this run writes nothing or dies before it writes.
func clearReviewResult(runDir string) {
	_ = os.Remove(filepath.Join(runDir, "review.json"))
}

// reviewResultFromKill recovers the review an agent finished writing just before
// a kill stopped the CLI. Both the stage timeout and the stall watchdog qualify,
// and only a result with a summary counts: a half-written file is not a review.
func reviewResultFromKill(runDir string, result RunnerResult, err error) (reviewResult, bool) {
	if !result.TimedOut && !errors.Is(err, errRunnerStalled) {
		return reviewResult{}, false
	}
	review, ok := readReviewResult(runDir, "")
	if !ok || strings.TrimSpace(review.Summary) == "" {
		return reviewResult{}, false
	}
	return review, true
}

// reviewWithInterruptedNote marks an adopted result: the agent was killed
// before it could finish its final verification, so the posted body must not
// read like a fully checked review.
func reviewWithInterruptedNote(app *AppContext, number int, review reviewResult) reviewResult {
	review.Summary = strings.TrimSpace(review.Summary) + "\n\n" + app.text(number, "review.interrupted_note")
	return review
}

// readReviewResult reads review.json and reports whether it parsed. The
// self-review uses the boolean: a missing file there means "the check did not
// finish", which must not be mistaken for a clean verdict.
func readReviewResult(runDir, fallback string) (reviewResult, bool) {
	var result reviewResult
	if !readJSONIfExists(filepath.Join(runDir, "review.json"), &result) {
		return reviewResult{}, false
	}
	if strings.TrimSpace(result.Summary) == "" {
		result.Summary = fallback
	}
	return result, true
}

// reviewVerdict maps the words a model may use onto the three verdicts.
func reviewVerdict(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "approve", "approved", "lgtm":
		return "approve"
	case "request_changes", "request changes", "request-changes", "changes_requested":
		return "request_changes"
	}
	return "comment"
}

func renderReviewBody(app *AppContext, number int, review reviewResult) string {
	badge := "💬 comment"
	switch reviewVerdict(review.Verdict) {
	case "approve":
		badge = "✅ approve"
	case "request_changes":
		badge = "⚠️ request changes"
	}
	lines := []string{"### 🤖 Review", ""}
	if review.Security != nil && normalizeRisk(review.Security.Risk) != riskNone {
		lines = append(lines, renderSecurityBanner(app, number, *review.Security), "")
		if findings := formatSecurityFindings(review.Security.Findings, 8); findings != "" {
			lines = append(lines, app.text(number, "security.rules_title"), "", findings, "")
		}
		if reasons := formatSecurityReasons(review.Security.Reasons, 5); reasons != "" {
			lines = append(lines, app.text(number, "security.reasons_title"), "", reasons, "")
		}
		if normalizeRisk(review.Security.Risk) == riskMalicious {
			badge = app.text(number, "security.verdict")
		}
	}
	lines = append(lines,
		firstNonEmpty(strings.TrimSpace(review.Summary), app.text(number, "review.empty_summary")),
		"",
		fmt.Sprintf("**Verdict:** %s", badge),
		"",
		fmt.Sprintf(app.text(number, "review.footer"), projectURL, app.AgentLogin),
	)
	return strings.Join(lines, "\n")
}

// diffRightLines maps each changed file to the RIGHT-side line numbers a
// review comment may target. GitHub rejects a review whose comment points at a
// file or line that is not part of the diff ("Path could not be resolved"), so
// callers keep those findings in the review body instead.
func diffRightLines(files []PRFile) map[string]map[int]bool {
	allowed := make(map[string]map[int]bool, len(files))
	for _, file := range files {
		lines := make(map[int]bool)
		for _, line := range strings.Split(file.Patch, "\n") {
			if !strings.HasPrefix(line, "@@") {
				continue
			}
			plus := strings.Index(line, "+")
			if plus < 0 {
				continue
			}
			rest := line[plus+1:]
			end := strings.IndexAny(rest, " @")
			if end < 0 {
				continue
			}
			spec := strings.SplitN(rest[:end], ",", 2)
			start, err := strconv.Atoi(spec[0])
			if err != nil {
				continue
			}
			count := 1
			if len(spec) == 2 {
				if parsed, parseErr := strconv.Atoi(spec[1]); parseErr == nil {
					count = parsed
				}
			}
			for i := 0; i < count; i++ {
				lines[start+i] = true
			}
		}
		allowed[file.Filename] = lines
	}
	return allowed
}

// inlineReviewComments splits findings into those GitHub can attach inline and
// the rest, which belong in the review body.
func inlineReviewComments(findings []reviewFinding, allowed map[string]map[int]bool) ([]PRReviewComment, []reviewFinding) {
	inline := make([]PRReviewComment, 0, len(findings))
	rest := make([]reviewFinding, 0, len(findings))
	for _, finding := range findings {
		path := strings.TrimSpace(finding.Path)
		body := strings.TrimSpace(finding.Body)
		lines, inDiff := allowed[path]
		switch {
		case path == "" || body == "":
			rest = append(rest, finding)
		case !inDiff || !lines[finding.Line]:
			rest = append(rest, finding)
		case len(inline) >= 10:
			rest = append(rest, finding)
		default:
			inline = append(inline, PRReviewComment{Path: path, Line: finding.Line, Side: "RIGHT", Body: body})
		}
	}
	return inline, rest
}

// findingsFallback renders findings in the review body when inline comments
// cannot be attached (for example a line that is not part of the diff).
func findingsFallback(app *AppContext, number int, findings []reviewFinding) string {
	lines := findingLines(findings)
	if len(lines) == 0 {
		return ""
	}
	return "\n\n" + app.text(number, "review.inline_title") + "\n\n" + strings.Join(lines, "\n")
}

// findingLines renders findings as `path:line — body` bullets, dropping empty
// bodies so a malformed entry cannot produce a bare dash.
func findingLines(findings []reviewFinding) []string {
	lines := make([]string, 0, len(findings))
	for _, finding := range findings {
		body := strings.TrimSpace(finding.Body)
		if body == "" {
			continue
		}
		location := strings.TrimSpace(finding.Path)
		if finding.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, finding.Line)
		}
		lines = append(lines, fmt.Sprintf("- `%s` — %s", location, strings.ReplaceAll(body, "\n", " ")))
	}
	return lines
}

func postReviewFailure(ctx context.Context, app *AppContext, prNumber int, err error) {
	app.Log.Error("review for %s#%d failed: %v", app.Repo.FullName, prNumber, err)
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, prNumber,
		fmt.Sprintf("%s\n\n```\n%s\n```\n\n%s",
			app.text(prNumber, "review.failed.title"), sanitize(err.Error()),
			fmt.Sprintf(app.text(prNumber, "review.failed.hint"), app.AgentLogin)))
}

// canPushToPR reports whether the bot may push to the PR's head branch: same
// repository, or a fork whose author allowed edits by maintainers.
func canPushToPR(app *AppContext, pr PullRequest) bool {
	head := strings.TrimSpace(pr.Head.Repo.FullName)
	if head == "" {
		return false
	}
	if strings.EqualFold(head, app.Repo.FullName) {
		return true
	}
	return pr.MaintainerCanModify
}

func prPushURL(app *AppContext, pr PullRequest) string {
	if strings.EqualFold(pr.Head.Repo.FullName, app.Repo.FullName) || pr.Head.Repo.FullName == "" {
		return app.Local.HTTPSURL
	}
	return fmt.Sprintf("https://github.com/%s.git", pr.Head.Repo.FullName)
}

// doModifyPR applies instructions to a pull request and reports whether the
// branch was pushed. autoMerge lands the PR after a successful push: the
// thumbs-up that accepted the review already approved the direction, so the
// maintainer is not asked for a second confirmation. It never force-pushes and
// never opens a second PR.
func doModifyPR(ctx context.Context, app *AppContext, trigger Trigger, pr PullRequest, instructions string, autoMerge bool) bool {
	number := pr.Number
	rememberPRMeta(app, pr)
	if strings.TrimSpace(instructions) == "" {
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number,
			fmt.Sprintf(app.text(number, "modify.empty"), app.AgentLogin))
		return false
	}
	if !canPushToPR(app, pr) {
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			app.text(number, "modify.cannot.title"),
			"",
			fmt.Sprintf(app.text(number, "modify.cannot.body"), firstNonEmpty(pr.Head.Repo.FullName, "(deleted fork)")),
			"",
			app.text(number, "modify.cannot.hint"),
		}, "\n"))
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		return false
	}
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)
	pushed := false
	// Every failure below parks the PR back on the approver: the label is the
	// board's only hint that nothing is running.
	defer func() {
		if !pushed {
			app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		}
	}()
	app.Log.Info("pr modify start for %s#%d", app.Repo.FullName, number)
	react(ctx, app, trigger, "eyes")
	runDir := runDirForPR(app, number)
	_ = os.MkdirAll(filepath.Join(runDir, "screenshots"), 0o755)

	if err := fetchBase(ctx, app.Local); err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch %s: %w", app.Local.Base, err))
		return false
	}
	ref, err := fetchPullRequestHead(ctx, app.Local, number)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch PR head: %w", err))
		return false
	}
	branch := fmt.Sprintf("pr-%d-%s", number, shortID(fmt.Sprintf("%d", time.Now().UnixNano())))
	worktree, err := createWorktreeFromRef(ctx, app.Local, branch, ref)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("worktree: %w", err))
		return false
	}
	defer func() {
		removeWorktree(ctx, app.Local, worktree, true)
		deleteLocalBranch(ctx, app.Local, branch)
	}()

	runner, err := newCodingRunner(app.Repo.CodingAgent)
	if err != nil {
		postReviewFailure(ctx, app, number, err)
		return false
	}
	prompt, err := renderPrompt("modify_pr", map[string]string{
		"REPO":         app.Repo.FullName,
		"PR":           fmt.Sprintf("#%d %s", number, pr.HTMLURL),
		"NUMBER":       itoa(number),
		"TITLE":        pr.Title,
		"BODY":         firstNonEmpty(pr.Body, "(no description)"),
		"BASE":         app.Local.Base,
		"BRANCH":       pr.Head.Ref,
		"HEAD_REPO":    pr.Head.Repo.FullName,
		"WORKTREE":     worktree,
		"RUN_DIR":      runDir,
		"SENDER":       firstNonEmpty(trigger.Sender, "maintainer"),
		"INSTRUCTIONS": instructions,
		"LANGUAGE":     promptLanguage(app),
	})
	if err != nil {
		postReviewFailure(ctx, app, number, err)
		return false
	}
	var sessionIDs []string
	track := func(id string) {
		if strings.TrimSpace(id) != "" {
			sessionIDs = append(sessionIDs, id)
		}
	}
	// The worktree is throwaway: delete the main run and every fix-round
	// session once this function is about to return, on success or failure.
	defer func() { cleanSessions(ctx, app, sessionIDs) }()
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:     worktree,
		Prompt:  prompt,
		Model:   app.Repo.Model,
		RunDir:  runDir,
		Env:     app.Env(),
		Timeout: app.Cfg.ImplementTimeout,
		LogFile: filepath.Join(runDir, fmt.Sprintf("modify-pr-%s.log", app.Repo.CodingAgent)),
		Log:     app.Log,
	})
	track(result.SessionID)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("modify agent: %w", err))
		return false
	}
	if gitStatus(ctx, worktree, app.Env()) == "" {
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, app.text(number, "modify.nochange"))
		return false
	}
	checkResults, ok := runChecksWithFixes(ctx, app, runner, result.SessionID, worktree, runDir, track)
	if !ok {
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			app.text(number, "modify.checks_failed"),
			"",
			checksSummary(app.language(number), checkResults),
			"",
			fmt.Sprintf(app.text(number, "modify.checks_failed_hint"), app.AgentLogin),
		}, "\n"))
		return false
	}
	if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("chore: apply maintainer instructions for #%d", number)); err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("commit: %w", err))
		return false
	}
	if err := pushBranchTo(ctx, worktree, prPushURL(app, pr), app.envWithToken, app.refreshToken, branch, pr.Head.Ref); err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("push to %s: %w", pr.Head.Repo.FullName, err))
		return false
	}
	pushed = true
	finishPRModify(ctx, app, trigger, pr, runDir, checkResults, autoMerge)
	return true
}

// finishPRModify reports a pushed fix and lands the PR when the review already
// approved it. Extracted from doModifyPR so the comment/label/merge wiring can
// be tested without git or a coding agent.
func finishPRModify(ctx context.Context, app *AppContext, trigger Trigger, pr PullRequest, runDir string, checkResults []CheckResult, autoMerge bool) {
	number := pr.Number
	manifest := loadManifest(runDir)
	body := []string{
		fmt.Sprintf(app.text(number, "modify.done.title"), pr.Head.Repo.FullName),
		"",
		firstNonEmpty(strings.TrimSpace(manifest.Summary), fmt.Sprintf(app.text(number, "modify.done.default"), pr.Head.Ref)),
		"",
		checksSummary(app.language(number), checkResults),
	}
	if shotsMD := screenshotsMarkdown(collectScreenshots(ctx, app, number, runDir, manifest)); shotsMD != "" {
		body = append(body, "", app.text(number, "common.screenshots"), "", shotsMD)
	}
	if autoMerge {
		body = append(body, "", app.text(number, "modify.done.merge_hint"))
	} else {
		body = append(body, "", fmt.Sprintf(app.text(number, "modify.done.hint"), app.AgentLogin))
	}
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join(body, "\n"))
	app.Log.Info("pr modified for %s#%d (%s)", app.Repo.FullName, number, pr.Head.Repo.FullName)
	if autoMerge {
		mergeReviewedPR(ctx, app, trigger, number)
		return
	}
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
}

// mergeReviewedPR lands the PR a review fix just updated. The thumbs-up that
// accepted the review is the approval, so a green head merges without a second
// confirmation; a failing gate parks the PR on the approver instead.
func mergeReviewedPR(ctx context.Context, app *AppContext, trigger Trigger, number int) {
	if securityRiskBlocked(app.Store, app.Repo.FullName, number) {
		app.Log.Warn("merge %s#%d refused: the review marked it as a security risk", app.Repo.FullName, number)
		refuseSecurityRisk(ctx, app, number)
		return
	}
	pr, err := app.GH.GetPR(ctx, app.Repo.FullName, number)
	if err != nil {
		app.Log.Warn("merge reviewed PR %s#%d: %v", app.Repo.FullName, number, err)
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		return
	}
	if pr.State != "open" {
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
		return
	}
	doMergePR(ctx, app, trigger, pr)
}

// doMergePR lands a pull request the daemon does not own: resolve conflicts,
// run the checks, gate on CI and squash-merge. It needs maintainer_can_modify
// for forks, because the resolution is pushed back to the head branch.
func doMergePR(ctx context.Context, app *AppContext, trigger Trigger, pr PullRequest) {
	number := pr.Number
	if securityRiskBlocked(app.Store, app.Repo.FullName, number) {
		// The security label is not a soft warning: an approver's merge command
		// does not override it, only a fresh clean review does.
		app.Log.Warn("pr merge %s#%d refused: the review marked it as a security risk", app.Repo.FullName, number)
		refuseSecurityRisk(ctx, app, number)
		return
	}
	rememberPRMeta(app, pr)
	app.Log.Info("pr merge start for %s#%d", app.Repo.FullName, number)
	// The merge job owns the PR label from here: green lands the PR, anything
	// else parks it back on the approver.
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)
	landed := false
	defer func() {
		if landed {
			app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
			return
		}
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
	}()
	react(ctx, app, trigger, "hooray")
	if !canPushToPR(app, pr) {
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			app.text(number, "modify.cannot.title"),
			"",
			fmt.Sprintf(app.text(number, "modify.cannot.body"), firstNonEmpty(pr.Head.Repo.FullName, "(deleted fork)")),
			"",
			app.text(number, "modify.cannot.hint"),
		}, "\n"))
		return
	}
	if err := fetchBase(ctx, app.Local); err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch %s: %w", app.Local.Base, err))
		return
	}
	ref, err := fetchPullRequestHead(ctx, app.Local, number)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("fetch PR head: %w", err))
		return
	}
	runDir := runDirForPR(app, number)
	branch := fmt.Sprintf("pr-%d-%s", number, shortID(fmt.Sprintf("%d", time.Now().UnixNano())))
	worktree, err := createWorktreeFromRef(ctx, app.Local, branch, ref)
	if err != nil {
		postReviewFailure(ctx, app, number, fmt.Errorf("worktree: %w", err))
		return
	}
	defer func() {
		removeWorktree(ctx, app.Local, worktree, true)
		deleteLocalBranch(ctx, app.Local, branch)
	}()
	var sessionIDs []string
	target := conflictTarget{
		Number:       number,
		Worktree:     worktree,
		LocalBranch:  branch,
		RemoteURL:    prPushURL(app, pr),
		RemoteBranch: pr.Head.Ref,
		RunDir:       runDir,
		RememberSession: func(sessionID string) {
			if strings.TrimSpace(sessionID) != "" {
				sessionIDs = append(sessionIDs, sessionID)
			}
		},
	}
	// A PR-only merge has no IssueState row to clean up later: collect conflict
	// and fix-round sessions here and delete them before the worktree goes away.
	defer func() { cleanSessions(ctx, app, sessionIDs) }()
	rounds := 0
	// GitHub can still report the pre-push "dirty" state for a head we just
	// fixed; skip one round of conflict handling so a single conflict does not
	// look like two.
	skipConflictCheck := false
	for {
		pr, err = waitForMergeable(ctx, app, number, time.Minute)
		if err != nil {
			postReviewFailure(ctx, app, number, fmt.Errorf("refresh PR: %w", err))
			return
		}
		if pr.State != "open" {
			return
		}
		if !skipConflictCheck && mergeBlockedByConflicts(pr) {
			if rounds >= app.Cfg.MaxFixRounds {
				reason := fmt.Sprintf(app.text(number, "conflict.blocked"), app.Local.Base, rounds)
				postStatusComment(ctx, app, number,
					fmt.Sprintf("%s\n\n%s\n\n%s", app.text(number, "merge.failed.title"), reason, app.text(number, "conflict.blocked_hint")))
				return
			}
			rounds++
			_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
				fmt.Sprintf(app.text(number, "conflict.title"), rounds, app.Cfg.MaxFixRounds),
				"",
				fmt.Sprintf(app.text(number, "conflict.hint"), app.Local.Base, pr.Head.Ref),
			}, "\n"))
			if err := resolveConflictsIn(ctx, app, target, rounds); err != nil {
				postReviewFailure(ctx, app, number, err)
				return
			}
			skipConflictCheck = true
			continue
		}
		skipConflictCheck = false
		if verdict := waitForChecks(ctx, app, pr.Head.SHA, pr.Base.Ref, 10*time.Minute); !verdict.OK {
			postStatusComment(ctx, app, number,
				fmt.Sprintf("%s\n\n%s\n\n- %s\n\n%s", app.text(number, "ci.blocked.title"),
					app.text(number, "ci.blocked.body"), verdict.Note, app.text(number, "ci.blocked.hint")))
			return
		}
		merged, mergeErr := app.GH.MergePR(ctx, app.Repo.FullName, number)
		if mergeErr == nil && merged.Merged {
			if strings.EqualFold(pr.Head.Repo.FullName, app.Repo.FullName) {
				_ = app.GH.DeleteBranch(ctx, app.Repo.FullName, pr.Head.Ref)
			}
			_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
				app.text(number, "merge.pr.done_title"),
				"",
				fmt.Sprintf(app.text(number, "merge.done.pr"), number, pr.Base.Ref),
			}, "\n"))
			app.Log.Info("merged PR %s#%d", app.Repo.FullName, number)
			landed = true
			finishMergedPR(ctx, app, number)
			return
		}
		if isConflictError(mergeErr) && rounds < app.Cfg.MaxFixRounds {
			// The base moved between the gate and the merge: resolve again.
			rounds++
			if err := resolveConflictsIn(ctx, app, target, rounds); err != nil {
				postReviewFailure(ctx, app, number, err)
				return
			}
			continue
		}
		detail := merged.Message
		if mergeErr != nil {
			detail = mergeErr.Error()
		}
		postStatusComment(ctx, app, number,
			fmt.Sprintf("%s\n\n```\n%s\n```\n\n%s", app.text(number, "merge.failed.title"), sanitize(detail), app.text(number, "merge.failed.hint")))
		return
	}
}

// finishMergedPR closes the book on a PR merged outside the issue flow: the
// review labels go away, and a tracked issue that opened this PR is marked done
// so the board does not keep it in a stale blocked/pr_open phase.
func finishMergedPR(ctx context.Context, app *AppContext, number int) {
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
	for _, issueNumber := range app.Store.IssueNumbers(app.Repo.FullName) {
		if issueNumber == number {
			continue
		}
		st := app.Store.Issue(app.Repo.FullName, issueNumber)
		if st.PRNumber != number || st.Phase == "done" || st.Phase == "cancelled" {
			continue
		}
		app.Store.UpdateIssue(app.Repo.FullName, issueNumber, func(state *IssueState) {
			state.Phase = "done"
			state.BlockedReason = ""
			state.BlockedByCI = false
		})
		if app.EnqueueCleanup != nil {
			app.EnqueueCleanup(issueNumber)
		} else {
			// Tests and a router-less context: no agent can still be running.
			finishIssueCleanup(ctx, app, issueNumber)
		}
		app.GH.SetAgentState(ctx, app.Repo.FullName, issueNumber, "")
		app.Log.Info("merged PR %s#%d closes tracked issue #%d", app.Repo.FullName, number, issueNumber)
	}
}

// selfReviewOutcome is the result of the pre-PR self-check. The stage renders
// it into the PR body and the "implemented" comment so the approver can see
// how many repair rounds the branch needed and what is left.
type selfReviewOutcome struct {
	// Attempted is false when autoReview is off: nothing ran and nothing is
	// added to the PR.
	Attempted bool
	// Missing marks a self-check that produced no usable review.json. It never
	// blocks the PR; the approver is asked to look closer instead.
	Missing bool
	// Applied reports that at least one repair round ran.
	Applied bool
	// Rounds is how many repair rounds ran, capped at the configured
	// selfReviewRounds. The PR body renders it so the approver knows how much
	// of the budget was spent.
	Rounds int
	// Final is the last verdict: the first one unless a repair triggered a
	// re-check, in which case it reports what is left.
	Final reviewResult
	// FinalOK is false when the re-check after a repair produced no verdict.
	FinalOK bool
	Checks  []CheckResult
	// ChecksOK is false when the local checks failed after the repair round.
	ChecksOK bool
	// Err is a repair round that could not even run; the stage blocks on it.
	Err error
}

// selfReviewSteps is the seam between the decision logic and the agents: tests
// count rounds without a coding-agent CLI, a worktree or checks. maxRounds is
// the configured budget; zero falls back to defaultSelfReviewRounds.
type selfReviewSteps struct {
	maxRounds int
	review    func(ctx context.Context) (reviewResult, bool)
	// repair applies the findings in the implement session, reruns the checks
	// and commits the result.
	repair func(ctx context.Context, instructions string) ([]CheckResult, bool, error)
}

// selfReviewNeedsFix reports whether the self-check asks for a repair round:
// any concrete finding, or a request_changes verdict even without inline ones.
func selfReviewNeedsFix(review reviewResult) bool {
	return len(review.Findings) > 0 || reviewVerdict(review.Verdict) == "request_changes"
}

// runSelfReview runs the pre-PR self-check with up to steps.maxRounds repair
// rounds (defaultSelfReviewRounds when unset): each round applies the findings,
// reruns the checks and reviews again, so only an exhausted budget or a failure
// leaves findings open. A review that fails to produce review.json only sets
// Missing: the self-check is a quality gate, not a task, so it must never keep
// the PR from being opened.
func runSelfReview(ctx context.Context, steps selfReviewSteps) selfReviewOutcome {
	maxRounds := steps.maxRounds
	if maxRounds <= 0 {
		maxRounds = defaultSelfReviewRounds
	}
	out := selfReviewOutcome{Attempted: true, ChecksOK: true, FinalOK: true}
	review, ok := steps.review(ctx)
	if !ok {
		out.Missing = true
		out.FinalOK = false
		return out
	}
	out.Final = review
	for out.Rounds < maxRounds && selfReviewNeedsFix(out.Final) {
		out.Applied = true
		out.Rounds++
		checks, checksOK, err := steps.repair(ctx, selfReviewInstructions(out.Final))
		out.Checks, out.ChecksOK = checks, checksOK
		if err != nil {
			out.Err = err
			return out
		}
		if !out.ChecksOK {
			return out
		}
		final, ok := steps.review(ctx)
		if !ok {
			out.FinalOK = false
			return out
		}
		out.Final = final
	}
	return out
}

// selfReviewInstructions turns the self-check into the edit instruction handed
// to the implement session, which already knows the plan and the worktree.
func selfReviewInstructions(review reviewResult) string {
	var out strings.Builder
	out.WriteString("A read-only self-review of your branch, run before the pull request was opened, found the problems below. Fix them in the code; do not restate them. Rerun the checks before you finish.\n")
	if summary := strings.TrimSpace(review.Summary); summary != "" {
		out.WriteString("\n" + summary + "\n")
	}
	for i, finding := range review.Findings {
		if i >= 10 {
			break
		}
		body := strings.TrimSpace(finding.Body)
		if body == "" {
			continue
		}
		location := strings.TrimSpace(finding.Path)
		if finding.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, finding.Line)
		}
		out.WriteString(fmt.Sprintf("\n- %s — %s", location, strings.ReplaceAll(body, "\n", " ")))
	}
	return out.String()
}

// selfReviewMarkdown renders the self-check for the PR body and the
// "implemented" comment. Empty when autoReview is off, so those stay unchanged.
func selfReviewMarkdown(app *AppContext, number int, out selfReviewOutcome) string {
	if !out.Attempted {
		return ""
	}
	lines := []string{app.text(number, "implement.self_review.title"), ""}
	if out.Missing {
		lines = append(lines, app.text(number, "implement.self_review.missing"))
		return strings.Join(lines, "\n")
	}
	switch {
	case !out.Applied:
		lines = append(lines, app.text(number, "implement.self_review.clean"))
	case !out.FinalOK:
		lines = append(lines, app.text(number, "implement.self_review.recheck_missing"))
	case selfReviewNeedsFix(out.Final):
		lines = append(lines, fmt.Sprintf(app.text(number, "implement.self_review.remaining_rounds"), out.Rounds), "")
		findings := out.Final.Findings
		if len(findings) > 10 {
			findings = findings[:10]
		}
		if bullets := findingLines(findings); len(bullets) > 0 {
			lines = append(lines, bullets...)
		}
	default:
		lines = append(lines, fmt.Sprintf(app.text(number, "implement.self_review.fixed_rounds"), out.Rounds))
	}
	if summary := strings.TrimSpace(out.Final.Summary); summary != "" {
		lines = append(lines, "", summary)
	}
	if out.Final.Security != nil {
		if risk := normalizeRisk(out.Final.Security.Risk); risk != riskNone {
			lines = append(lines, "", fmt.Sprintf(app.text(number, "implement.self_review.security"),
				app.text(number, "security.level."+risk)))
		}
	}
	return strings.Join(lines, "\n")
}

// runSelfReviewAgent runs the read-only self-check in its own agent session.
// Sharing the implement session would show the reviewer its own reasoning
// instead of a fresh look at the branch.
func runSelfReviewAgent(ctx context.Context, app *AppContext, issue Issue, worktree, branch, runDir string, round int) (reviewResult, bool) {
	number := issue.Number
	runner, err := runnerFor(app.Repo.CodingAgent)
	if err != nil {
		app.Log.Warn("self-review %s#%d: %v", app.Repo.FullName, number, err)
		return reviewResult{}, false
	}
	prompt, err := renderPrompt("self_review", map[string]string{
		"REPO":     app.Repo.FullName,
		"NUMBER":   itoa(number),
		"TITLE":    issue.Title,
		"BODY":     firstNonEmpty(issue.Body, "(no description)"),
		"BASE":     app.Local.Base,
		"BRANCH":   branch,
		"WORKTREE": worktree,
		"RUN_DIR":  runDir,
		"LANGUAGE": promptLanguage(app),
	})
	if err != nil {
		app.Log.Warn("self-review %s#%d: %v", app.Repo.FullName, number, err)
		return reviewResult{}, false
	}
	// Drop the previous round's file first: a crashed or truncated run must read
	// as "no verdict", never as a stale approval.
	_ = os.Remove(filepath.Join(runDir, "review.json"))
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:     worktree,
		Prompt:  prompt,
		Model:   app.Repo.Model,
		RunDir:  runDir,
		Env:     app.Env(),
		Timeout: app.Cfg.PlanTimeout,
		LogFile: filepath.Join(runDir, fmt.Sprintf("self-review-%d-%s.log", round, app.Repo.CodingAgent)),
		Log:     app.Log,
	})
	// The self-review deliberately does not share the implement session; it is
	// never resumed, so remove it as soon as the verdict is read.
	cleanSession(ctx, app, result.SessionID)
	if err != nil {
		app.Log.Warn("self-review %s#%d failed: %v", app.Repo.FullName, number, err)
		return reviewResult{}, false
	}
	review, ok := readReviewResult(runDir, result.Text)
	if !ok || !selfReviewAnswered(review) {
		return reviewResult{}, false
	}
	return review, true
}

// selfReviewAnswered rejects an empty review.json: `{}` parses fine but says
// nothing, and it must not read as a clean approval in the PR body.
func selfReviewAnswered(review reviewResult) bool {
	return strings.TrimSpace(review.Verdict) != "" ||
		strings.TrimSpace(review.Summary) != "" ||
		len(review.Findings) > 0 ||
		review.Security != nil
}

// repairSelfReview hands the findings back to the implement session, reruns the
// local checks and commits the fix. Reusing that session keeps the plan and the
// worktree context; a fresh agent would have to rediscover both. The round
// number keeps each pass in its own log file instead of overwriting the last.
func repairSelfReview(ctx context.Context, app *AppContext, runner CodingRunner, sessionID string, issue Issue, worktree, branch, runDir string, round int, instructions string) ([]CheckResult, bool, error) {
	number := issue.Number
	prompt, err := renderPrompt("modify_pr", map[string]string{
		"WORKTREE":     worktree,
		"PR":           fmt.Sprintf("issue #%d (the pull request is not open yet)", number),
		"HEAD_REPO":    app.Repo.FullName,
		"BRANCH":       branch,
		"TITLE":        issue.Title,
		"BASE":         app.Local.Base,
		"BODY":         firstNonEmpty(issue.Body, "(no description)"),
		"INSTRUCTIONS": instructions,
		"SENDER":       app.AgentLogin,
		"RUN_DIR":      runDir,
		"LANGUAGE":     promptLanguage(app),
	})
	if err != nil {
		return nil, false, err
	}
	result, runErr := runner.Run(ctx, RunnerOptions{
		Cwd:       worktree,
		Prompt:    prompt,
		SessionID: sessionID,
		Model:     app.Repo.Model,
		RunDir:    runDir,
		Env:       app.Env(),
		Timeout:   app.Cfg.ImplementTimeout,
		LogFile:   filepath.Join(runDir, fmt.Sprintf("self-review-fix-%d-%s.log", round, app.Repo.CodingAgent)),
		Log:       app.Log,
	})
	rememberIssueSession(app, number, result.SessionID)
	sessionID = firstNonEmpty(result.SessionID, sessionID)
	if runErr != nil {
		// A failed repair round is not fatal by itself: keep going and let the
		// re-check decide, so the remaining findings are still reported.
		app.Log.Warn("self-review fix for %s#%d failed: %v", app.Repo.FullName, number, runErr)
	}
	checkResults, ok := runChecksWithFixes(ctx, app, runner, sessionID, worktree, runDir, func(id string) {
		rememberIssueSession(app, number, id)
	})
	if !ok {
		return checkResults, false, nil
	}
	// Undo-looking edits the repair made must not linger uncommitted; a commit
	// failure would silently push the branch without the fix.
	if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("fix: address self-review findings for #%d", number)); err != nil {
		return checkResults, false, fmt.Errorf("commit: %w", err)
	}
	return checkResults, true, nil
}

func doImplement(ctx context.Context, app *AppContext, trigger Trigger, issue Issue, st IssueState) {
	number := issue.Number
	if issueCancelled(app, number) {
		return
	}
	app.Log.Info("implement start for %s#%d", app.Repo.FullName, number)
	react(ctx, app, trigger, "rocket")
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "implementing"
		state.StartedAt = nowISO()
		state.Issue = issueMeta(issue)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)

	if err := fetchBase(ctx, app.Local); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("fetch base: %w", err))
		return
	}
	key := shortID(fmt.Sprint(st.PlanCommentID))
	worktree, branch, err := createWorktree(ctx, app.Local, number, key)
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("create worktree: %w", err))
		return
	}
	runDir := runDirFor(app, number)
	_ = os.MkdirAll(filepath.Join(runDir, "screenshots"), 0o755)
	app.Log.Debug("implement workspace: worktree=%s branch=%s runDir=%s", worktree, branch, runDir)
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Worktree = worktree
		state.Branch = branch
	})

	comments, err := app.GH.ListComments(ctx, app.Repo.FullName, number)
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("list comments: %w", err))
		return
	}
	prompt, err := renderPrompt("implement", map[string]string{
		"REPO":             app.Repo.FullName,
		"WORKTREE":         worktree,
		"BASE":             app.Local.Base,
		"RUN_DIR":          runDir,
		"NUMBER":           itoa(number),
		"TITLE":            issue.Title,
		"BODY":             firstNonEmpty(issue.Body, "(no description)"),
		"COMMENTS":         commentsBlock(comments),
		"PLAN":             firstNonEmpty(st.Plan, "(missing plan, implement the issue directly)"),
		"NOTES":            firstNonEmpty(strings.TrimSpace(st.ExtraNotes), "(none)"),
		"BUG_INSTRUCTIONS": bugInstructions(issue),
		"LANGUAGE":         promptLanguage(app),
	})
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}

	runner, err := runnerFor(app.Repo.CodingAgent)
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	// Env is a snapshot taken when the agent starts: an implement run can last
	// ImplementTimeout, so a rotation during it is not seen by the agent's own
	// gh/git calls — only the daemon's git operations rebuild per use (§12).
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:     worktree,
		Prompt:  prompt,
		Model:   app.Repo.Model,
		RunDir:  runDir,
		Env:     app.Env(),
		Timeout: app.Cfg.ImplementTimeout,
		LogFile: filepath.Join(runDir, fmt.Sprintf("implement-%s.log", app.Repo.CodingAgent)),
		Log:     app.Log,
	})
	if err != nil {
		cleanReplacedSession(ctx, app, st.SessionID, result.SessionID)
		blockIssue(ctx, app, number, fmt.Errorf("implement failed: %w", err))
		return
	}
	sessionID := result.SessionID
	if sessionID == "" {
		sessionID = st.SessionID
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		trackSession(state, sessionID)
	})

	if early := loadManifest(runDir); early.Abort {
		summary := firstNonEmpty(strings.TrimSpace(early.Summary), "could not reproduce the reported bug")
		app.Log.Info("implementation aborted for %s#%d: %s", app.Repo.FullName, number, summary)
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.Phase = "blocked"
			state.BlockedReason = "bug not reproduced: " + summary
			state.BlockedByCI = false
			clearNetworkRetry(state)
		})
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			app.text(number, "bug.abort.title"),
			"",
			summary,
			"",
			fmt.Sprintf(app.text(number, "bug.abort.hint"), app.AgentLogin, app.AgentLogin),
		}, "\n"))
		return
	}

	checkResults, ok := runChecksWithFixes(ctx, app, runner, sessionID, worktree, runDir, func(id string) {
		rememberIssueSession(app, number, id)
	})
	if !ok {
		reportCheckFailures(ctx, app, number, worktree, checkResults)
		return
	}

	if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("chore: finalize changes for #%d", number)); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("commit: %w", err))
		return
	}

	// The manifest is read before the self-check: a repair round writes its own
	// result.json, and the PR body must keep describing the original
	// implementation rather than the last fix.
	manifest := loadManifest(runDir)

	// The last quality gate before the PR exists. The bot's own PRs are skipped
	// by the automatic review (no concurrent push on the branch, no review of
	// itself), so the branch is checked here instead, with up to
	// selfReviewRounds repair rounds.
	note := selfReviewOutcome{}
	if app.Repo.AutoReview && !issueCancelled(app, number) {
		selfReviewRounds := app.Cfg.selfReviewRounds()
		round, fixRound := 0, 0
		note = runSelfReview(ctx, selfReviewSteps{
			maxRounds: selfReviewRounds,
			review: func(ctx context.Context) (reviewResult, bool) {
				round++
				return runSelfReviewAgent(ctx, app, issue, worktree, branch, runDir, round)
			},
			repair: func(ctx context.Context, instructions string) ([]CheckResult, bool, error) {
				fixRound++
				// The PR does not exist yet, so the issue thread is the only
				// place the owner can see that a round is running. Nothing is
				// stored as a status comment: a 👍 here must not retry the task.
				_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
					fmt.Sprintf(app.text(number, "implement.self_review.repair.title"), fixRound, selfReviewRounds),
					"",
					app.text(number, "implement.self_review.repair.hint"),
				}, "\n"))
				return repairSelfReview(ctx, app, runner, sessionID, issue, worktree, branch, runDir, fixRound, instructions)
			},
		})
		app.Log.Info("self-review %s#%d: rounds=%d/%d applied=%t missing=%t",
			app.Repo.FullName, number, note.Rounds, selfReviewRounds, note.Applied, note.Missing)
		if note.Err != nil {
			blockIssue(ctx, app, number, fmt.Errorf("self-review repair: %w", note.Err))
			return
		}
		if note.Applied {
			if !note.ChecksOK {
				reportCheckFailures(ctx, app, number, worktree, note.Checks)
				return
			}
			checkResults = note.Checks
		}
	}

	files := changedFiles(ctx, worktree, app.Local)
	uiFiles := 0
	for _, file := range files {
		lower := strings.ToLower(file)
		for _, ext := range []string{".svelte", ".tsx", ".jsx", ".vue", ".css", ".scss", ".sass", ".less", ".html"} {
			if strings.HasSuffix(lower, ext) {
				uiFiles++
				break
			}
		}
	}
	uiChanged := (manifest.UIChanged != nil && *manifest.UIChanged) || (manifest.UIChanged == nil && uiFiles > 0)
	var shots []Shot
	if uiChanged {
		shots = collectScreenshots(ctx, app, number, runDir, manifest)
	}
	shotsMD := screenshotsMarkdown(shots)
	uiNote := ""
	if !uiChanged {
		uiNote = app.text(number, "common.no_ui")
	} else if len(shots) == 0 {
		uiNote = app.text(number, "common.ui_missing")
	}

	commits := logSinceBase(ctx, worktree, app.Local)
	stat := diffStat(ctx, worktree, app.Local)
	if issueCancelled(app, number) {
		app.Log.Debug("skip push/PR for cancelled %s#%d", app.Repo.FullName, number)
		return
	}
	if err := pushBranch(ctx, worktree, app.Local, branch); err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("push: %w", err))
		return
	}

	prTitle := firstNonEmpty(manifest.PRTitle, fmt.Sprintf("fix: %s (#%d)", issue.Title, number))
	prParts := []string{app.text(number, "implement.pr.agent_note"), ""}
	if manifest.Summary != "" {
		prParts = append(prParts, app.text(number, "implement.pr.summary"), "", manifest.Summary, "")
	}
	if len(manifest.Changes) > 0 {
		prParts = append(prParts, app.text(number, "implement.pr.changes"))
		for _, change := range manifest.Changes {
			prParts = append(prParts, "- "+change)
		}
		prParts = append(prParts, "")
	}
	prParts = append(prParts, fmt.Sprintf("Closes #%d", number), "", app.text(number, "implement.pr.commits"), "```", firstNonEmpty(commits, "(none)"), "```", "", app.text(number, "implement.pr.checks"), checksSummary(app.language(number), checkResults), "")
	if len(manifest.Tests) > 0 {
		prParts = append(prParts, app.text(number, "implement.pr.tests"))
		for _, test := range manifest.Tests {
			prParts = append(prParts, "- "+test)
		}
		prParts = append(prParts, "")
	}
	if shotsMD != "" {
		prParts = append(prParts, app.text(number, "common.screenshots"), "", shotsMD, "")
	}
	if noteMD := selfReviewMarkdown(app, number, note); noteMD != "" {
		prParts = append(prParts, noteMD, "")
	}
	if uiNote != "" {
		prParts = append(prParts, app.text(number, "common.ui_note"), "", uiNote, "")
	}
	prParts = append(prParts, "```diff", firstNonEmpty(stat, "(no diff)"), "```")

	pr, err := app.GH.CreatePR(ctx, app.Repo.FullName, prTitle, branch, app.Local.Base, strings.Join(prParts, "\n"))
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("create PR: %w", err))
		return
	}
	ciEnabled := app.GH.HasWorkflows(ctx, app.Repo.FullName)

	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "pr_open"
		state.PRNumber = pr.Number
		state.PRURL = pr.HTMLURL
		state.Branch = branch
		state.Worktree = worktree
		state.Checks = checkResults
		state.Screenshots = shots
		// A new PR owes no prompt yet; a leftover flag would post one before
		// its own settle job has had the chance.
		state.MergePromptPending = false
		clearNetworkRetry(state)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, agentLabelForPRPush(app, ciEnabled))

	commentParts := []string{fmt.Sprintf(app.text(number, "implement.done.title"), pr.HTMLURL), "", manifest.Summary, "", checksSummary(app.language(number), checkResults)}
	if noteMD := selfReviewMarkdown(app, number, note); noteMD != "" {
		commentParts = append(commentParts, "", noteMD)
	}
	if shotsMD != "" {
		commentParts = append(commentParts, "", app.text(number, "common.screenshots"), "", shotsMD)
	}
	if uiNote != "" {
		commentParts = append(commentParts, "", app.text(number, "common.ui_note"), "", uiNote)
	}
	if ciEnabled {
		commentParts = append(commentParts, "", app.text(number, "common.ci_running"))
	} else {
		commentParts = append(commentParts, "", mergePrompt(app, number))
	}
	if posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join(commentParts, "\n")); err == nil {
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.PRCommentID = posted.ID
		})
	}
	app.Log.Info("PR opened for %s#%d: %s", app.Repo.FullName, number, pr.HTMLURL)
	if ciEnabled && app.EnqueueCI != nil {
		app.Log.Info("queued CI settle for %s#%d", app.Repo.FullName, number)
		app.EnqueueCI(number)
	}
}

// agentLabelForPRPush picks the lifecycle label right after a push to an
// issue's PR. With CI the settle job owns the label from here: it reports
// working while checks run, or while repair rounds edit the branch, and asks
// for the merge (awaiting-approval) only once the gate is green. Without CI the
// merge prompt is posted right away, so the issue already waits for the
// approver and a stale "working" would promise a job nobody queued.
func agentLabelForPRPush(app *AppContext, ciEnabled bool) string {
	if ciEnabled && app.EnqueueCI != nil {
		return workingLabel
	}
	return awaitingLabel
}

const (
	checkPollInterval = 15 * time.Second
	// checkStuckAfter is how long a check may sit queued without a runner
	// picking it up before it is treated as a job that will never run, such as
	// one scheduled on a retired runner label.
	checkStuckAfter = 5 * time.Minute
	// ciLogProblems is how many failed jobs get their log tail quoted in the
	// repair prompt.
	ciLogProblems = 4
)

type ciProblem struct {
	Name        string
	Detail      string
	URL         string
	JobID       int64
	RunID       int64
	Preexisting bool
}

func (p ciProblem) String() string { return p.Name + ": " + p.Detail }

type ciVerdict struct {
	OK       bool
	Note     string
	Problems []ciProblem
}

// waitForChecks gates a merge on GitHub check runs. It fails as soon as a
// completed check is red or a queued check has clearly lost its runner, so one
// abandoned job cannot hide a real failure until the timeout. On a protected
// branch only the required checks gate the merge. Problems that also occur on
// the base branch are flagged, so broken repository CI is not mistaken for a
// regression.
func waitForChecks(ctx context.Context, app *AppContext, sha, baseRef string, timeout time.Duration) ciVerdict {
	started := time.Now()
	var required map[string]bool
	if names, err := app.GH.RequiredChecks(ctx, app.Repo.FullName, baseRef); err != nil {
		app.Log.Warn("required checks for %s: %v", firstNonEmpty(baseRef, "base"), err)
	} else if len(names) > 0 {
		required = make(map[string]bool, len(names))
		for _, name := range names {
			required[name] = true
		}
	}
	for {
		runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, sha)
		if err != nil {
			return ciVerdict{OK: true, Note: "no check-runs access, skipping CI gate"}
		}
		if runs.TotalCount == 0 || len(runs.CheckRuns) == 0 {
			return ciVerdict{OK: true, Note: "no CI configured"}
		}
		problems := make([]ciProblem, 0)
		pending := make([]string, 0)
		counted := 0
		for _, run := range runs.CheckRuns {
			if !checkRunGates(run.Name, required) {
				continue
			}
			counted++
			if run.Status != "completed" {
				if checkRunStuck(run, time.Now()) {
					problems = append(problems, newCIProblem(run, "queued with no runner (check the workflow's runner label)"))
					continue
				}
				pending = append(pending, run.Name)
				continue
			}
			conclusion := ""
			if run.Conclusion != nil {
				conclusion = *run.Conclusion
			}
			switch conclusion {
			case "success", "neutral", "skipped":
			default:
				problems = append(problems, newCIProblem(run, conclusion))
			}
		}
		if len(problems) > 0 {
			broken := baseCheckProblems(ctx, app, baseRef)
			for i := range problems {
				problems[i].Preexisting = broken[problems[i].Name]
			}
			return ciVerdict{OK: false, Note: describeCIProblems(problems, baseRef), Problems: problems}
		}
		if len(pending) == 0 {
			return ciVerdict{OK: true, Note: fmt.Sprintf("%d checks passed", counted)}
		}
		if time.Since(started) > timeout {
			return ciVerdict{OK: false, Note: fmt.Sprintf("still running after %d min: %s", int(timeout.Minutes()), strings.Join(pending, ", "))}
		}
		app.Log.Info("waiting for %d checks...", len(pending))
		select {
		case <-ctx.Done():
			return ciVerdict{OK: false, Note: "cancelled"}
		case <-time.After(checkPollInterval):
		}
	}
}

func newCIProblem(run CheckRun, detail string) ciProblem {
	return ciProblem{
		Name:   run.Name,
		Detail: detail,
		URL:    run.DetailsURL,
		JobID:  parseIDFromURL(run.DetailsURL, "/job/"),
		RunID:  parseIDFromURL(run.DetailsURL, "/runs/"),
	}
}

// parseIDFromURL pulls the trailing number after marker out of a check-run
// details URL, e.g. /actions/runs/43556544848/job/132330566763.
func parseIDFromURL(raw, marker string) int64 {
	index := strings.Index(raw, marker)
	if index < 0 {
		return 0
	}
	rest := raw[index+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	value, err := strconv.ParseInt(rest[:end], 10, 64)
	if err != nil {
		return 0
	}
	return value
}

// checkRunGates reports whether a check run should block the merge. An empty
// required set means the branch has no protection, so every check gates.
func checkRunGates(name string, required map[string]bool) bool {
	if len(required) == 0 {
		return true
	}
	return required[name]
}

func checkRunStuck(run CheckRun, now time.Time) bool {
	if run.Status == "completed" || run.Status == "in_progress" || run.StartedAt != nil || run.CreatedAt.IsZero() {
		return false
	}
	return now.Sub(run.CreatedAt) > checkStuckAfter
}

// describeCIProblems renders failures and points out the ones the base branch
// already has, so a red repository-wide CI is visible at a glance.
func describeCIProblems(problems []ciProblem, baseRef string) string {
	parts := make([]string, 0, len(problems))
	for _, problem := range problems {
		text := problem.String()
		if problem.Preexisting && baseRef != "" {
			text += fmt.Sprintf(" (also failing on %s)", baseRef)
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, ", ")
}

// ciFailureReport is the repair prompt's view of the blocking checks: names,
// links and the tail of each failed job log, so the agent can tell a code
// failure from a broken workflow.
func ciFailureReport(ctx context.Context, app *AppContext, verdict ciVerdict) string {
	if len(verdict.Problems) == 0 {
		return verdict.Note
	}
	parts := make([]string, 0, len(verdict.Problems))
	for index, problem := range verdict.Problems {
		line := fmt.Sprintf("### %s: %s", problem.Name, problem.Detail)
		if problem.Preexisting {
			line += fmt.Sprintf(" (also failing on %s)", app.Local.Base)
		}
		if problem.URL != "" {
			line += "\n" + problem.URL
		}
		if index < ciLogProblems && problem.JobID != 0 {
			if tail := app.GH.JobLogTail(ctx, app.Repo.FullName, problem.JobID, 40); strings.TrimSpace(tail) != "" {
				line += "\n```\n" + tailString(tail, 40) + "\n```"
			}
		}
		parts = append(parts, line)
	}
	return strings.Join(parts, "\n\n")
}

func baseCheckProblems(ctx context.Context, app *AppContext, ref string) map[string]bool {
	if ref == "" {
		return nil
	}
	runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, ref)
	if err != nil {
		return nil
	}
	broken := make(map[string]bool, len(runs.CheckRuns))
	for _, run := range runs.CheckRuns {
		if run.Status != "completed" {
			broken[run.Name] = true
			continue
		}
		conclusion := ""
		if run.Conclusion != nil {
			conclusion = *run.Conclusion
		}
		switch conclusion {
		case "success", "neutral", "skipped":
		default:
			broken[run.Name] = true
		}
	}
	return broken
}

// settleCIGate repairs a red or stuck CI right after a push, so a pull request
// never sits there waiting for a human merge command. It returns whether the PR
// is ready to merge and how many repair rounds ran.
func settleCIGate(ctx context.Context, app *AppContext, issue Issue, pr PullRequest) (bool, int) {
	number := issue.Number
	if !app.GH.HasWorkflows(ctx, app.Repo.FullName) {
		app.Log.Debug("no workflows on %s; skipping CI settle for #%d", app.Repo.FullName, number)
		return true, 0
	}
	app.Log.Info("post-push CI gate for %s#%d", app.Repo.FullName, number)
	waitForFreshCheckRuns(ctx, app, pr.Head.SHA, time.Minute)
	if runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, pr.Head.SHA); err == nil && hasPendingChecks(runs) {
		postCIWaitMessage(ctx, app, number, pr, runs)
	}
	st := app.Store.Issue(app.Repo.FullName, number)
	verdict, rounds, err := ciGateWithRepairs(ctx, app, issue, st, pr)
	if err != nil {
		blockIssue(ctx, app, number, err)
		return false, rounds
	}
	if verdict.OK {
		return true, rounds
	}
	reason := verdict.Note
	if rounds > 0 {
		reason += app.text(number, "ci.rounds_suffix", rounds)
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "blocked"
		state.BlockedReason = reason
		state.BlockedByCI = true
		clearNetworkRetry(state)
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
	postStatusComment(ctx, app, number, strings.Join([]string{
		app.text(number, "ci.blocked.title"),
		"",
		"- " + reason,
		"",
		app.text(number, "ci.blocked.hint"),
	}, "\n"))
	return false, rounds
}

// hasPendingChecks reports whether any check still has to finish.
func hasPendingChecks(runs CheckRuns) bool {
	for _, run := range runs.CheckRuns {
		if run.Status != "completed" {
			return true
		}
	}
	return false
}

// postCIWaitMessage tells the issue that its checks are running, so nobody
// wonders why the PR sits there, and that the daemon will handle failures.
func postCIWaitMessage(ctx context.Context, app *AppContext, number int, pr PullRequest, runs CheckRuns) {
	lines := make([]string, 0, len(runs.CheckRuns))
	for _, run := range runs.CheckRuns {
		state := run.Status
		if run.Conclusion != nil && *run.Conclusion != "" {
			state = *run.Conclusion
		}
		lines = append(lines, fmt.Sprintf("- `%s` — %s", run.Name, state))
	}
	sort.Strings(lines)
	body := strings.Join([]string{
		app.text(number, "ci.wait.title"),
		"",
		fmt.Sprintf(app.text(number, "ci.wait.body"), pr.Number),
		"",
		strings.Join(lines, "\n"),
		"",
		fmt.Sprintf(app.text(number, "ci.wait.hint"), app.Cfg.MaxFixRounds),
	}, "\n")
	if _, err := app.GH.PostComment(ctx, app.Repo.FullName, number, body); err != nil {
		app.Log.Warn("post CI wait message for %s#%d: %v", app.Repo.FullName, number, err)
	}
}

// mergePrompt is the sentence that invites the approver to merge.
func mergePrompt(app *AppContext, number int) string {
	return fmt.Sprintf(app.text(number, "merge.prompt"), app.AgentLogin)
}

// postMergePrompt publishes the merge invitation after the CI gate settled, so
// the thumbs-up target is always the newest message. The caller must be able to
// react to a failure: the issue has nothing to approve until this lands.
func postMergePrompt(ctx context.Context, app *AppContext, number, rounds int) error {
	heading := app.text(number, "merge.ready")
	note := ""
	if rounds > 0 {
		heading = app.text(number, "merge.ci_fixed")
		note = "\n\n" + app.text(number, "merge.ci_fixed_body", rounds)
	}
	body := heading + note + "\n\n" + mergePrompt(app, number)
	posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, body)
	if err != nil {
		return err
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.PRCommentID = posted.ID
		state.MergePromptPending = false
	})
	return nil
}

// ciGateWithRepairs waits for the pull request checks and, instead of parking
// the task, hands a red or stuck CI back to the coding agent: a broken workflow
// is fixed in the same PR, a real failure gets the code fixed. Workflow runs
// that wait for maintainer approval are approved automatically. It returns the
// last verdict and how many agent repair rounds ran.
func ciGateWithRepairs(ctx context.Context, app *AppContext, issue Issue, st IssueState, pr PullRequest) (ciVerdict, int, error) {
	number := issue.Number
	// A previous round may have left a commit in the worktree without pushing
	// it (for example an agent that commits on its own). Publish it before
	// gating, and fail the gate when that cannot be confirmed: gating the old
	// head would drop the stranded commit silently, exactly the bug this path
	// exists to prevent.
	if st.Worktree != "" && pr.Head.SHA != "" {
		ahead, head, aheadErr := worktreeAheadOfPR(ctx, st.Worktree, app.Local, st.Branch, pr.Head.SHA)
		if aheadErr != nil {
			return ciVerdict{}, 0, fmt.Errorf("check stranded commits for %s#%d: %w", app.Repo.FullName, number, aheadErr)
		}
		if ahead {
			app.Log.Info("publishing stranded commit %s for %s#%d", shortSHA(head), app.Repo.FullName, number)
			if err := pushBranch(ctx, st.Worktree, app.Local, st.Branch); err != nil {
				return ciVerdict{}, 0, fmt.Errorf("publish stranded commit %s for %s#%d: %w", shortSHA(head), app.Repo.FullName, number, err)
			}
			refreshed, refreshErr := waitForPRHead(ctx, app, st.PRNumber, head, 2*time.Minute)
			if refreshErr != nil {
				return ciVerdict{}, 0, fmt.Errorf("get PR after publishing stranded commit %s: %w", shortSHA(head), refreshErr)
			}
			if refreshed.Head.SHA != head {
				return ciVerdict{}, 0, fmt.Errorf("publish stranded commit %s for %s#%d: PR head is still %s",
					shortSHA(head), app.Repo.FullName, number, shortSHA(refreshed.Head.SHA))
			}
			pr = refreshed
		}
	}
	verdict := waitForChecks(ctx, app, pr.Head.SHA, pr.Base.Ref, 10*time.Minute)
	rounds := 0
	approved := false
	for !verdict.OK {
		if !approved && approveWaitingRuns(ctx, app, issue, verdict) {
			approved = true
			verdict = waitForChecks(ctx, app, pr.Head.SHA, pr.Base.Ref, 10*time.Minute)
			continue
		}
		if len(verdict.Problems) == 0 || rounds >= app.Cfg.MaxFixRounds || st.Worktree == "" {
			// Nothing actionable: the checks are merely slow, the round budget
			// is spent, or there is no worktree left to edit.
			break
		}
		rounds++
		app.Log.Warn("ci gate round %d/%d for %s#%d: %s", rounds, app.Cfg.MaxFixRounds, app.Repo.FullName, number, verdict.Note)
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
			fmt.Sprintf(app.text(number, "ci.repair.title"), rounds, app.Cfg.MaxFixRounds),
			"",
			"- " + verdict.Note,
			"",
			app.text(number, "ci.repair.hint"),
		}, "\n"))
		before := pr.Head.SHA
		sha, changed, err := ciRepairRound(ctx, app, issue, &st, rounds, verdict)
		if err != nil {
			return verdict, rounds, err
		}
		if !changed {
			app.Log.Warn("ci gate: repair round %d produced no change", rounds)
			verdict.Note += app.text(number, "ci.no_change_suffix")
			break
		}
		// GitHub needs a moment to report the new head; a single read is not
		// enough and used to abort a repair round whose push had succeeded.
		refreshed, err := waitForPRHead(ctx, app, st.PRNumber, sha, 2*time.Minute)
		if err != nil {
			return verdict, rounds, fmt.Errorf("get PR after CI repair: %w", err)
		}
		pr = refreshed
		if pr.Head.SHA == before {
			app.Log.Warn("ci gate: repair round %d did not move the PR head", rounds)
			break
		}
		app.Log.Info("ci gate: repair round %d pushed %s", rounds, shortSHA(sha))
		waitForFreshCheckRuns(ctx, app, pr.Head.SHA, 3*time.Minute)
		verdict = waitForChecks(ctx, app, pr.Head.SHA, pr.Base.Ref, 10*time.Minute)
	}
	return verdict, rounds, nil
}

// worktreeAheadOfPR reports whether the worktree HEAD is a descendant of the
// given PR commit, i.e. it holds commits that were never pushed.
func worktreeAheadOfPR(ctx context.Context, worktree string, local *LocalRepo, branch, prSHA string) (bool, string, error) {
	head := headSHA(ctx, worktree, local.gitEnv())
	if head == "" || head == prSHA {
		return false, "", nil
	}
	result, err := gitWithAuthRetry(ctx, worktree, local.gitEnvWithToken, local.refreshToken, 2*time.Minute, false, "fetch", local.HTTPSURL, branch)
	if err != nil {
		return false, "", fmt.Errorf("fetch PR branch before checking worktree: %w", err)
	}
	if result.Code != 0 {
		return false, "", fmt.Errorf("fetch PR branch before checking worktree: git exited %d: %s", result.Code, strings.TrimSpace(result.Stderr))
	}
	ancestor, err := gitWorktree(ctx, worktree, local.gitEnv(), 30*time.Second, true, "merge-base", "--is-ancestor", prSHA, "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("check whether %s is an ancestor of the worktree HEAD: %w", shortSHA(prSHA), err)
	}
	// Exit 1 is the only answer that means "not an ancestor". Exit 128 (for
	// example prSHA is not available locally), a timeout or any other failure
	// means the check could not run; folding that into "not ahead" drops a
	// stranded commit without a word.
	if ancestor.Code == 1 {
		return false, "", nil
	}
	if ancestor.Code != 0 {
		return false, "", fmt.Errorf("check whether %s is an ancestor of the worktree HEAD: git exited %d: %s",
			shortSHA(prSHA), ancestor.Code, strings.TrimSpace(ancestor.Stderr))
	}
	return true, head, nil
}

// ciRepairRound runs the coding agent once in the PR's worktree with the
// blocking checks as input, then commits and pushes the result. It returns the
// new head SHA, or "" when the agent left the tree untouched.
// ciRepairRound runs the coding agent once in the PR's worktree with the
// blocking checks as input, then commits and pushes the result. It reports
// whether the round actually produced a change; an agent that commits on its
// own is handled too.
func ciRepairRound(ctx context.Context, app *AppContext, issue Issue, st *IssueState, round int, verdict ciVerdict) (string, bool, error) {
	worktree := st.Worktree
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err != nil {
		return "", false, fmt.Errorf("worktree %s is gone: %w", worktree, err)
	}
	beforeHead := headSHA(ctx, worktree, app.Env())
	runDir := runDirFor(app, issue.Number)
	_ = os.MkdirAll(filepath.Join(runDir, "screenshots"), 0o755)
	runner, err := newCodingRunner(app.Repo.CodingAgent)
	if err != nil {
		return "", false, err
	}
	prompt, err := renderPrompt("ci_fix", map[string]string{
		"REPO":     app.Repo.FullName,
		"WORKTREE": worktree,
		"RUN_DIR":  runDir,
		"NUMBER":   itoa(issue.Number),
		"TITLE":    issue.Title,
		"BODY":     firstNonEmpty(issue.Body, "(no description)"),
		"PLAN":     firstNonEmpty(st.Plan, "(missing plan)"),
		"BRANCH":   st.Branch,
		"BASE":     app.Local.Base,
		"PR":       fmt.Sprintf("#%d %s", st.PRNumber, st.PRURL),
		"FAILURES": ciFailureReport(ctx, app, verdict),
		"LANGUAGE": promptLanguage(app),
	})
	if err != nil {
		return "", false, err
	}
	app.Log.Info("ci repair start for %s#%d round %d", app.Repo.FullName, issue.Number, round)
	result, err := runner.Run(ctx, RunnerOptions{
		Cwd:       worktree,
		Prompt:    prompt,
		SessionID: st.SessionID,
		Model:     app.Repo.Model,
		RunDir:    runDir,
		Env:       app.Env(),
		Timeout:   app.Cfg.ImplementTimeout,
		LogFile:   filepath.Join(runDir, fmt.Sprintf("ci-fix-%d-%s.log", round, app.Repo.CodingAgent)),
		Log:       app.Log,
	})
	if err != nil {
		cleanReplacedSession(ctx, app, st.SessionID, result.SessionID)
		return "", false, fmt.Errorf("ci repair agent: %w", err)
	}
	sessionID := firstNonEmpty(result.SessionID, st.SessionID)
	if sessionID != "" {
		st.SessionID = sessionID
		app.Store.UpdateIssue(app.Repo.FullName, issue.Number, func(state *IssueState) {
			trackSession(state, sessionID)
		})
	}
	if issueCancelled(app, issue.Number) {
		return "", false, nil
	}
	dirty := gitStatus(ctx, worktree, app.Env()) != ""
	head := headSHA(ctx, worktree, app.Env())
	if !dirty && head == beforeHead {
		return "", false, nil
	}
	checkResults, ok := runChecksWithFixes(ctx, app, runner, sessionID, worktree, runDir, func(id string) {
		rememberIssueSession(app, issue.Number, id)
	})
	app.Store.UpdateIssue(app.Repo.FullName, issue.Number, func(state *IssueState) {
		state.Checks = checkResults
	})
	if !ok {
		return "", false, fmt.Errorf("local checks still fail after CI repair round %d", round)
	}
	if gitStatus(ctx, worktree, app.Env()) != "" {
		if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("fix: make CI green for #%d", issue.Number)); err != nil {
			return "", false, fmt.Errorf("commit CI repair: %w", err)
		}
	}
	finalHead := headSHA(ctx, worktree, app.Env())
	if finalHead == beforeHead {
		return "", false, nil
	}
	if err := pushBranch(ctx, worktree, app.Local, st.Branch); err != nil {
		return "", false, fmt.Errorf("push CI repair: %w", err)
	}
	return finalHead, true, nil
}

// approveWaitingRuns starts workflow runs that sit at action_required, which is
// what a first-time contributor's pull request hits.
func approveWaitingRuns(ctx context.Context, app *AppContext, issue Issue, verdict ciVerdict) bool {
	approved := 0
	for _, problem := range verdict.Problems {
		if problem.RunID == 0 || problem.Detail != "action_required" {
			continue
		}
		if err := app.GH.ApproveWorkflowRun(ctx, app.Repo.FullName, problem.RunID); err != nil {
			app.Log.Warn("approve workflow run %d: %v", problem.RunID, err)
			continue
		}
		approved++
	}
	if approved == 0 {
		return false
	}
	app.Log.Info("approved %d workflow run(s) on %s#%d", approved, app.Repo.FullName, issue.Number)
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, issue.Number, app.text(issue.Number, "ci.approved", approved))
	return true
}

// waitForFreshCheckRuns gives GitHub a moment to create check runs for a fresh
// commit, so the gate does not read "not created yet" as "no CI configured".
func waitForFreshCheckRuns(ctx context.Context, app *AppContext, sha string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, sha); err == nil && len(runs.CheckRuns) > 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// mergeBlockedByConflicts reports whether GitHub says the branch cannot be
// merged because it conflicts with the base branch. A draft, a missing review
// or a behind branch are not conflicts.
func mergeBlockedByConflicts(pr PullRequest) bool {
	if pr.MergeableState == "dirty" {
		return true
	}
	if pr.Mergeable == nil || *pr.Mergeable {
		return false
	}
	switch pr.MergeableState {
	case "blocked", "draft", "behind":
		return false
	}
	return true
}

// isConflictError recognizes the merge API rejecting a conflicting PR.
func isConflictError(err error) bool {
	apiErr, ok := err.(*APIError)
	if !ok {
		return false
	}
	if apiErr.Status == http.StatusConflict {
		return true
	}
	return apiErr.Status == http.StatusMethodNotAllowed &&
		strings.Contains(strings.ToLower(apiErr.Message), "conflict")
}

// waitForMergeable polls until GitHub has recomputed mergeability, so a branch
// that was just rebased is not judged by a stale "dirty".
func waitForMergeable(ctx context.Context, app *AppContext, number int, timeout time.Duration) (PullRequest, error) {
	deadline := time.Now().Add(timeout)
	for {
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, number)
		if err != nil {
			return pr, err
		}
		if pr.MergeableState != "" && pr.MergeableState != "unknown" {
			return pr, nil
		}
		if time.Now().After(deadline) {
			return pr, nil
		}
		select {
		case <-ctx.Done():
			return pr, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// resolveMergeConflicts announces and resolves one round of conflicts, then
// returns the refreshed PR. The caller decides whether to keep looping.
func resolveMergeConflicts(ctx context.Context, app *AppContext, issue Issue, st IssueState, pr PullRequest, round int) (PullRequest, error) {
	number := issue.Number
	app.Log.Warn("merge conflict for %s#%d (round %d/%d)", app.Repo.FullName, number, round, app.Cfg.MaxFixRounds)
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
		fmt.Sprintf(app.text(number, "conflict.title"), round, app.Cfg.MaxFixRounds),
		"",
		fmt.Sprintf(app.text(number, "conflict.hint"), app.Local.Base, st.Branch),
	}, "\n"))
	if err := resolveConflicts(ctx, app, issue, st, round); err != nil {
		return pr, err
	}
	updated := pr
	if head := headSHA(ctx, st.Worktree, app.Env()); head != "" {
		if app.GH.HasWorkflows(ctx, app.Repo.FullName) {
			// Give GitHub a moment to create the new head's check runs, so the
			// merge gate does not read "not created yet" as "no CI".
			waitForFreshCheckRuns(ctx, app, head, 45*time.Second)
		}
		if fresh, err := waitForPRHead(ctx, app, st.PRNumber, head, 2*time.Minute); err == nil {
			updated = fresh
		}
	}
	if settled, err := waitForMergeable(ctx, app, st.PRNumber, time.Minute); err == nil {
		updated = settled
	}
	return updated, nil
}

// waitForPRHead polls until the pull request reports the commit we just pushed,
// so the CI gate does not run against the pre-resolution head.
func waitForPRHead(ctx context.Context, app *AppContext, number int, sha string, timeout time.Duration) (PullRequest, error) {
	deadline := time.Now().Add(timeout)
	for {
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, number)
		if err != nil {
			return pr, err
		}
		if pr.Head.SHA == sha {
			return pr, nil
		}
		if time.Now().After(deadline) {
			return pr, nil
		}
		select {
		case <-ctx.Done():
			return pr, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// resolveConflicts merges the base branch into the PR worktree, lets the agent
// resolve the markers, runs the checks and pushes the result.
// conflictTarget is where a conflict resolution happens and where the merged
// result is pushed. It covers both the daemon's own issue worktrees (push to
// the base repository) and pull requests from forks (push to the fork).
type conflictTarget struct {
	Number          int
	PRNumber        int
	PRURL           string
	Worktree        string
	LocalBranch     string
	RemoteURL       string
	RemoteBranch    string
	RunDir          string
	SessionID       string
	RecordChecks    bool
	Cancelled       func() bool
	RememberSession func(string)
}

func resolveConflicts(ctx context.Context, app *AppContext, issue Issue, st IssueState, round int) error {
	return resolveConflictsIn(ctx, app, conflictTarget{
		Number:       issue.Number,
		PRNumber:     st.PRNumber,
		PRURL:        st.PRURL,
		Worktree:     st.Worktree,
		LocalBranch:  st.Branch,
		RemoteURL:    app.Local.HTTPSURL,
		RemoteBranch: st.Branch,
		RunDir:       runDirFor(app, issue.Number),
		SessionID:    st.SessionID,
		RecordChecks: true,
		Cancelled:    func() bool { return issueCancelled(app, issue.Number) },
		RememberSession: func(sessionID string) {
			app.Store.UpdateIssue(app.Repo.FullName, issue.Number, func(state *IssueState) {
				trackSession(state, sessionID)
			})
		},
	}, round)
}

func resolveConflictsIn(ctx context.Context, app *AppContext, target conflictTarget, round int) error {
	worktree := target.Worktree
	number := target.Number
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err != nil {
		return fmt.Errorf("worktree %s is gone: %w", worktree, err)
	}
	if err := fetchBase(ctx, app.Local); err != nil {
		return fmt.Errorf("fetch %s: %w", app.Local.Base, err)
	}
	merge, err := gitWorktree(ctx, worktree, app.Env(), 5*time.Minute, true, "merge", "--no-edit", "origin/"+app.Local.Base)
	if err != nil {
		return fmt.Errorf("git merge %s: %w", app.Local.Base, err)
	}
	files := conflictedFiles(ctx, worktree, app.Env())
	if merge.Code != 0 && len(files) == 0 {
		return fmt.Errorf("git merge %s: %s", app.Local.Base, tailString(merge.Stderr, 10))
	}

	runDir := target.RunDir
	runner, err := newCodingRunner(app.Repo.CodingAgent)
	if err != nil {
		return err
	}
	sessionID := target.SessionID
	if len(files) > 0 {
		app.Log.Info("resolving %d conflicted file(s) for %s#%d", len(files), app.Repo.FullName, number)
		prompt, promptErr := renderPrompt("conflict_fix", map[string]string{
			"REPO":     app.Repo.FullName,
			"BASE":     app.Local.Base,
			"NUMBER":   itoa(number),
			"PR":       fmt.Sprintf("#%d %s", target.PRNumber, target.PRURL),
			"WORKTREE": worktree,
			"RUN_DIR":  runDir,
			"FILES":    "- " + strings.Join(files, "\n- "),
			"LANGUAGE": promptLanguage(app),
		})
		if promptErr != nil {
			return promptErr
		}
		result, runErr := runner.Run(ctx, RunnerOptions{
			Cwd:       worktree,
			Prompt:    prompt,
			SessionID: sessionID,
			Model:     app.Repo.Model,
			RunDir:    runDir,
			Env:       app.Env(),
			Timeout:   app.Cfg.ImplementTimeout,
			LogFile:   filepath.Join(runDir, fmt.Sprintf("conflict-%d-%s.log", round, app.Repo.CodingAgent)),
			Log:       app.Log,
		})
		if runErr != nil {
			cleanReplacedSession(ctx, app, sessionID, result.SessionID)
			return fmt.Errorf("conflict agent: %w", runErr)
		}
		sessionID = firstNonEmpty(result.SessionID, sessionID)
		if sessionID != "" && target.RememberSession != nil {
			target.RememberSession(sessionID)
		}
		if remaining := conflictedFiles(ctx, worktree, app.Env()); len(remaining) > 0 {
			return fmt.Errorf("conflicts remain after the agent: %s", strings.Join(remaining, ", "))
		}
		if target.Cancelled != nil && target.Cancelled() {
			return nil
		}
	}

	checkResults, ok := runChecksWithFixes(ctx, app, runner, sessionID, worktree, runDir, func(id string) {
		if id != "" && target.RememberSession != nil {
			target.RememberSession(id)
		}
	})
	if target.RecordChecks {
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.Checks = checkResults
		})
	}
	if !ok {
		return fmt.Errorf("checks failed after resolving conflicts with %s", app.Local.Base)
	}
	if err := commitAll(ctx, worktree, app.Env(), fmt.Sprintf("chore: resolve conflicts with %s for #%d", app.Local.Base, number)); err != nil {
		return fmt.Errorf("commit conflict resolution: %w", err)
	}
	if err := pushBranchTo(ctx, worktree, target.RemoteURL, app.envWithToken, app.refreshToken, target.LocalBranch, target.RemoteBranch); err != nil {
		return fmt.Errorf("push conflict resolution: %w", err)
	}
	return nil
}

// fastMergeReady reports whether the PR already has no conflicts and every
// gating check run has finished green, so it can be squash-merged without
// touching the worktree or running an agent. Missing or still-running checks,
// unknown mergeability, a stranded local commit or an unreadable check list
// all fall back to the full doMerge flow.
func fastMergeReady(ctx context.Context, app *AppContext, st IssueState, pr PullRequest) bool {
	if pr.State != "open" || pr.Draft || pr.Mergeable == nil || !*pr.Mergeable ||
		mergeBlockedByConflicts(pr) || pr.Head.SHA == "" {
		return false
	}
	names, err := app.GH.RequiredChecks(ctx, app.Repo.FullName, pr.Base.Ref)
	if err != nil {
		return false
	}
	required := make(map[string]bool, len(names))
	for _, name := range names {
		required[name] = true
	}
	runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, pr.Head.SHA)
	// An empty list may mean "no CI" or "checks not created yet"; without
	// waiting we cannot tell, so leave it to waitForChecks on the work path.
	if err != nil || len(runs.CheckRuns) == 0 {
		return false
	}
	gated := 0
	for _, run := range runs.CheckRuns {
		if !checkRunGates(run.Name, required) {
			continue
		}
		gated++
		conclusion := ""
		if run.Conclusion != nil {
			conclusion = *run.Conclusion
		}
		if run.Status != "completed" || !checkConclusionGreen(conclusion) {
			return false
		}
	}
	if gated == 0 {
		return false
	}
	if st.Worktree == "" {
		return true
	}
	if app.Local == nil {
		return false
	}
	ahead, _, err := worktreeAheadOfPR(ctx, st.Worktree, app.Local, st.Branch, pr.Head.SHA)
	return err == nil && !ahead
}

// doFastMerge lands a PR that fastMergeReady already checked. It returns false
// without posting a failure notice when the merge API refuses the request (for
// example the base moved between the check and the merge); the caller then
// hands the issue to the heavy doMerge loop on the work queue.
func doFastMerge(ctx context.Context, app *AppContext, trigger Trigger, issue Issue, st IssueState) bool {
	number := issue.Number
	app.Log.Info("merge start for %s#%d (PR %d, fast path)", app.Repo.FullName, number, st.PRNumber)
	react(ctx, app, trigger, "hooray")
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)
	merged, mergeErr := app.GH.MergePR(ctx, app.Repo.FullName, st.PRNumber)
	if mergeErr != nil || !merged.Merged {
		detail := merged.Message
		if mergeErr != nil {
			detail = mergeErr.Error()
		}
		app.Log.Info("fast merge %s#%d did not land (%s); falling back to the merge gate",
			app.Repo.FullName, number, sanitize(detail))
		return false
	}
	finishMergedIssue(ctx, app, number, st)
	return true
}

func doMerge(ctx context.Context, app *AppContext, trigger Trigger, issue Issue, st IssueState) {
	number := issue.Number
	app.Log.Info("merge start for %s#%d (PR %d)", app.Repo.FullName, number, st.PRNumber)
	react(ctx, app, trigger, "hooray")
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "merging"
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)

	pr, err := app.GH.GetPR(ctx, app.Repo.FullName, st.PRNumber)
	if err != nil {
		blockIssue(ctx, app, number, fmt.Errorf("get PR: %w", err))
		return
	}
	if pr.State != "open" {
		if pr.Merged {
			finishMergedIssue(ctx, app, number, st)
			return
		}
		cancelUnmergedPR(ctx, app, issue, st)
		return
	}

	conflictRounds := 0
	retryAfterConflict := false
	// skipConflictCheck avoids a second resolution when GitHub still reports the
	// pre-push "dirty" state for the head we just fixed.
	skipConflictCheck := false
	for {
		if !skipConflictCheck && (retryAfterConflict || mergeBlockedByConflicts(pr)) {
			retryAfterConflict = false
			if conflictRounds >= app.Cfg.MaxFixRounds || st.Worktree == "" {
				reason := fmt.Sprintf(app.text(number, "conflict.blocked"), app.Local.Base, conflictRounds)
				app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
					state.Phase = "blocked"
					state.BlockedReason = reason
					state.BlockedByCI = false
				})
				app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
				_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number,
					fmt.Sprintf("%s\n\n%s\n\n%s", app.text(number, "merge.failed.title"), reason, app.text(number, "conflict.blocked_hint")))
				return
			}
			conflictRounds++
			updated, resolveErr := resolveMergeConflicts(ctx, app, issue, st, pr, conflictRounds)
			if resolveErr != nil {
				blockIssue(ctx, app, number, resolveErr)
				return
			}
			pr = updated
			if pr.State != "open" {
				if pr.Merged {
					finishMergedIssue(ctx, app, number, st)
					return
				}
				cancelUnmergedPR(ctx, app, issue, st)
				return
			}
			skipConflictCheck = true
			continue
		}
		skipConflictCheck = false

		if pr.Head.SHA != "" {
			verdict, rounds, repairErr := ciGateWithRepairs(ctx, app, issue, st, pr)
			if repairErr != nil {
				blockIssue(ctx, app, number, repairErr)
				return
			}
			if !verdict.OK {
				reason := verdict.Note
				if rounds > 0 {
					reason += app.text(number, "ci.rounds_suffix", rounds)
				}
				app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
					state.Phase = "blocked"
					state.BlockedReason = reason
					state.BlockedByCI = true
				})
				app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
				_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number,
					fmt.Sprintf("%s\n\n%s\n\n- %s\n\n%s", app.text(number, "ci.blocked.title"), app.text(number, "ci.blocked.body"), reason, app.text(number, "ci.blocked.hint")))
				return
			}
			app.Log.Info("merge gate: %s (repair rounds: %d)", verdict.Note, rounds)
			if rounds > 0 {
				_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number,
					fmt.Sprintf("%s\n\n%s", app.text(number, "merge.ci_fixed"), app.text(number, "ci.fixed.body", rounds)))
			}
			if refreshed, refreshErr := app.GH.GetPR(ctx, app.Repo.FullName, st.PRNumber); refreshErr == nil {
				pr = refreshed
			}
		}

		merged, mergeErr := app.GH.MergePR(ctx, app.Repo.FullName, st.PRNumber)
		if mergeErr == nil && merged.Merged {
			break
		}
		if isConflictError(mergeErr) && st.Worktree != "" && conflictRounds < app.Cfg.MaxFixRounds {
			// The base branch moved between the mergeability check and the
			// merge: resolve and try again instead of parking the issue.
			app.Log.Warn("merge of %s#%d hit conflicts at merge time; resolving", app.Repo.FullName, number)
			retryAfterConflict = true
			continue
		}
		detail := merged.Message
		if mergeErr != nil {
			detail = mergeErr.Error()
		}
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.Phase = "blocked"
			state.BlockedReason = sanitize(detail)
			state.BlockedByCI = false
		})
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number,
			fmt.Sprintf("%s\n\n```\n%s\n```\n\n%s", app.text(number, "merge.failed.title"), sanitize(detail), app.text(number, "merge.failed.hint")))
		return
	}

	finishMergedIssue(ctx, app, number, st)
}

// finishMergedIssue completes an issue whose PR merged: it closes the issue,
// records the merge, posts the done comment and removes the worktree. It is
// shared with the resume path because a daemon death between MergePR and
// cleanup leaves the issue open with phase merging.
func finishMergedIssue(ctx context.Context, app *AppContext, number int, st IssueState) {
	_ = app.GH.DeleteBranch(ctx, app.Repo.FullName, st.Branch)
	current, err := app.GH.GetIssue(ctx, app.Repo.FullName, number)
	if err == nil && current.State == "open" {
		_ = app.GH.UpdateIssue(ctx, app.Repo.FullName, number, map[string]any{"state": "closed", "state_reason": "completed"})
	}
	cleanIssueSessions(ctx, app, number)
	if st.Worktree != "" {
		removeWorktree(ctx, app.Local, st.Worktree, true)
		deleteLocalBranch(ctx, app.Local, st.Branch)
	}

	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "done"
		state.MergedAt = nowISO()
		state.BlockedByCI = false
		state.SessionID = ""
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
		app.text(number, "merge.done.title"),
		"",
		fmt.Sprintf(app.text(number, "merge.done.pr"), st.PRNumber, app.Local.Base),
		fmt.Sprintf(app.text(number, "merge.done.branch"), st.Branch),
		"",
		app.text(number, "merge.done.footer"),
	}, "\n"))
	app.Log.Info("merged %s#%d", app.Repo.FullName, number)
}

// cancelUnmergedPR cleans up a task whose PR was closed without merging while
// the issue stayed open. Marking it done would make the next poll mistake the
// still-open issue for a reopen and start a new round, while doCloseIssue would
// record the open issue as closed. Cancel it and drop the branch like the
// closed-issue path does.
func cancelUnmergedPR(ctx context.Context, app *AppContext, issue Issue, st IssueState) {
	number := issue.Number
	app.Log.Info("PR %s#%d was closed without merging; cancelling %s#%d", app.Repo.FullName, st.PRNumber, app.Repo.FullName, number)
	if st.Branch != "" {
		_ = app.GH.DeleteBranch(ctx, app.Repo.FullName, st.Branch)
	}
	cleanIssueSessions(ctx, app, number)
	if st.Worktree != "" {
		removeWorktree(ctx, app.Local, st.Worktree, true)
		if st.Branch != "" {
			deleteLocalBranch(ctx, app.Local, st.Branch)
		}
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "cancelled"
		state.CancelledAt = nowISO()
		state.IssueClosed = false
		state.Worktree = ""
		state.Branch = ""
		state.BlockedByCI = false
		state.SessionID = ""
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
}

func doCloseIssue(ctx context.Context, app *AppContext, issue Issue, st IssueState) {
	number := issue.Number
	app.Log.Info("issue %s#%d closed; closing PR and cleaning up", app.Repo.FullName, number)
	if st.PRNumber > 0 {
		_ = app.GH.ClosePR(ctx, app.Repo.FullName, st.PRNumber)
		if st.Branch != "" {
			_ = app.GH.DeleteBranch(ctx, app.Repo.FullName, st.Branch)
		}
	}
	cleanIssueSessions(ctx, app, number)
	if st.Worktree != "" {
		removeWorktree(ctx, app.Local, st.Worktree, true)
		if st.Branch != "" {
			deleteLocalBranch(ctx, app.Local, st.Branch)
		}
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "cancelled"
		state.CancelledAt = nowISO()
		state.IssueClosed = true
		state.BlockedByCI = false
		state.SessionID = ""
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
}

func issueCancelled(app *AppContext, number int) bool {
	return app.Store.Issue(app.Repo.FullName, number).Phase == "cancelled"
}

func doCancel(ctx context.Context, app *AppContext, trigger Trigger, issue Issue, st IssueState) {
	number := issue.Number
	app.Log.Info("cancel for %s#%d", app.Repo.FullName, number)
	react(ctx, app, trigger, "confused")
	cleanIssueSessions(ctx, app, number)
	if st.Worktree != "" {
		removeWorktree(ctx, app.Local, st.Worktree, false)
		deleteLocalBranch(ctx, app.Local, st.Branch)
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "cancelled"
		state.CancelledAt = nowISO()
		state.IssueClosed = false
		state.Worktree = ""
		state.Branch = ""
		state.SessionID = ""
	})
	app.GH.SetAgentState(ctx, app.Repo.FullName, number, "")
}

// postStatusComment posts a "needs you" message and remembers it, so a 👍 on it
// retries the task. It reports the API failure so a caller that must not lose
// the notice (blockIssue) can repost it on the next poll.
func postStatusComment(ctx context.Context, app *AppContext, number int, body string) error {
	posted, err := app.GH.PostComment(ctx, app.Repo.FullName, number, body)
	if err != nil {
		app.Log.Warn("post status comment for %s#%d: %v", app.Repo.FullName, number, err)
		return err
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.StatusCommentID = posted.ID
	})
	return nil
}

// blockNoticeBody renders the "Something went wrong" comment. note is an extra
// line above the error (used when the network retry budget ran out).
func blockNoticeBody(app *AppContext, number int, note, message string) string {
	body := app.text(number, "error.title") + "\n\n"
	if note != "" {
		body += note + "\n\n"
	}
	return body + fmt.Sprintf("```\n%s\n```\n\n%s", tailString(message, 12),
		fmt.Sprintf(app.text(number, "error.hint"), app.AgentLogin))
}

func blockIssue(ctx context.Context, app *AppContext, number int, err error) {
	if issueCancelled(app, number) {
		app.Log.Debug("suppress error for cancelled %s#%d: %v", app.Repo.FullName, number, err)
		return
	}
	message := sanitize(err.Error())
	app.Log.Error("job for %s#%d failed: %s", app.Repo.FullName, number, message)
	st := app.Store.Issue(app.Repo.FullName, number)
	if stage := networkRetryStage(st, err); stage != "" {
		// The failure happened before the stage produced its result, so the
		// poll can redo it once connectivity is back. Posting the notice now
		// would usually fail the same way; the retry scan owns it (and the
		// final label) instead. Drop the old comment id: a notice from an
		// earlier failure must not make the exhaustion notice look posted.
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.Phase = "blocked"
			state.BlockedReason = message
			state.BlockedByCI = false
			if state.NetworkRetryStage != stage {
				state.NetworkRetries = 1
			}
			state.NetworkRetryStage = stage
			state.NetworkRetryAt = time.Now().UTC().Add(networkRetryDelay(state.NetworkRetries)).Format(time.RFC3339)
			state.StatusCommentID = 0
			// The retry supersedes any notice still owed from an earlier block:
			// the scan posts a fresh one only if the budget runs out.
			state.BlockNoticePending = false
		})
		_ = app.GH.SetAgentState(ctx, app.Repo.FullName, number, workingLabel)
		app.Log.Warn("network failure for %s#%d; the poll will retry the %s stage", app.Repo.FullName, number, stage)
		return
	}
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.Phase = "blocked"
		state.BlockedReason = message
		state.BlockedByCI = false
		state.NetworkRetryStage = ""
		state.NetworkRetries = 0
		state.NetworkRetryAt = ""
		state.StatusCommentID = 0
		state.BlockNoticePending = false
	})
	// The poll reposts whichever half failed: without the label and the comment
	// the issue shows agent:working with nothing for the owner to answer.
	finishBlockNotice(ctx, app, number, blockNoticeBody(app, number, "", message))
}
