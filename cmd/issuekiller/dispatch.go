package main

import (
	"context"
	"fmt"
	"time"
)

// startBugFix hands a bug-labelled issue straight to the work pool: the plan
// stage is skipped because the bug first has to be reproduced and then fixed.
func (r *Router) startBugFix(app *AppContext, fullName string, number int, trigger Trigger) {
	app.Log.Info("issue %s#%d is labelled bug; skipping the plan", fullName, number)
	app.GH.SetAgentState(context.Background(), fullName, number, workingLabel)
	key := fmt.Sprintf("%s#%d", fullName, number)
	r.enqueue(fullName, key+"#bug", stageWork, func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		switch current.Phase {
		case "implementing", "pr_open", "done", "cancelled":
			return
		}
		doImplement(jobCtx, app, trigger, issue, current)
	})
}

// routeFirstStage maps a repository's mode, a forced plan and the triage answer
// to the first stage of a non-bug issue. An absent or unknown mode behaves like
// auto. forcePlan comes from the enhancement label and only applies to auto:
// plan always plans and build always builds, whatever labels the issue has.
func routeFirstStage(mode string, forcePlan, buildDirect bool) jobStage {
	switch effectiveIssueMode(mode) {
	case modeBuild:
		return stageWork
	case modePlan:
		return stagePlan
	}
	if forcePlan {
		return stagePlan
	}
	if buildDirect {
		return stageWork
	}
	return stagePlan
}

// firstStage decides how a non-bug issue starts, plus the reason when it skips
// the plan. Only auto mode triages; the enhancement label forces the plan there
// without spending a triage run, so an owner who wants to review the approach
// gets one even for a clear request.
func (r *Router) firstStage(ctx context.Context, app *AppContext, trigger Trigger, issue Issue) (jobStage, string) {
	mode := effectiveIssueMode(app.Repo.Mode)
	forcePlan := mode == modeAuto && hasLabel(issue, enhancementLabel)
	buildDirect := false
	reason := ""
	if mode == modeAuto && !forcePlan {
		buildDirect, reason = shouldBuildDirectly(ctx, app, trigger, issue)
	}
	if forcePlan {
		app.Log.Info("issue %s#%d is labelled %s; planning first", app.Repo.FullName, issue.Number, enhancementLabel)
	}
	stage := routeFirstStage(app.Repo.Mode, forcePlan, buildDirect)
	if stage != stageWork {
		return stage, ""
	}
	return stage, buildReason(mode, reason)
}

// startPlanOrBuild chooses the first stage for a non-bug issue.
func (r *Router) startPlanOrBuild(ctx context.Context, app *AppContext, trigger Trigger, issue Issue) {
	stage, reason := r.firstStage(ctx, app, trigger, issue)
	if stage == stageWork {
		r.startBuild(ctx, app, app.Repo.FullName, issue.Number, trigger, reason)
		return
	}
	doPlan(ctx, app, trigger, issue)
}

// startIssueFirstStage picks the first stage of a fresh issue. A bug label wins
// over the mode and over enhancement: the bug is reproduced before any plan.
func (r *Router) startIssueFirstStage(ctx context.Context, app *AppContext, trigger Trigger, issue Issue) {
	if hasLabel(issue, bugLabel) {
		r.startBugFix(app, app.Repo.FullName, issue.Number, trigger)
		return
	}
	r.startPlanOrBuild(ctx, app, trigger, issue)
}

// buildReason names the actual trigger for skipping the plan. Build mode does
// it regardless of labels; auto records whether triage chose build or failed
// before it could answer, instead of claiming a verdict it never got.
func buildReason(mode, triageReason string) string {
	mode = effectiveIssueMode(mode)
	if mode == modeBuild {
		return "mode=build"
	}
	if triageReason == "" {
		return fmt.Sprintf("mode=%s, no plan", mode)
	}
	return fmt.Sprintf("mode=%s, %s", mode, triageReason)
}

