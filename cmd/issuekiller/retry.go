package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// A network outage is not a failed task: the plan or implementation never ran,
// and the proxy coming back is enough to continue. The poll reschedules those
// two first-pass stages with a bounded backoff instead of parking the issue
// until the owner notices that agent:working has been lying for hours.
const (
	networkRetryAttempts = 5
	networkRetryBase     = time.Minute
	networkRetryCap      = 15 * time.Minute
)

// networkRetryDelay returns the wait before the attempt that follows the given
// one: 1, 2, 4, 8, 15 minutes, capped so a long outage does not push the next
// try out by hours.
func networkRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := networkRetryBase << (attempt - 1)
	if delay <= 0 || delay > networkRetryCap {
		return networkRetryCap
	}
	return delay
}

// networkFailureMarkers catch the outages the coding agents report as text
// instead of a typed error: opencode ends the run with an ETIMEDOUT event, the
// CLIs put proxy/DNS failures on stderr. The list stays narrow on purpose — a
// timeout of the stage itself ("coding agent timed out") must stay a real
// failure, not something an automatic retry can fix.
var networkFailureMarkers = []string{
	"etimedout",
	"econnrefused",
	"econnreset",
	"enetunreach",
	"ehostunreach",
	"unable to connect",
	"connection refused",
	"connection reset",
	"connection timed out",
	"connect: operation timed out",
	"host is down",
	"network is unreachable",
	"no route to host",
	"no such host",
	"temporary failure in name resolution",
	"i/o timeout",
	"tls handshake timeout",
	"proxyconnect",
	"dial tcp",
	"dial socks5",
	"could not resolve host",
	"could not resolve proxy",
	"failed to connect",
	"connection closed by",
}

// isNetworkFailure reports whether err is a connectivity problem rather than a
// failure of the work itself. Cancellation is never retried, and neither is a
// stage timeout: the agent was reachable, it just took too long.
func isNetworkFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	// net.Error also matches context.DeadlineExceeded (and os deadline
	// errors), so a job deadline wrapped by a future call site would look like
	// an outage. A real HTTP timeout is a *url.Error and was already accepted
	// above.
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	for _, target := range []error{
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.EPIPE,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	text := strings.ToLower(err.Error())
	for _, marker := range networkFailureMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// networkRetryStage maps a failure to the stage the poll may resume. Only the
// long first-pass stages qualify: their input is fully described by the issue
// and the approved plan, and both start idempotently (the plan worktree is
// detached, the issue worktree is reused). A revise failure carries feedback
// that lives only in the trigger, and a merge failure has a PR whose checks
// retryBlockedCI already watches, so neither is reconstructed here. Steps that
// run after the agent already changed the worktree are excluded as well: a
// "push:" or "create PR:" outage would otherwise spend the attempt budget on
// full implementation runs that start a fresh session and can add a second
// round of changes.
func networkRetryStage(st IssueState, err error) string {
	if !isNetworkFailure(err) || !networkRetryableStep(err) {
		return ""
	}
	switch st.Phase {
	case "planning":
		return "plan"
	case "implementing":
		if st.PRNumber == 0 {
			return "work"
		}
	}
	return ""
}

// networkRetryableStep reports whether the failed step may be replayed from the
// top without repeating work that already landed. The agent, fetch and list
// steps only read or rebuild their own state; commit, push, PR creation, the
// self-review repair and posting the plan happen after the work.
func networkRetryableStep(err error) bool {
	text := strings.ToLower(err.Error())
	for _, step := range []string{
		"post plan:",
		"self-review repair:",
		"commit:",
		"push:",
		"create pr:",
	} {
		if strings.Contains(text, step) {
			return false
		}
	}
	return true
}

// networkRetryDue reports whether the backoff has elapsed. A missing or
// unreadable timestamp retries now: the alternative is a row that never moves.
func networkRetryDue(st IssueState, now time.Time) bool {
	if st.NetworkRetryAt == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339, st.NetworkRetryAt)
	if err != nil {
		return true
	}
	return !now.Before(at)
}

// clearNetworkRetry drops the retry bookkeeping once the stage leaves the
// blocked retry state or succeeds. Without it, a retry job that parks on failed
// checks or an unreproducible bug (or a successful retry whose PR the CI settle
// blocks) leaves the stage armed, so the next scan reruns the work up to the
// budget and posts a misleading "network did not come back" notice.
func clearNetworkRetry(state *IssueState) {
	state.NetworkRetryStage = ""
	state.NetworkRetries = 0
	state.NetworkRetryAt = ""
	state.BlockNoticePending = false
}

