package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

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
			// A push rejected behind the remote merges the remote head first,
			// so the published commit is the new worktree HEAD, not `head`.
			head = firstNonEmpty(headSHA(ctx, st.Worktree, app.Env()), head)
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
	// A push rejected behind the remote auto-merges it, adding a commit.
	return firstNonEmpty(headSHA(ctx, worktree, app.Env()), finalHead), true, nil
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
