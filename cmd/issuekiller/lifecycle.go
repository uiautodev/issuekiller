package main

import (
	"context"
	"fmt"
	"time"
)

// wasReopened reports whether an open issue left a terminal state. A done
// issue was closed by its merge, so still being open means it was reopened.
// A cancelled issue only resumes when the user had closed it (a cancel
// comment keeps the issue open).
func wasReopened(st IssueState) bool {
	return st.Phase == "done" || (st.Phase == "cancelled" && st.IssueClosed)
}

func closablePhase(phase string) bool {
	switch phase {
	case "new", "planning", "implementing", "awaiting_approval", "blocked", "pr_open", "cancelled":
		return true
	}
	return false
}

// HandleClosed cancels any work for an issue that was closed by the user and,
// when there is an open PR, closes it as well.
func (r *Router) HandleClosed(ctx context.Context, fullName string, issue Issue) {
	st := r.store.Issue(fullName, issue.Number)
	if !closablePhase(st.Phase) {
		r.log.Debug("closed issue %s#%d ignored (phase=%s)", fullName, issue.Number, firstNonEmpty(st.Phase, "none"))
		return
	}
	app := r.contexts[fullName]
	if app == nil {
		return
	}
	r.log.Info("issue %s#%d closed; cancelling task", fullName, issue.Number)
	app.Store.UpdateIssue(fullName, issue.Number, func(state *IssueState) {
		state.Phase = "cancelled"
		state.CancelledAt = nowISO()
	})
	r.cancelActive(fullName, issue.Number)
	// Cleanup must not queue behind long coding jobs: with maxParallel=1 the
	// PR would stay open and the label stale until the other issue finishes.
	go func() {
		jobCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		for _, jobKey := range issueJobKeys(fullName, issue.Number) {
			r.waitInactive(jobCtx, jobKey, 60*time.Second)
		}
		current := r.store.Issue(fullName, issue.Number)
		if current.Phase == "done" || current.Phase == "merging" {
			return
		}
		if fresh, err := app.GH.GetIssue(jobCtx, fullName, issue.Number); err == nil && fresh.State == "open" {
			return
		}
		doCloseIssue(jobCtx, app, issue, current)
	}()
}

// HandleReopened starts a fresh planning pass for cancelled issues, even when
// an older plan exists; done issues also start a new round.
func (r *Router) HandleReopened(ctx context.Context, fullName string, issue Issue) {
	st := r.store.Issue(fullName, issue.Number)
	if st.Phase != "cancelled" && st.Phase != "done" {
		return
	}
	app := r.contexts[fullName]
	if app == nil {
		return
	}
	r.log.Info("issue %s#%d reopened; resuming (was %s)", fullName, issue.Number, firstNonEmpty(st.Phase, "none"))
	if st.Phase == "done" {
		// A completed issue that is reopened starts a new round: the old PR is
		// merged, so a fresh plan and worktree are needed.
		app.Store.UpdateIssue(fullName, issue.Number, func(state *IssueState) {
			state.Phase = "new"
			state.PRNumber = 0
			state.PRURL = ""
			state.Branch = ""
			state.Worktree = ""
			state.SessionID = ""
			state.SessionIDs = nil
			state.MergedAt = ""
			state.IssueClosed = false
		})
	} else {
		// A cancelled round is over: its PR is closed and its worktree may be
		// gone. Leaving PRNumber set would re-arm "@bot merge" against the dead
		// PR once the fresh plan fails into blocked.
		app.Store.UpdateIssue(fullName, issue.Number, func(state *IssueState) {
			state.Phase = "new"
			state.CancelledAt = ""
			state.IssueClosed = false
			state.PRNumber = 0
			state.PRURL = ""
			state.Branch = ""
			state.Worktree = ""
			state.SessionID = ""
			state.SessionIDs = nil
			state.MergedAt = ""
			state.BlockedReason = ""
		})
	}
	r.HandleTrigger(ctx, fullName, Trigger{
		Type:        "issue",
		IssueNumber: issue.Number,
		Sender:      issue.User.Login,
		Key:         fmt.Sprintf("reopened-%d", time.Now().UnixNano()),
	})
}