// implementJob returns the work-queue job that re-reads the issue and runs
// doImplement. wantPhase is the phase the row must still have when the job
// starts, so a cancel or a superseding transition between queueing and running
// does not launch an agent.
func (r *Router) implementJob(app *AppContext, fullName string, number int, trigger Trigger, wantPhase string) func(context.Context) {
	return func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		if current.Phase != wantPhase {
			return
		}
		doImplement(jobCtx, app, trigger, issue, current)
	}
}

// startBuild queues an issue straight to the work pool, skipping the plan and
// its approval comment. The phase moves before the job waits for a worker so a
// poller cannot start a second first stage in the meantime.
func (r *Router) startBuild(ctx context.Context, app *AppContext, fullName string, number int, trigger Trigger, reason string) {
	if issueCancelled(app, number) {
		return
	}
	app.Log.Info("issue %s#%d builds without a plan (%s)", fullName, number, buildReason(app.Repo.Mode, reason))
	app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
		state.Phase = "implementing"
	})
	app.GH.SetAgentState(ctx, fullName, number, workingLabel)
	key := fmt.Sprintf("%s#%d", fullName, number)
	r.enqueue(fullName, key+"#build", stageWork, r.implementJob(app, fullName, number, trigger, "implementing"))
}

// requestCancel stops the issue's job (if any) and cleans up once it is gone.
// Cancel cannot go through the queue: the running job holds the same key and
// would make the enqueue a duplicate.
func (r *Router) requestCancel(ctx context.Context, app *AppContext, fullName string, number int, trigger Trigger) {
	r.log.Info("cancel requested for %s#%d; stopping the active job", fullName, number)
	app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
		state.Phase = "cancelled"
		state.CancelledAt = nowISO()
		state.IssueClosed = false
	})
	app.GH.SetAgentState(ctx, fullName, number, "")
	r.cancelActive(fullName, number)
	go func() {
		jobCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		for _, jobKey := range issueJobKeys(fullName, number) {
			r.waitInactive(jobCtx, jobKey, 60*time.Second)
		}
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			app.Log.Warn("cancel %s#%d: %v", fullName, number, err)
			return
		}
		doCancel(jobCtx, app, trigger, issue, r.store.Issue(fullName, number))
	}()
}

// WebApprove starts the work for an issue that waits for a human decision.
func (r *Router) WebApprove(repo string, number int) error {
	app := r.contexts[repo]
	if app == nil {
		return fmt.Errorf("unknown repository %s", repo)
	}
	st := r.store.Issue(repo, number)
	switch st.Phase {
	case "awaiting_approval":
		r.enqueueApprove(context.Background(), app, repo, number, "web")
		return nil
	case "blocked":
		key := fmt.Sprintf("%s#%d", repo, number)
		trigger := Trigger{Type: "web", IssueNumber: number, Sender: "web"}
		r.enqueue(repo, key, stageWork, r.implementJob(app, repo, number, trigger, "blocked"))
		return nil
	}
	return fmt.Errorf("issue #%d is %s, not waiting for an approval", number, firstNonEmpty(st.Phase, "new"))
}

// WebCancel aborts an issue from the dashboard.
func (r *Router) WebCancel(repo string, number int) error {
	app := r.contexts[repo]
	if app == nil {
		return fmt.Errorf("unknown repository %s", repo)
	}
	st := r.store.Issue(repo, number)
	switch st.Phase {
	case "new", "planning", "awaiting_approval", "blocked", "implementing", "pr_open":
		r.requestCancel(context.Background(), app, repo, number, Trigger{Type: "web", IssueNumber: number, Sender: "web"})
		return nil
	}
	return fmt.Errorf("issue #%d is %s, nothing to cancel", number, firstNonEmpty(st.Phase, "new"))
}

func (r *Router) enqueueApprove(ctx context.Context, app *AppContext, fullName string, number int, sender string) {
	key := fmt.Sprintf("%s#%d", fullName, number)
	trigger := Trigger{
		Type:        "reaction",
		IssueNumber: number,
		Sender:      sender,
		Key:         fmt.Sprintf("approve-%d", time.Now().UnixNano()),
	}
	r.enqueueBefore(fullName, key, stageWork, func() {
		// The owner already approved: clear the waiting label and move the phase
		// as soon as the job is accepted, even if the implementation is still
		// queued behind another job. Otherwise the issue keeps looking like it
		// needs confirmation and the poller keeps re-approving the same 👍.
		app.GH.SetAgentState(ctx, fullName, number, workingLabel)
		app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
			state.Phase = "implementing"
		})
	}, r.implementJob(app, fullName, number, trigger, "implementing"))
}