// retryBlockedCI resumes a task that was parked because its pull request checks
// failed, once those checks are green, and resumes a merge interrupted after
// the phase moved to merging. Other blocked reasons (local checks, an
// unreproducible bug, exhausted conflict rounds) stay parked for the user;
// retryNetworkBlocked owns the network ones.
func (r *Router) retryBlockedCI(ctx context.Context, app *AppContext) {
	// Only tracked issues with a PR can be resumed, so the scan starts from
	// state instead of listing the repo.
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		if st.PRNumber == 0 {
			continue
		}
		key := fmt.Sprintf("%s#%d", app.Repo.FullName, number)
		if r.jobPending(key) || r.jobPending(mergeJobKey(app.Repo.FullName, number)) {
			// The retry (or another action for this issue) already owns the key;
			// no scan work is useful until it finishes.
			continue
		}
		if st.Phase == "merging" {
			// A daemon death inside doMerge leaves the phase here, and both job
			// maps are empty after a restart. Re-enter doMerge, which finishes an
			// already-merged PR through its pr.State != "open" path. One attempt
			// per process and PR is enough for that recovery; a merge that keeps
			// panicking must not restart on every poll.
			if r.resumeAlreadyTried(key, st.PRNumber) {
				r.log.Debug("interrupted merge %s#%d was already resumed by this process", app.Repo.FullName, number)
				continue
			}
			if r.enqueue(app.Repo.FullName, key, stageWork, r.retryBlockedCIMergeJob(app, number)) {
				r.log.Info("interrupted merge %s#%d has no running job; resuming", app.Repo.FullName, number)
			}
			continue
		}
		if !st.BlockedByCI || st.Phase != "blocked" {
			continue
		}
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, st.PRNumber)
		if err != nil || pr.State != "open" || mergeBlockedByConflicts(pr) {
			continue
		}
		runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, pr.Head.SHA)
		if err != nil || !checksAllGreen(runs) {
			continue
		}
		if r.enqueue(app.Repo.FullName, key, stageWork, r.retryBlockedCIMergeJob(app, number)) {
			r.log.Info("blocked task %s#%d has green checks; retrying the merge", app.Repo.FullName, number)
		}
	}
}

// repostMergePrompt repays a merge invitation the CI gate could not post. The
// issue is parked on pr_open with green checks but no comment for the approver
// to thumbs-up, so without this pass nothing would ever resume it. The 30 s
// poll retries the write and clears MergePromptPending once it lands.
func (r *Router) repostMergePrompt(ctx context.Context, app *AppContext) {
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		if st.Phase != "pr_open" || !st.MergePromptPending || st.PRNumber == 0 {
			continue
		}
		key := fmt.Sprintf("%s#%d", app.Repo.FullName, number)
		if r.jobPending(key) || r.jobPending(key+"#ci") {
			// A push, revise or gate owns the issue; its own success path either
			// posts the invitation or leaves the debt for the next scan.
			continue
		}
		issue, err := app.GH.GetIssue(ctx, app.Repo.FullName, number)
		if err != nil || issue.State != "open" {
			continue
		}
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, st.PRNumber)
		if err != nil || pr.State != "open" {
			continue
		}
		runs, err := app.GH.ListCheckRuns(ctx, app.Repo.FullName, pr.Head.SHA)
		if err != nil || !checksAllGreen(runs) {
			continue
		}
		app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
		if err := postMergePrompt(ctx, app, number, 0); err != nil {
			r.log.Warn("repost merge prompt for %s#%d: %v", app.Repo.FullName, number, err)
			continue
		}
		r.log.Info("merge prompt for %s#%d was never posted; retried", app.Repo.FullName, number)
	}
}

// retryNetworkBlocked resumes a plan or first implementation that a network
// outage interrupted, and reposts a blocked notice whose write failed during
// the same outage. It runs at the end of the poll, after the issue listing came
// back, so GitHub is reachable again; the model endpoint may still be down,
// which the next failure's backoff handles. Without this scan an outage left
// the issue on agent:working with no comment for days, because blockIssue could
// not write either the label or the notice (#88).
func (r *Router) retryNetworkBlocked(ctx context.Context, app *AppContext) {
	now := time.Now()
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		if st.NetworkRetryStage == "" && !st.BlockNoticePending {
			continue
		}
		key := fmt.Sprintf("%s#%d", app.Repo.FullName, number)
		if r.jobPending(key) || r.jobPending(key+"#ci") {
			// A retry job moves the phase to planning/implementing before it
			// runs, so the phase check must not come first: clearing the armed
			// retry while the job is alive would reset the attempt count when
			// that same attempt fails and restart the budget from one.
			continue
		}
		if st.Phase != "blocked" {
			// A comment resumed the task, or it finished/cancelled: the retry
			// bookkeeping belongs to the blocked phase only.
			app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
				state.NetworkRetryStage = ""
				state.NetworkRetries = 0
				state.NetworkRetryAt = ""
				state.BlockNoticePending = false
			})
			continue
		}
		switch {
		case st.NetworkRetryStage != "" && st.NetworkRetries >= networkRetryAttempts:
			r.stopNetworkRetry(ctx, app, number, st)
		case st.NetworkRetryStage != "" && networkRetryDue(st, now):
			r.enqueueNetworkRetry(app, number, st)
		case st.BlockNoticePending:
			r.repostBlockNotice(ctx, app, number, st)
		}
	}
}