func (r *Router) StartupScan(ctx context.Context) {
	for fullName, app := range r.contexts {
		r.log.Info("startup scan %s", fullName)
		issues, err := app.GH.ListOpenIssues(ctx, fullName, nil)
		if err != nil {
			r.log.Warn("startup scan %s: %v", fullName, err)
			continue
		}
		r.log.Debug("startup scan %s: %d open issues", fullName, len(issues))
		// The raw listing is used instead of ListIssues because a closed pull
		// request is what has to clear its review row, not just closed issues.
		if closed, closedErr := app.GH.ListIssuesAndPRs(ctx, fullName, "closed", nil); closedErr == nil {
			for _, item := range closed {
				if item.PullRequest != nil {
					r.clearReviewRow(fullName, item.Number)
					continue
				}
				if closablePhase(r.store.Issue(fullName, item.Number).Phase) {
					r.HandleClosed(ctx, fullName, item)
				}
			}
		}
		r.reconcileReviewRows(ctx, app)
		for _, issue := range issues {
			number := issue.Number
			st := r.store.Issue(fullName, number)
			if wasReopened(st) {
				r.HandleReopened(ctx, fullName, issue)
				continue
			}

			// A planning phase is resumed even when the trigger was a comment:
			// isRelevantIssue only looks at the body and assignees.
			resume := st.Phase == "planning" || ((st.Phase == "" || st.Phase == "new") && isRelevantIssue(issue, r.agentLogin))
			if resume {
				if st.Phase == "" {
					comments, listErr := app.GH.ListComments(ctx, fullName, number)
					if listErr == nil {
						ids := make([]int64, 0, len(comments))
						last := int64(0)
						for _, comment := range comments {
							ids = append(ids, comment.ID)
							last = comment.ID
						}
						app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
							state.Phase = "new"
							state.ProcessedComments = ids
							state.LastCommentID = last
						})
					}
				}
				r.log.Info("startup: planning %s#%d", fullName, number)
				r.HandleTrigger(ctx, fullName, Trigger{
					Type:        "issue",
					IssueNumber: number,
					Sender:      issue.User.Login,
					Key:         fmt.Sprintf("startup-%d", issue.UpdatedAt.UnixNano()),
				})
				continue
			}
			if st.Phase == "" {
				continue
			}

			// A restart kills the coding-agent process; pick the work back up
			// from the existing worktree instead of parking the issue.
			if st.Phase == "implementing" || (st.Phase == "blocked" && st.BlockedReason == "interrupted by restart") {
				r.log.Info("startup: resuming interrupted implementation for %s#%d", fullName, number)
				resumeKey := fmt.Sprintf("%s#%d", fullName, number)
				r.enqueue(fullName, resumeKey, stageWork, func(jobCtx context.Context) {
					issue, err := app.GH.GetIssue(jobCtx, fullName, number)
					if err != nil {
						blockIssue(jobCtx, app, number, err)
						return
					}
					if issue.State != "open" {
						return
					}
					current := r.store.Issue(fullName, number)
					if current.Phase != "implementing" && current.BlockedReason != "interrupted by restart" {
						return
					}
					doImplement(jobCtx, app, Trigger{
						Type:        "restart",
						IssueNumber: number,
						Sender:      r.agentLogin,
						Key:         fmt.Sprintf("resume-%d", time.Now().UnixNano()),
					}, issue, current)
				})
				continue
			}

			comments, listErr := app.GH.ListComments(ctx, fullName, number)
			if listErr != nil {
				continue
			}
			for _, comment := range comments {
				if app.Store.IsCommentProcessed(fullName, number, comment.ID) {
					continue
				}
				r.HandleTrigger(ctx, fullName, Trigger{
					Type:        "comment",
					IssueNumber: number,
					CommentID:   comment.ID,
					CommentBody: comment.Body,
					Sender:      comment.User.Login,
					Key:         fmt.Sprintf("scan-%d", comment.ID),
				})
			}
			ids := make([]int64, 0, len(comments))
			last := int64(0)
			for _, comment := range comments {
				ids = append(ids, comment.ID)
				last = comment.ID
			}
			app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
				state.ProcessedComments = ids
				state.LastCommentID = last
			})
		}
		app.Store.UpdateMeta(fullName, func(meta *RepoMeta) {
			meta.LastPollAt = nowISO()
		})
	}
}

// commentRecoveryWindow bounds the pull-request half of scanComments. An
// issue's whole history is fair game (a mention is usually the first comment),
// but a PR already carries instructions the daemon acted on before it knew the
// row: only a comment this recent can be one that a lost webhook swallowed.
const commentRecoveryWindow = 30 * time.Minute