func (r *Router) enqueueMerge(app *AppContext, fullName string, number int, sender string) {
	trigger := Trigger{
		Type:        "reaction",
		IssueNumber: number,
		Sender:      sender,
		Key:         fmt.Sprintf("merge-%d", time.Now().UnixNano()),
	}
	r.enqueueIssueMerge(app, fullName, number, trigger)
}

// enqueueIssueMerge routes an approved merge through the fast merge lane. A
// clean, green PR lands there directly instead of waiting behind an
// implementation; anything that needs conflict resolution or CI repair is
// handed to the work queue from the lane.
func (r *Router) enqueueIssueMerge(app *AppContext, fullName string, number int, trigger Trigger) bool {
	workKey := fmt.Sprintf("%s#%d", fullName, number)
	mergeKey := mergeJobKey(fullName, number)
	return r.enqueueBeforeBusy(fullName, mergeKey, workKey, stageMerge, func() {
		// Move out of pr_open once the merge is actually queued: it may wait
		// behind other work and the poller must not re-merge the same 👍 every
		// 30 s. A duplicate dropped by the dedup leaves the phase to its owner.
		r.clearResumed(workKey)
		app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
			state.Phase = "merging"
		})
	}, func(jobCtx context.Context) {
		r.runMergeLane(jobCtx, app, fullName, number, trigger)
	})
}

// runMergeLane decides whether the approved merge can land on the fast path.
// The fast path skips the worktree and agent entirely; a conflict, pending or
// red CI, a stranded worktree commit or an active CI/PR job sends the issue to
// the heavy doMerge flow on the work queue instead.
func (r *Router) runMergeLane(ctx context.Context, app *AppContext, fullName string, number int, trigger Trigger) {
	issue, err := app.GH.GetIssue(ctx, fullName, number)
	if err != nil {
		blockIssue(ctx, app, number, err)
		return
	}
	if issue.State != "open" {
		return
	}
	current := r.store.Issue(fullName, number)
	if current.Phase != "merging" || current.PRNumber == 0 {
		return
	}
	workKey := fmt.Sprintf("%s#%d", fullName, number)
	if r.jobPending(workKey) || r.jobPending(workKey+"#ci") || r.jobPending(reviewFixKey(fullName, current.PRNumber)) {
		r.enqueueHeavyMerge(app, fullName, number, trigger)
		return
	}
	pr, err := app.GH.GetPR(ctx, fullName, current.PRNumber)
	if err != nil {
		r.enqueueHeavyMerge(app, fullName, number, trigger)
		return
	}
	if pr.State != "open" {
		if pr.Merged {
			finishMergedIssue(ctx, app, number, current)
		} else {
			cancelUnmergedPR(ctx, app, issue, current)
		}
		return
	}
	if !fastMergeReady(ctx, app, current, pr) || !doFastMerge(ctx, app, trigger, issue, current) {
		r.enqueueHeavyMerge(app, fullName, number, trigger)
	}
}

// enqueueHeavyMerge puts the full doMerge loop back on the work queue. The
// merge lane keeps its own key so this handoff never collides with the lane's
// reservation, while the work key still keeps one agent per issue.
func (r *Router) enqueueHeavyMerge(app *AppContext, fullName string, number int, trigger Trigger) {
	key := fmt.Sprintf("%s#%d", fullName, number)
	if r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		if current.Phase != "merging" || current.PRNumber == 0 {
			return
		}
		r.waitCISettle(jobCtx, fullName, number)
		doMerge(jobCtx, app, trigger, issue, current)
	}) {
		return
	}
	// The lane key releases when this job returns; the next poll's
	// retryBlockedCI resumes a phase=merging issue with no work job.
	r.log.Debug("heavy merge for %s#%d not queued: another job owns the issue", fullName, number)
}