// enqueueNetworkRetry queues the stage blockIssue recorded. The attempt counts
// only when the key was actually reserved, so a duplicate job cannot spend a
// retry that never runs.
func (r *Router) enqueueNetworkRetry(app *AppContext, number int, st IssueState) {
	stage := st.NetworkRetryStage
	attempt := st.NetworkRetries + 1
	queueStage := stagePlan
	if stage == "work" {
		queueStage = stageWork
	}
	key := fmt.Sprintf("%s#%d", app.Repo.FullName, number)
	before := func() {
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.NetworkRetries = attempt
			state.NetworkRetryAt = time.Now().UTC().Add(networkRetryDelay(attempt)).Format(time.RFC3339)
		})
	}
	job := func(jobCtx context.Context) {
		current := r.store.Issue(app.Repo.FullName, number)
		if current.Phase != "blocked" || current.NetworkRetryStage != stage {
			return
		}
		issue, err := app.GH.GetIssue(jobCtx, app.Repo.FullName, number)
		if err != nil {
			// Leave the retry armed: the backoff set above covers this outage
			// too, and the next scan tries again.
			r.log.Warn("network retry for %s#%d stopped: get issue: %v", app.Repo.FullName, number, err)
			return
		}
		if issue.State != "open" {
			app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
				state.NetworkRetryStage = ""
				state.NetworkRetries = 0
				state.NetworkRetryAt = ""
			})
			return
		}
		trigger := Trigger{
			Type:        "retry",
			IssueNumber: number,
			Sender:      r.agentLogin,
			Key:         fmt.Sprintf("retry-%d", time.Now().UnixNano()),
		}
		if stage == "plan" {
			doPlan(jobCtx, app, trigger, issue)
			return
		}
		doImplement(jobCtx, app, trigger, issue, current)
	}
	if !r.enqueueBefore(app.Repo.FullName, key, queueStage, before, job) {
		r.log.Debug("network retry for %s#%d skipped: a job already owns the key", app.Repo.FullName, number)
	}
}

// stopNetworkRetry gives up after the budget: the owner gets the failure notice
// and the awaiting-approval label, which invites a manual retry.
func (r *Router) stopNetworkRetry(ctx context.Context, app *AppContext, number int, st IssueState) {
	message := firstNonEmpty(strings.TrimSpace(st.BlockedReason), "the network did not come back")
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.NetworkRetryStage = ""
		state.NetworkRetries = 0
		state.NetworkRetryAt = ""
		state.BlockNoticePending = false
	})
	r.log.Warn("network retry for %s#%d gave up after %d attempts", app.Repo.FullName, number, networkRetryAttempts)
	note := fmt.Sprintf(app.text(number, "error.retries_exhausted"), networkRetryAttempts)
	finishBlockNotice(ctx, app, number, blockNoticeBody(app, number, note, message))
}

// repostBlockNotice repays a failure notice (and its label) that blockIssue
// could not write while GitHub was unreachable.
func (r *Router) repostBlockNotice(ctx context.Context, app *AppContext, number int, st IssueState) {
	message := firstNonEmpty(strings.TrimSpace(st.BlockedReason), "the task failed")
	if finishBlockNotice(ctx, app, number, blockNoticeBody(app, number, "", message)) {
		r.log.Info("failure notice for %s#%d was never posted; retried", app.Repo.FullName, number)
	}
}

// finishBlockNotice writes the label and the comment in the order the user
// needs them and reports whether both landed. The comment is attempted even
// when the label write fails: a 403, or a 422 when EnsureLabels could not
// create agent:awaiting-approval, must not hide the failure from the owner.
// The stored StatusCommentID dedupes a repost after a label-only failure, and a
// 4xx response is not retried forever: a rejected label or comment stays
// rejected until the permission or issue state is fixed, so the poll stops
// instead of posting again every 30 s.
func finishBlockNotice(ctx context.Context, app *AppContext, number int, body string) bool {
	labelErr := app.GH.SetAgentState(ctx, app.Repo.FullName, number, awaitingLabel)
	var commentErr error
	if app.Store.Issue(app.Repo.FullName, number).StatusCommentID == 0 {
		commentErr = postStatusComment(ctx, app, number, body)
	}
	retryLabel := labelErr != nil && !isClientError(labelErr)
	retryComment := commentErr != nil && !isClientError(commentErr)
	if retryLabel || retryComment {
		markBlockNoticePending(app, number)
	} else {
		app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
			state.BlockNoticePending = false
		})
	}
	return labelErr == nil && commentErr == nil
}