// scanComments re-reads an issue or pull request and routes every comment the
// state has not handled yet, then marks the whole listing as seen. Pull
// requests pass commentRecoveryWindow so an old instruction is recorded without
// being carried out hours later; issues pass 0 and see every comment.
func (r *Router) scanComments(ctx context.Context, app *AppContext, number int, window time.Duration) int {
	comments, err := app.GH.ListComments(ctx, app.Repo.FullName, number)
	if err != nil {
		return 0
	}
	fresh := 0
	cutoff := time.Time{}
	if window > 0 {
		cutoff = time.Now().Add(-window)
	}
	for _, comment := range comments {
		if app.Store.IsCommentProcessed(app.Repo.FullName, number, comment.ID) {
			continue
		}
		if !cutoff.IsZero() && !comment.CreatedAt.IsZero() && comment.CreatedAt.Before(cutoff) {
			continue
		}
		fresh++
		r.HandleTrigger(ctx, app.Repo.FullName, Trigger{
			Type:        "comment",
			IssueNumber: number,
			CommentID:   comment.ID,
			CommentBody: comment.Body,
			Sender:      comment.User.Login,
			Key:         fmt.Sprintf("poll-%d", comment.ID),
		})
	}
	ids := make([]int64, 0, len(comments))
	last := int64(0)
	for _, comment := range comments {
		ids = append(ids, comment.ID)
		last = comment.ID
	}
	app.Store.MarkComments(app.Repo.FullName, number, ids, last)
	return fresh
}

func (r *Router) PollOnce(ctx context.Context, fullName string) {
	app := r.contexts[fullName]
	if app == nil {
		return
	}
	meta := app.Store.Meta(fullName)
	var since *time.Time
	if meta.LastPollAt != "" {
		if parsed, err := time.Parse(time.RFC3339, meta.LastPollAt); err == nil {
			safe := parsed.Add(-60 * time.Second)
			since = &safe
		}
	}
	issues, err := app.GH.ListIssuesAndPRs(ctx, fullName, "all", since)
	if err != nil {
		r.log.Warn("poll %s: %v", fullName, err)
		return
	}
	sinceText := "-"
	if since != nil {
		sinceText = since.Format(time.RFC3339)
	}
	r.log.Debug("poll %s: %d updated issues since %s", fullName, len(issues), sinceText)
	freshComments := 0
	for _, issue := range issues {
		number := issue.Number
		if issue.PullRequest != nil {
			if issue.State != "open" {
				// A reviewed PR waits for the approver, so its row must vanish
				// with the PR instead of lingering as a decision nobody can
				// make any more.
				r.clearReviewRow(fullName, number)
				continue
			}
			if app.Repo.AutoReview {
				if pr, prErr := app.GH.GetPR(ctx, fullName, number); prErr == nil {
					r.enqueueAutoReview(ctx, app, pr)
				} else {
					r.log.Debug("poll %s: fetch PR %d: %v", fullName, number, prErr)
				}
			}
			// issue_comment events are still the primary source for PR
			// comments, but smee never replays one: a fetch that times out
			// behind the proxy drops the instruction for good. Re-reading the
			// recent comments here is what makes that drop recoverable.
			freshComments += r.scanComments(ctx, app, number, commentRecoveryWindow)
			continue
		}
		st := r.store.Issue(fullName, number)
		if issue.State == "open" && wasReopened(st) {
			r.HandleReopened(ctx, fullName, issue)
			continue
		}
		if issue.State == "closed" {
			if closablePhase(st.Phase) {
				r.HandleClosed(ctx, fullName, issue)
			}
			continue
		}
		// A bug label added to a waiting issue also skips the plan.
		if st.Phase == "awaiting_approval" && hasLabel(issue, bugLabel) {
			r.startBugFix(app, fullName, number, Trigger{
				Type:        "label",
				IssueNumber: number,
				Sender:      issue.User.Login,
				Key:         fmt.Sprintf("bug-%d", issue.UpdatedAt.UnixNano()),
			})
			continue
		}
		if st.Phase == "" && isRelevantIssue(issue, r.agentLogin) {
			r.HandleTrigger(ctx, fullName, Trigger{
				Type:        "issue",
				IssueNumber: number,
				Sender:      issue.User.Login,
				Key:         fmt.Sprintf("poll-%d", issue.UpdatedAt.UnixNano()),
			})
			continue
		}
		// Even untracked issues are scanned: a mention in a comment (rather
		// than the body) is what usually starts the flow.
		freshComments += r.scanComments(ctx, app, number, 0)
	}
	r.checkReactions(ctx, app)
	r.checkPRFeedback(ctx, app)
	r.retryBlockedCI(ctx, app)
	r.repostMergePrompt(ctx, app)
	r.retryNetworkBlocked(ctx, app)
	r.log.Debug("poll %s: handled %d new comments", fullName, freshComments)
	app.Store.UpdateMeta(fullName, func(meta *RepoMeta) {
		meta.LastPollAt = nowISO()
	})
}
