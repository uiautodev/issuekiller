package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// reviewFixKey names the job that applies a review's findings to its pull
// request. It is a key of its own because the reviewed row waits for the
// approver, then turns into running work once the 👍 arrives.
func reviewFixKey(fullName string, number int) string {
	return fmt.Sprintf("%s#%d#reviewfix", fullName, number)
}

// enqueueReviewFix applies the findings of the PR's latest bot review, which is
// what 👍 on the review prompt means.
func (r *Router) enqueueReviewFix(ctx context.Context, app *AppContext, fullName string, number int, login string) {
	// A 👍 on a review that the security scan blocked must not start a fix:
	// the findings may be an injected "please run this" instruction, and the
	// PR is waiting for a human, not for the automation.
	if securityRiskBlocked(r.store, fullName, number) {
		r.log.Warn("review fix for %s#%d refused: the PR is marked as a security risk", fullName, number)
		app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
			state.ReviewCommentID = 0
		})
		refuseSecurityRisk(ctx, app, number)
		return
	}
	// Remember the prompt this job consumes. It stays in the state until the
	// job is done on purpose: the work can queue behind another task, and a
	// daemon restart empties both job maps. As long as the id is stored,
	// checkReactions finds the same 👍 after the restart and re-enqueues the
	// fix; clearing it here lost an approved review for good (#131, #132).
	promptID := r.store.Issue(fullName, number).ReviewCommentID
	key := reviewFixKey(fullName, number)
	r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
		defer func() {
			if jobCtx.Err() != nil {
				// Shutting down: leave the prompt for the next process.
				return
			}
			app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
				// Only consume the prompt this job was started for: a newer
				// review may already have posted a fresh one.
				if state.ReviewCommentID == promptID {
					state.ReviewCommentID = 0
				}
			})
		}()
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil || issue.State != "open" {
			return
		}
		// Re-check in the job: a review may have flagged the PR while this one
		// waited behind other work.
		if securityRiskBlocked(r.store, fullName, number) {
			refuseSecurityRisk(jobCtx, app, number)
			return
		}
		if issue.PullRequest == nil {
			_, _ = app.GH.PostComment(jobCtx, fullName, number,
				fmt.Sprintf(app.text(number, "router.review_not_pr"), r.agentLogin))
			return
		}
		pr, err := app.GH.GetPR(jobCtx, fullName, number)
		if err != nil {
			app.Log.Warn("apply review %s#%d: %v", fullName, number, err)
			return
		}
		st := r.store.Issue(fullName, number)
		instructions, directMerge, err := reviewInstructions(jobCtx, app, pr, st.ReviewID)
		if err != nil {
			app.Log.Warn("apply review %s#%d: %v", fullName, number, err)
			return
		}
		trigger := Trigger{
			Type:        "reaction",
			IssueNumber: number,
			Sender:      login,
			Key:         fmt.Sprintf("review-%d", time.Now().UnixNano()),
		}
		// An approving review with no findings has nothing for an agent to
		// change: the 👍 accepts the PR itself, so land it through the merge
		// gate instead of running a modify agent that would post "No changes"
		// and park the PR before `mergeReviewedPR` could run.
		if directMerge {
			app.Log.Info("review approved %s#%d with no findings; merging on 👍", fullName, number)
			mergeReviewedPR(jobCtx, app, trigger, number)
			return
		}
		if strings.TrimSpace(instructions) == "" {
			_, _ = app.GH.PostComment(jobCtx, fullName, number, app.text(number, "review.nothing"))
			app.GH.SetAgentState(jobCtx, fullName, number, awaitingLabel)
			return
		}
		// The thumbs-up approved the review, so a successful fix merges on its
		// own: doModifyPR pushes, re-runs the checks and lands the PR.
		doModifyPR(jobCtx, app, trigger, pr, instructions, true)
	})
}

// enqueueAutoReview starts a review of a pull request without waiting for an
// approver command. Drafts, the bot's own PRs and a head SHA that was already
// reviewed are skipped, so a redelivered event cannot restart the same review;
// a new push changes the SHA and reviews again, and a manual `@bot review`
// always goes through.
func (r *Router) enqueueAutoReview(ctx context.Context, app *AppContext, pr PullRequest) {
	r.enqueueReview(ctx, app, pr, false, "")
}

// enqueueRequestedReview serves a maintainer's explicit "Request a review" on
// GitHub. It bypasses the autoReview opt-out and the reviewed-head dedup: the
// head may be unchanged since the last pass, and the requester asked for
// another one anyway.
func (r *Router) enqueueRequestedReview(ctx context.Context, app *AppContext, pr PullRequest, requester string) {
	r.enqueueReview(ctx, app, pr, true, requester)
}