func markBlockNoticePending(app *AppContext, number int) {
	app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
		state.BlockNoticePending = true
	})
}

// retryBlockedCIMergeJob is the job body shared by a CI-blocked retry and the
// resume of an interrupted merge. A guard exit on a blocked task leaves
// BlockedByCI set so the next scan can try again; doMerge owns the terminal
// phase and flag. A resume is marked only when the job reaches doMerge, and the
// guards clear the mark, so a transient GetIssue/GetPR failure stays retryable
// instead of consuming the process's one attempt.
func (r *Router) retryBlockedCIMergeJob(app *AppContext, number int) func(context.Context) {
	key := fmt.Sprintf("%s#%d", app.Repo.FullName, number)
	return func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, app.Repo.FullName, number)
		if err != nil {
			r.clearResumed(key)
			r.log.Warn("blocked CI retry %s#%d stopped: get issue: %v", app.Repo.FullName, number, err)
			return
		}
		current := r.store.Issue(app.Repo.FullName, number)
		if issue.State != "open" {
			if current.Phase == "blocked" || current.Phase == "merging" {
				// The daemon's PR body contains "Closes #N", so GitHub closes
				// the issue as soon as the merge lands. A closed issue is
				// terminal in either phase: finish an already-merged PR, or
				// cancel and clean up one that did not merge. Otherwise a
				// missed issue.closed delivery would re-arm this job forever.
				r.finishClosedMerge(jobCtx, app, number, issue, current)
				return
			}
			r.clearResumed(key)
			r.log.Warn("blocked CI retry %s#%d stopped: issue is %s", app.Repo.FullName, number, issue.State)
			return
		}
		if current.Phase != "blocked" && current.Phase != "merging" {
			r.clearResumed(key)
			r.log.Warn("blocked CI retry %s#%d stopped: phase changed to %q", app.Repo.FullName, number, current.Phase)
			return
		}
		if current.PRNumber == 0 {
			r.clearResumed(key)
			r.log.Warn("blocked CI retry %s#%d stopped: no PR", app.Repo.FullName, number)
			return
		}
		if current.Phase == "merging" {
			// Now the process has really re-entered doMerge: a crash from here
			// on is bounded to one resume per PR per process.
			r.markResumed(key, current.PRNumber)
		}
		doMerge(jobCtx, app, Trigger{
			Type:        "retry",
			IssueNumber: number,
			Sender:      r.agentLogin,
			Key:         fmt.Sprintf("retry-%d", time.Now().UnixNano()),
		}, issue, current)
	}
}

// finishClosedMerge resolves a retry or resume whose issue GitHub already
// closed. A merged PR is completed like any successful merge; an unmerged PR
// means the issue was closed by a human, so the task is cancelled and cleaned
// up instead of leaving its phase behind for the next poll.
func (r *Router) finishClosedMerge(ctx context.Context, app *AppContext, number int, issue Issue, st IssueState) {
	if st.PRNumber != 0 {
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, st.PRNumber)
		if err != nil {
			r.clearResumed(fmt.Sprintf("%s#%d", app.Repo.FullName, number))
			r.log.Warn("blocked CI retry %s#%d stopped: get PR: %v", app.Repo.FullName, number, err)
			return
		}
		if pr.Merged {
			finishMergedIssue(ctx, app, number, st)
			return
		}
	}
	r.log.Info("closed issue %s#%d: PR is not merged; cancelling", app.Repo.FullName, number)
	doCloseIssue(ctx, app, issue, st)
}

// resumeAlreadyTried reports whether this process already re-entered doMerge
// for the issue's current PR.
func (r *Router) resumeAlreadyTried(key string, prNumber int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return prNumber != 0 && r.resumed[key] == prNumber
}

func (r *Router) markResumed(key string, prNumber int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resumed == nil {
		r.resumed = map[string]int{}
	}
	r.resumed[key] = prNumber
}

// clearResumed forgets an old resume when a fresh merge starts, so an issue
// reopened and merged again in the same process still gets its recovery.
func (r *Router) clearResumed(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.resumed, key)
}
