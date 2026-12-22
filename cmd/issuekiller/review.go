package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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

// postCannotPushPR explains why the daemon cannot modify the PR: its head
// lives in a fork that does not allow edits by maintainers.
func postCannotPushPR(ctx context.Context, app *AppContext, number int, pr PullRequest) {
	_, _ = app.GH.PostComment(ctx, app.Repo.FullName, number, strings.Join([]string{
		app.text(number, "modify.cannot.title"),
		"",
		fmt.Sprintf(app.text(number, "modify.cannot.body"), firstNonEmpty(pr.Head.Repo.FullName, "(deleted fork)")),
		"",
		app.text(number, "modify.cannot.hint"),
	}, "\n"))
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
		postCannotPushPR(ctx, app, number, pr)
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
		postCannotPushPR(ctx, app, number, pr)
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
