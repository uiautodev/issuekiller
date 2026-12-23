package main

import (
	"context"
	"strings"
)

func isApproverLogin(login string, approvers []string) bool {
	for _, candidate := range approvers {
		if strings.EqualFold(candidate, login) {
			return true
		}
	}
	return false
}

func hasThumbsUp(reactions []Reaction, login string) bool {
	for _, reaction := range reactions {
		if reaction.Content == "+1" && strings.EqualFold(reaction.User.Login, login) {
			return true
		}
	}
	return false
}

// HandleReaction turns an approver's 👍 into an action: on the plan comment
// it approves the plan, on the PR-announcement comment it merges. The
// reaction is re-read from GitHub so a relay cannot forge it.
func (r *Router) HandleReaction(ctx context.Context, fullName string, number int, commentID int64, reactor, content string) {
	app := r.contexts[fullName]
	if app == nil || number == 0 || commentID == 0 || content != "+1" {
		return
	}
	st := r.store.Issue(fullName, number)
	statusID := st.StatusCommentID
	if statusID == 0 && st.Phase == "blocked" && st.NetworkRetryStage == "" && !st.BlockNoticePending {
		statusID = r.latestStatusCommentID(ctx, app, number)
	}
	// An armed network retry leaves the row blocked without a status comment on
	// purpose: the newest bot comment is the plan the owner already approved,
	// and a 👍 on it would restart the work immediately, bypassing both the
	// backoff and the attempt budget. A notice still owed (the comment write
	// failed) has the same problem: adopting the plan would restart the work
	// and the retry scan would then drop the debt. The poll applies the same
	// guard, but the reaction webhook is not always paired with a poll before
	// it acts.
	if st.NetworkRetryStage == "" && statusID != 0 && statusID == commentID {
		login, ok := r.reactionApprover(ctx, app, fullName, number, commentID, reactor)
		if !ok {
			return
		}
		r.ackReaction(ctx, app, commentID)
		app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
			state.StatusCommentID = 0
		})
		r.log.Info("retry accepted by 👍 from @%s on %s#%d", login, fullName, number)
		r.enqueueApprove(ctx, app, fullName, number, login)
		return
	}
	if st.ReviewCommentID != 0 && st.ReviewCommentID == commentID {
		login, ok := r.reactionApprover(ctx, app, fullName, number, commentID, reactor)
		if !ok {
			return
		}
		r.ackReaction(ctx, app, commentID)
		r.log.Info("review accepted by 👍 from @%s on %s#%d; applying the findings", login, fullName, number)
		r.enqueueReviewFix(ctx, app, fullName, number, login)
		return
	}
	if st.PlanCommentID != commentID && st.PRCommentID != commentID {
		r.log.Debug("ignore 👍 on %s#%d comment %d (phase=%s)", fullName, number, commentID, firstNonEmpty(st.Phase, "none"))
		return
	}
	login, ok := r.reactionApprover(ctx, app, fullName, number, commentID, reactor)
	if !ok {
		return
	}
	switch {
	case st.Phase == "awaiting_approval" && st.PlanCommentID == commentID:
		r.ackReaction(ctx, app, commentID)
		r.log.Info("plan approved by 👍 from @%s on %s#%d", login, fullName, number)
		r.enqueueApprove(ctx, app, fullName, number, login)
	case st.Phase == "pr_open" && st.PRCommentID == commentID:
		r.ackReaction(ctx, app, commentID)
		r.log.Info("merge approved by 👍 from @%s on %s#%d", login, fullName, number)
		r.enqueueMerge(app, fullName, number, login)
	default:
		r.log.Debug("ignore 👍 on %s#%d comment %d (phase=%s)", fullName, number, commentID, firstNonEmpty(st.Phase, "none"))
	}
}

// reactionApprover checks that the 👍 author may approve (an approver or the
// bot itself) and that the reaction sits on commentID, logging the reason when
// it does not.
func (r *Router) reactionApprover(ctx context.Context, app *AppContext, fullName string, number int, commentID int64, reactor string) (string, bool) {
	if !isApproverLogin(reactor, app.Repo.Approvers) && !strings.EqualFold(reactor, r.agentLogin) {
		r.log.Debug("ignore 👍 from non-approver @%s on %s#%d", reactor, fullName, number)
		return "", false
	}
	login, ok := r.commentThumbsUp(ctx, app, commentID)
	if !ok {
		r.log.Debug("👍 from @%s not on comment %d yet", reactor, commentID)
		return "", false
	}
	return login, true
}

// latestStatusCommentID returns the newest comment the daemon wrote on the
// issue. A blocked issue normally carries that id in the state, but state
// written by an older build (or a crash between posting and saving) does not,
// and the 👍 already sitting on that comment must still retry the task.
func (r *Router) latestStatusCommentID(ctx context.Context, app *AppContext, number int) int64 {
	comments, err := app.GH.ListComments(ctx, app.Repo.FullName, number)
	if err != nil {
		r.log.Debug("list comments for %s#%d: %v", app.Repo.FullName, number, err)
		return 0
	}
	for i := len(comments) - 1; i >= 0; i-- {
		if hasAgentMarker(comments[i].Body) {
			return comments[i].ID
		}
	}
	return 0
}

