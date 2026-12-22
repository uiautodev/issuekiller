package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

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
// cleanupUnmergedTask drops the worktree, local branch and agent sessions of a
// task that will never merge. The caller first closes the PR / removes the
// remote branch when it has one.
func cleanupUnmergedTask(ctx context.Context, app *AppContext, number int, st IssueState) {
	cleanIssueSessions(ctx, app, number)
	if st.Worktree == "" {
		return
	}
	removeWorktree(ctx, app.Local, st.Worktree, true)
	if st.Branch != "" {
		deleteLocalBranch(ctx, app.Local, st.Branch)
	}
}

func cancelUnmergedPR(ctx context.Context, app *AppContext, issue Issue, st IssueState) {
	number := issue.Number
	app.Log.Info("PR %s#%d was closed without merging; cancelling %s#%d", app.Repo.FullName, st.PRNumber, app.Repo.FullName, number)
	if st.Branch != "" {
		_ = app.GH.DeleteBranch(ctx, app.Repo.FullName, st.Branch)
	}
	cleanupUnmergedTask(ctx, app, number, st)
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
	cleanupUnmergedTask(ctx, app, number, st)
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