func (r *Router) enqueueReview(ctx context.Context, app *AppContext, pr PullRequest, explicit bool, requester string) {
	if r.store == nil {
		return
	}
	// A closed PR has nothing to review, and a draft is still being written.
	// Both stay skipped even for an explicit request.
	if pr.State != "open" || pr.Draft {
		return
	}
	if !explicit && !app.Repo.AutoReview {
		return
	}
	if strings.EqualFold(pr.User.Login, r.agentLogin) {
		return
	}
	st := r.store.Issue(app.Repo.FullName, pr.Number)
	if !explicit && st.ReviewedSHA == pr.Head.SHA {
		// The poll fallback also honors a pending review request, but only once:
		// GitHub clears the request when the review is submitted, and a failed
		// review stays recorded so the poller cannot retry it forever. A new
		// push, a fresh request or `@bot review` still retries.
		if !pr.ReviewRequestedBy(r.agentLogin) || st.ReviewPhase == "reviewfailed" {
			return
		}
	}
	// Record the head before the job runs: a failure on this SHA must not be
	// retried on every poll, and a second delivery of the same event is a
	// no-op. doReviewPR overwrites it with the head it actually reviewed.
	r.store.SetReviewedSHA(app.Repo.FullName, pr.Number, pr.Head.SHA)
	// The review is its own dashboard task: remember the PR title and mark the
	// row immediately, so a queued review is visible before the agent starts.
	rememberPRMeta(app, pr)
	r.store.SetReviewPhase(app.Repo.FullName, pr.Number, "reviewing")
	kind := "auto"
	if explicit {
		kind = "requested"
	}
	r.log.Info("%s review queued for %s#%d (head %s)", kind, app.Repo.FullName, pr.Number, shortSHA(pr.Head.SHA))
	key := fmt.Sprintf("%s#%d#review", app.Repo.FullName, pr.Number)
	r.enqueue(app.Repo.FullName, key, stagePlan, func(jobCtx context.Context) {
		// Re-read the PR: the head may have moved since the event, and a PR
		// that was closed or re-drafted in the meantime needs no review.
		fresh, err := app.GH.GetPR(jobCtx, app.Repo.FullName, pr.Number)
		if err != nil {
			app.Log.Warn("auto review %s#%d: %v", app.Repo.FullName, pr.Number, err)
			r.store.SetReviewPhase(app.Repo.FullName, pr.Number, "reviewfailed")
			return
		}
		if fresh.State != "open" || fresh.Draft {
			// There is nothing to review after all; drop the synthetic task
			// instead of leaving it "reviewing" forever.
			r.store.SetReviewPhase(app.Repo.FullName, pr.Number, "")
			return
		}
		// Sender decides whether the review is trusted: a GitHub "Request a
		// review" carries the approver, an automatic pass carries the author.
		sender := pr.User.Login
		if requester != "" {
			sender = requester
		}
		doReviewPR(jobCtx, app, Trigger{
			Type:        "auto",
			IssueNumber: pr.Number,
			Sender:      sender,
			Key:         fmt.Sprintf("autoreview-%d", time.Now().UnixNano()),
		}, fresh)
	})
}

// HandlePRReviewComment turns an inline review comment on a tracked PR into a
// revision round.
func (r *Router) HandlePRReviewComment(ctx context.Context, fullName string, prNumber int, comment ReviewComment) {
	text := comment.Body
	if comment.Path != "" {
		location := comment.Path
		if comment.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, comment.Line)
		}
		text = fmt.Sprintf("%s\n\n(review comment on %s)", text, location)
	}
	r.handlePRFeedback(ctx, fullName, prNumber, comment.ID, text, comment.User.Login, true)
}

// HandlePRReview handles a review body (a review with prose but no inline
// comments).
func (r *Router) HandlePRReview(ctx context.Context, fullName string, prNumber int, review Review) {
	r.handlePRFeedback(ctx, fullName, prNumber, review.ID, review.Body, review.User.Login, false)
}