// ackReaction answers an accepted 👍 with 👀 so the approver sees that the
// daemon picked the reaction up immediately, before the work finishes.
func (r *Router) ackReaction(ctx context.Context, app *AppContext, commentID int64) {
	if err := app.GH.ReactComment(ctx, app.Repo.FullName, commentID, "eyes"); err != nil {
		r.log.Debug("ack 👍 on comment %d: %v", commentID, err)
	}
}

// shouldSkipComment de-duplicates comment deliveries, except when the event is
// an edit that must be reconsidered.
func (r *Router) shouldSkipComment(fullName string, trigger Trigger) bool {
	return !trigger.Reprocess && r.store.IsCommentProcessed(fullName, trigger.IssueNumber, trigger.CommentID)
}

// commentThumbsUp returns an approver who reacted 👍 to the comment.
func (r *Router) commentThumbsUp(ctx context.Context, app *AppContext, commentID int64) (string, bool) {
	if commentID == 0 {
		return "", false
	}
	reactions, err := app.GH.ListCommentReactions(ctx, app.Repo.FullName, commentID)
	if err != nil {
		r.log.Debug("list reactions for comment %d: %v", commentID, err)
		return "", false
	}
	for _, reaction := range reactions {
		if reaction.Content != "+1" {
			continue
		}
		login := reaction.User.Login
		if isApproverLogin(login, app.Repo.Approvers) || strings.EqualFold(login, r.agentLogin) {
			return login, true
		}
	}
	return "", false
}

// checkReactions is the polling fallback for 👍 approvals: reactions do not
// bump an issue's updated_at, so these issues need their own scan.
func (r *Router) checkReactions(ctx context.Context, app *AppContext) {
	// Only tracked issues can carry a reaction target, so walk the state instead
	// of listing every open issue. The listing itself was the daemon's biggest
	// API consumer: 7 repos x all open issues x every 30 s exhausted the token's
	// hourly quota, and a rate-limited poller cannot see a 👍 at all.
	for _, number := range app.Store.IssueNumbers(app.Repo.FullName) {
		st := r.store.Issue(app.Repo.FullName, number)
		// A reviewed PR is not in a task phase, and the reaction webhook is not
		// always delivered, so check the review prompt on every scan. While the
		// fix already owns the prompt (queued or running), do not read it again:
		// the job clears the id when it is done, and a restart empties the maps
		// so the same 👍 re-enqueues the fix instead of being lost.
		if promptID := r.idleReviewPrompt(app.Repo.FullName, number); promptID != 0 {
			if login, ok := r.commentThumbsUp(ctx, app, promptID); ok {
				r.ackReaction(ctx, app, promptID)
				r.log.Info("review accepted by 👍 from @%s on %s#%d (poll)", login, app.Repo.FullName, number)
				r.enqueueReviewFix(ctx, app, app.Repo.FullName, number, login)
				continue
			}
		}
		// A network retry deliberately leaves the blocked row without a status
		// comment. Adopting the newest bot comment here would find the plan the
		// owner already approved and restart the work immediately, bypassing
		// both the backoff and the attempt budget. A notice still owed has the
		// same problem, so it must not resurrect the plan either.
		if st.Phase == "blocked" && st.NetworkRetryStage == "" {
			statusID := st.StatusCommentID
			if statusID == 0 && !st.BlockNoticePending {
				statusID = r.latestStatusCommentID(ctx, app, number)
				if statusID != 0 {
					app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
						state.StatusCommentID = statusID
					})
				}
			}
			if login, ok := r.commentThumbsUp(ctx, app, statusID); ok {
				r.ackReaction(ctx, app, statusID)
				app.Store.UpdateIssue(app.Repo.FullName, number, func(state *IssueState) {
					state.StatusCommentID = 0
				})
				r.log.Info("retry accepted by 👍 from @%s on %s#%d (poll)", login, app.Repo.FullName, number)
				r.enqueueApprove(ctx, app, app.Repo.FullName, number, login)
				continue
			}
		}
		switch st.Phase {
		case "awaiting_approval":
			if login, ok := r.commentThumbsUp(ctx, app, st.PlanCommentID); ok {
				r.ackReaction(ctx, app, st.PlanCommentID)
				r.log.Info("plan approved by 👍 from @%s on %s#%d (poll)", login, app.Repo.FullName, number)
				r.enqueueApprove(ctx, app, app.Repo.FullName, number, login)
			}
		case "pr_open":
			if login, ok := r.commentThumbsUp(ctx, app, st.PRCommentID); ok {
				r.ackReaction(ctx, app, st.PRCommentID)
				r.log.Info("merge approved by 👍 from @%s on %s#%d (poll)", login, app.Repo.FullName, number)
				r.enqueueMerge(app, app.Repo.FullName, number, login)
			}
		}
	}
}
