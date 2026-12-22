package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

// abortUnreproducedBug parks an issue whose implement or revise run reported
// in the manifest that the reported bug could not be reproduced.
func abortUnreproducedBug(ctx context.Context, app *AppContext, number int, summary string) {
	summary = firstNonEmpty(strings.TrimSpace(summary), "could not reproduce the reported bug")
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
		abortUnreproducedBug(ctx, app, number, early.Summary)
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
		abortUnreproducedBug(ctx, app, number, early.Summary)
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