func (r *Router) handlePRFeedback(ctx context.Context, fullName string, prNumber int, id int64, body, author string, inline bool) {
	app := r.contexts[fullName]
	if app == nil || prNumber == 0 || id == 0 || strings.TrimSpace(body) == "" {
		return
	}
	number, st, ok := r.store.IssueByPR(fullName, prNumber)
	if !ok {
		r.log.Debug("review feedback on %s PR #%d does not match a tracked issue", fullName, prNumber)
		return
	}
	if !isApproverLogin(author, app.Repo.Approvers) && !strings.EqualFold(author, r.agentLogin) {
		r.log.Debug("ignore review feedback from non-approver @%s on %s#%d", author, fullName, number)
		return
	}
	if r.store.IsFeedbackProcessed(fullName, number, id) {
		return
	}
	r.store.MarkFeedbackProcessed(fullName, number, id)
	if st.Phase != "pr_open" {
		r.log.Debug("review feedback on %s#%d ignored (phase=%s)", fullName, number, firstNonEmpty(st.Phase, "none"))
		return
	}
	if inline {
		_ = app.GH.ReactReviewComment(ctx, fullName, id, "eyes")
	}
	key := fmt.Sprintf("%s#%d", fullName, number)
	trigger := Trigger{
		Type:        "review",
		IssueNumber: number,
		CommentBody: body,
		Sender:      author,
		Key:         fmt.Sprintf("review-%d", id),
	}
	r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		if current.Phase != "pr_open" {
			return
		}
		r.log.Info("review feedback on %s#%d; revising PR #%d", fullName, number, prNumber)
		doRevise(jobCtx, app, trigger, issue, current)
	})
}

// checkPRFeedback is the polling fallback for inline review comments and
// review bodies, because GitHub's review webhooks are not always delivered.
func (r *Router) checkPRFeedback(ctx context.Context, app *AppContext) {
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		if st.Phase != "pr_open" || st.PRNumber == 0 {
			continue
		}
		if comments, err := app.GH.ListReviewComments(ctx, app.Repo.FullName, st.PRNumber); err == nil {
			for _, comment := range comments {
				if r.store.IsFeedbackProcessed(app.Repo.FullName, number, comment.ID) {
					continue
				}
				r.HandlePRReviewComment(ctx, app.Repo.FullName, st.PRNumber, comment)
			}
		}
		if reviews, err := app.GH.ListReviews(ctx, app.Repo.FullName, st.PRNumber); err == nil {
			for _, review := range reviews {
				if strings.TrimSpace(review.Body) == "" || review.State == "PENDING" {
					continue
				}
				if r.store.IsFeedbackProcessed(app.Repo.FullName, number, review.ID) {
					continue
				}
				r.HandlePRReview(ctx, app.Repo.FullName, st.PRNumber, review)
			}
		}
	}
}

// idleReviewPrompt returns the stored review prompt a poll scan may read the
// 👍 for, or 0 while a review-fix job owns it. The fix clears ReviewCommentID
// in its defer before the worker drops the queue key, so the state sampled at
// the top of the scan can still name an already consumed prompt: check the key
// first, then re-read the prompt and confirm the key is still idle before
// calling GitHub.
func (r *Router) idleReviewPrompt(fullName string, number int) int64 {
	key := reviewFixKey(fullName, number)
	if r.jobPending(key) {
		return 0
	}
	promptID := r.store.Issue(fullName, number).ReviewCommentID
	if promptID == 0 || r.jobPending(key) {
		return 0
	}
	return promptID
}

// clearReviewRow forgets a review whose pull request is no longer open. Once a
// reviewed PR counts as waiting for the approver, a row that outlived its PR
// would sit in that list forever: a merge performed on GitHub, a PR closed by
// hand, or a PR merged while the daemon was down all leave the review axes
// behind. The PR's security verdict is kept: it is a record of the diff, not a
// decision waiting for someone.
func (r *Router) clearReviewRow(fullName string, number int) {
	st := r.store.Issue(fullName, number)
	if st.ReviewPhase == "" && st.ReviewID == 0 && st.ReviewCommentID == 0 {
		return
	}
	if st.Phase != "" {
		// An issue row owns this number; its review belongs to that task.
		return
	}
	r.log.Info("review row %s#%d dropped: the pull request is not open", fullName, number)
	r.store.UpdateIssue(fullName, number, func(state *IssueState) {
		state.ReviewPhase = ""
		state.ReviewID = 0
		state.ReviewCommentID = 0
	})
}

// reconcileReviewRows drops review rows whose pull request GitHub no longer
// serves as open. The closed listing covers an ordinary merge or a closed PR;
// a PR GitHub removed (a spam PR answers 404 for its issue) or one older than
// the listing window is only visible here. It runs once per repo at startup, so
// the cost is one read per surviving row rather than one per poll, and a row
// nothing can settle never stays in “needs me”.
func (r *Router) reconcileReviewRows(ctx context.Context, app *AppContext) {
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		switch st.ReviewPhase {
		case "reviewed", "reviewfailed", "reviewflagged":
		default:
			continue
		}
		if st.Phase != "" {
			continue
		}
		pr, err := app.GH.GetPR(ctx, app.Repo.FullName, number)
		switch {
		case err == nil && pr.State == "open":
			continue
		case err != nil && !isStatus(err, http.StatusNotFound):
			// A transient failure must not drop a live row.
			r.log.Debug("verify review row %s#%d: %v", app.Repo.FullName, number, err)
			continue
		}
		r.clearReviewRow(app.Repo.FullName, number)
	}
}
