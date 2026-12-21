package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

func isMention(text, login string) bool {
	if text == "" || login == "" {
		return false
	}
	pattern := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(login) + `([^A-Za-z0-9-]|$)`)
	return pattern.MatchString(text)
}

// stripQuotedLines drops the lines a GitHub quote-reply wraps in "> " (and the
// blank lines around them), so the daemon parses what the author actually
// wrote instead of the quoted text. A quote-reply that ends in
// "@agent continue" therefore parses as a command, and a mention that only
// exists inside the quote does not count as addressing the agent. A line
// that merely looks like a quote (">5", a shell redirect) is dropped from
// parsing too; the full body is still what the coding agent sees in the
// issue comments, so nothing is lost there.
func stripQuotedLines(body string) string {
	lines := strings.Split(body, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Trim(strings.Join(kept, "\n"), " \t\r\n")
}

// resolveCommand returns the command a comment carries. Only approvers can
// command the agent, the comment must mention it, and the author's own words
// (quoted lines stripped) must be the command itself. Prose like
// "把按钮合并到 input-group 里" therefore never merges a PR by accident.
func resolveCommand(body string, isApprover bool, agentLogin string) string {
	body = stripQuotedLines(body)
	if !isApprover || !isMention(body, agentLogin) {
		return ""
	}
	text := strings.ToLower(stripMention(body, agentLogin))
	text = strings.TrimFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, filler := range []string{"吧", "了", "谢谢", "thanks", "please", "thx"} {
		text = strings.TrimSpace(strings.TrimSuffix(text, filler))
	}
	switch text {
	case "lgtm", "continue", "继续":
		return "approve"
	case "合并", "merge", "ship":
		return "merge"
	case "cancel", "stop", "停止":
		return "cancel"
	case "review", "review pr", "cr", "审查":
		return "review"
	case "apply", "apply review", "应用":
		return "apply"
	}
	return ""
}

// approvalWords are the English words that approve a plan when they open a
// comment. The rest of the comment becomes extra instructions for the coding
// stage.
var approvalWords = []string{"okay", "continue", "approve", "lgtm", "yes", "ok", "go"}

// approvalWithNotes recognizes "<approval word> <extra instructions>" after
// the mention. The word must be the first token and must not run into another
// Latin word ("good" is not "go").
func approvalWithNotes(body, agentLogin string) (bool, string) {
	body = stripQuotedLines(body)
	if !isMention(body, agentLogin) {
		return false, ""
	}
	text := strings.TrimSpace(stripMention(body, agentLogin))
	text = strings.TrimLeft(text, " \t\r\n!！。.,，~～…、:：;；-—")
	lower := strings.ToLower(text)
	for _, word := range approvalWords {
		if !strings.HasPrefix(lower, word) {
			continue
		}
		rest := text[len(word):]
		if rest != "" {
			next := []rune(rest)[0]
			if next < 128 && (next == '_' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9')) {
				continue
			}
		}
		notes := strings.TrimLeft(rest, " \t\r\n!！。.,，~～…、:：;；-—")
		return true, strings.TrimRight(notes, " \t\r\n")
	}
	return false, ""
}

func stripMention(text, login string) string {
	if login == "" {
		return text
	}
	pattern := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(login))
	return pattern.ReplaceAllString(text, " ")
}

// looksLikeQuestion distinguishes explicit questions from instructions. A
// trailing question mark counts unless the text is a polite imperative such as
// "Can you add a test?"; an embedded why/what/how still makes it a question, so
// "Could you tell me why it failed?" asks for the failure reason.
// Question particles and openers remain supported. URL query strings are not
// terminal punctuation and therefore do not count.
func looksLikeQuestion(text string) bool {
	trimmed := strings.TrimSpace(text)
	if strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "？") {
		lower := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(trimmed, "?"), "？")))
		if containsWord(lower, "why", "what", "how", "when", "where", "which", "who") {
			return true
		}
		for _, prefix := range []string{"can you ", "could you ", "would you ", "will you ", "please "} {
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			rest := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "please "))
			for _, verb := range []string{"add", "fix", "also", "test", "check", "update", "change", "remove", "make", "run", "use", "keep", "handle", "refactor", "rename", "move", "improve", "adjust", "ensure", "retry", "continue", "merge", "apply", "review"} {
				if rest == verb || strings.HasPrefix(rest, verb+" ") {
					return false
				}
			}
			return true
		}
		return true
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"为什么", "怎么", "怎样", "如何", "什么", "为啥"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range []string{"吗", "呢", "么"} {
		if strings.HasSuffix(trimmed, suffix) {
			return true
		}
	}
	return false
}

// containsWord reports whether one of words appears as a standalone word, so
// "why" matches "why did it fail" but not "somewhy".
func containsWord(text string, words ...string) bool {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, field := range fields {
		for _, word := range words {
			if field == word {
				return true
			}
		}
	}
	return false
}

// isAgentComment reports whether a comment is daemon output rather than a
// command. Comments written before the marker existed all start with the
// bot heading.
func isAgentComment(body string) bool {
	return hasAgentMarker(body) ||
		strings.HasPrefix(strings.TrimSpace(body), "### 🤖")
}

const bugLabel = "bug"

// enhancementLabel forces the auto mode to plan first. A bug still wins over
// it: a bug is reproduced before anything is planned.
const enhancementLabel = "enhancement"

func hasLabel(issue Issue, name string) bool {
	for _, label := range issue.Labels {
		if strings.EqualFold(label.Name, name) {
			return true
		}
	}
	return false
}

func isRelevantIssue(issue Issue, agentLogin string) bool {
	if issue.PullRequest != nil {
		return false
	}
	if strings.EqualFold(issue.User.Login, agentLogin) {
		return false
	}
	for _, assignee := range issue.Assignees {
		if strings.EqualFold(assignee.Login, agentLogin) {
			return true
		}
	}
	return isMention(issue.Title+"\n"+issue.Body, agentLogin)
}

type jobStage int

const (
	stagePlan jobStage = iota
	stageWork
	stageMerge
	stageCI
	stageCleanup
)

// mergeWorkers run the fast merge lane. A clean, green pull request merges
// here without waiting for the implementation slot; anything that needs
// conflict resolution or CI repair is handed back to the work queue.
const mergeWorkers = 2

// ciWorkers is how many pull-request CI settles may run per repository. They
// live on their own queue so a slow CI never occupies an implementation slot.
const ciWorkers = 2

// cleanupWorkers handles post-merge session/worktree cleanup. It runs outside
// the work and CI queues so waiting for their jobs cannot deadlock a worker.
const cleanupWorkers = 1

type routerJob struct {
	key string
	ctx context.Context
	fn  func(context.Context)
}

type repoPool struct {
	plan    chan routerJob
	work    chan routerJob
	merge   chan routerJob
	ci      chan routerJob
	cleanup chan routerJob
}

type Router struct {
	cfg        *Config
	contexts   map[string]*AppContext
	agentLogin string
	store      *Store
	log        *Logger
	pools      map[string]*repoPool
	mu         sync.Mutex
	active     map[string]bool
	queued     map[string]bool
	cancels    map[string]context.CancelFunc
	started    map[string]time.Time
	// resumed records, per issue, the PR whose interrupted merge this process
	// already re-entered, so a job that leaves phase=merging behind again
	// cannot restart every poll. Keying by PR lets a reopened issue that gets a
	// new PR try its own recovery. A new process starts empty: that is exactly
	// the restart recovery case.
	resumed map[string]int
	// prLocks serializes the jobs that write one pull request's branch; see
	// serialize.
	prLocks map[string]*sync.Mutex
}

func NewRouter(cfg *Config, contexts map[string]*AppContext, agentLogin string, store *Store, log *Logger) *Router {
	router := &Router{
		cfg:        cfg,
		contexts:   contexts,
		agentLogin: agentLogin,
		store:      store,
		log:        log,
		pools:      map[string]*repoPool{},
		active:     map[string]bool{},
		queued:     map[string]bool{},
		cancels:    map[string]context.CancelFunc{},
		started:    map[string]time.Time{},
		resumed:    map[string]int{},
		prLocks:    map[string]*sync.Mutex{},
	}
	planWorkers := cfg.PlanParallel
	if planWorkers < 1 {
		planWorkers = 1
	}
	workWorkers := cfg.ImplementParallel
	if workWorkers < 1 {
		workWorkers = 1
	}
	// One queue pair per repository: a long implementation in one repo no
	// longer blocks another repo's work.
	for fullName := range contexts {
		pool := &repoPool{
			plan:    make(chan routerJob, 32),
			work:    make(chan routerJob, 32),
			merge:   make(chan routerJob, 32),
			ci:      make(chan routerJob, 32),
			cleanup: make(chan routerJob, 32),
		}
		router.pools[fullName] = pool
		for i := 0; i < planWorkers; i++ {
			go router.worker(pool.plan)
		}
		for i := 0; i < workWorkers; i++ {
			go router.worker(pool.work)
		}
		for i := 0; i < mergeWorkers; i++ {
			go router.worker(pool.merge)
		}
		for i := 0; i < ciWorkers; i++ {
			go router.worker(pool.ci)
		}
		for i := 0; i < cleanupWorkers; i++ {
			go router.worker(pool.cleanup)
		}
	}
	for fullName, app := range contexts {
		app.EnqueueCI = router.ciSettler(fullName, app)
		app.EnqueueCleanup = router.cleanupSettler(fullName, app)
	}
	return router
}

// ciSettler returns the hook the coding stages call after a push: the CI wait
// runs as its own job on the ci queue, so the implementation worker is free for
// the next issue while checks are running or being repaired.
func (r *Router) ciSettler(fullName string, app *AppContext) func(number int) {
	return func(number int) {
		if r.store == nil {
			return
		}
		key := fmt.Sprintf("%s#%d#ci", fullName, number)
		r.enqueue(fullName, key, stageCI, func(jobCtx context.Context) {
			st := r.store.Issue(fullName, number)
			if st.Phase != "pr_open" || st.PRNumber == 0 {
				return
			}
			issue, err := app.GH.GetIssue(jobCtx, fullName, number)
			if err != nil || issue.State != "open" {
				return
			}
			pr, err := app.GH.GetPR(jobCtx, fullName, st.PRNumber)
			if err != nil || pr.State != "open" {
				return
			}
			// The gate can wait for minutes of check runs and run repair agents,
			// so the board must show working instead of the awaiting-approval the
			// stage that opened the PR left behind. Both settleCIGate's blocked
			// paths and the success path park the issue back on the approver.
			app.GH.SetAgentState(jobCtx, fullName, number, workingLabel)
			if ready, rounds := settleCIGate(jobCtx, app, issue, pr); ready {
				app.GH.SetAgentState(jobCtx, fullName, number, awaitingLabel)
				if err := postMergePrompt(jobCtx, app, number, rounds); err != nil {
					// A finished PR must not depend on one comment write: without
					// the invitation nothing is left to approve, so the poll
					// reposts it (and the label) until it lands.
					app.Store.UpdateIssue(fullName, number, func(state *IssueState) {
						state.MergePromptPending = true
					})
					app.Log.Warn("post merge prompt for %s#%d: %v (will retry on the next poll)", fullName, number, err)
				}
			}
		})
	}
}

// cleanupSettler schedules the post-merge cleanup on its own queue, outside the
// work and CI workers. It waits for every job that may still use the issue's
// worktree or agent session before deleting either.
func (r *Router) cleanupSettler(fullName string, app *AppContext) func(number int) {
	return func(number int) {
		if r.store == nil {
			return
		}
		key := fmt.Sprintf("%s#%d#cleanup", fullName, number)
		r.enqueue(fullName, key, stageCleanup, func(jobCtx context.Context) {
			waitCtx, cancel := context.WithTimeout(jobCtx, 20*time.Minute)
			defer cancel()
			for _, issueKey := range issueJobKeys(fullName, number) {
				r.waitInactive(waitCtx, issueKey, 20*time.Minute)
			}
			if waitCtx.Err() != nil {
				app.Log.Warn("cleanup for %s#%d skipped: an issue job is still running", fullName, number)
				return
			}
			// A reopen or a new round owns the state now; do not delete its
			// sessions or worktree.
			st := r.store.Issue(fullName, number)
			if st.Phase != "done" && st.Phase != "cancelled" {
				return
			}
			finishIssueCleanup(jobCtx, app, number)
		})
	}
}

func (r *Router) worker(jobs <-chan routerJob) {
	for job := range jobs {
		r.mu.Lock()
		delete(r.queued, job.key)
		r.active[job.key] = true
		r.started[job.key] = time.Now()
		r.mu.Unlock()
		r.log.Debug("job start %s", job.key)
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					r.log.Error("job %s panicked: %v", job.key, recovered)
				}
			}()
			job.fn(job.ctx)
		}()
		r.mu.Lock()
		delete(r.active, job.key)
		delete(r.cancels, job.key)
		delete(r.started, job.key)
		r.mu.Unlock()
		r.log.Debug("job done %s", job.key)
	}
}

// enqueue reserves a job key and sends the job to its stage queue. It returns
// false when another job already owns the key or the repository has no pool,
// so a caller can avoid moving state for work that was dropped.
func (r *Router) enqueue(fullName, key string, stage jobStage, fn func(context.Context)) bool {
	return r.enqueueBefore(fullName, key, stage, nil, fn)
}

// enqueueBefore is enqueue with a hook that runs once the key is reserved but
// before the job can start. Callers use it to move the issue phase only when
// the job is actually accepted: a duplicate dropped by the dedup must not
// leave a phase whose owner (the job holding the key) never runs.
func (r *Router) enqueueBefore(fullName, key string, stage jobStage, before func(), fn func(context.Context)) bool {
	return r.enqueueBeforeBusy(fullName, key, "", stage, before, fn)
}

// enqueueBeforeBusy is enqueueBefore with an extra key that also blocks the
// job: the fast merge lane reserves a key of its own while the issue's work
// key is still the one a heavy merge uses on the work queue.
func (r *Router) enqueueBeforeBusy(fullName, key, busyKey string, stage jobStage, before func(), fn func(context.Context)) bool {
	jobCtx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	if r.active[key] || r.queued[key] {
		r.mu.Unlock()
		cancel()
		r.log.Debug("skip duplicate job %s", key)
		return false
	}
	if busyKey != "" && (r.active[busyKey] || r.queued[busyKey]) {
		r.mu.Unlock()
		cancel()
		r.log.Debug("skip duplicate job %s", busyKey)
		return false
	}
	pool := r.pools[fullName]
	if pool == nil {
		r.mu.Unlock()
		cancel()
		r.log.Warn("no job pool for repo %s; dropping %s", fullName, key)
		return false
	}
	r.queued[key] = true
	r.cancels[key] = cancel
	r.mu.Unlock()
	if before != nil {
		before()
	}
	r.log.Debug("enqueue job %s", key)
	queue := pool.work
	switch stage {
	case stagePlan:
		queue = pool.plan
	case stageMerge:
		if pool.merge != nil {
			queue = pool.merge
		}
	case stageCI:
		queue = pool.ci
	case stageCleanup:
		queue = pool.cleanup
	}
	queue <- routerJob{key: key, ctx: jobCtx, fn: r.serialize(fullName, key, stage, fn)}
	return true
}

// serialize holds one lock per pull request for the whole work job. The issue
// flow (revise, merge) and the PR flow (review fix, merge PR) reach the same
// branch under different job keys, so the key alone cannot keep them apart:
// without the lock the second push is a non-fast-forward and the task parks as
// blocked. CI settle jobs are deliberately excluded, because a merge job waits
// for its CI job and both taking the lock would deadlock.
func (r *Router) serialize(fullName, key string, stage jobStage, fn func(context.Context)) func(context.Context) {
	if stage != stageWork && stage != stageMerge {
		return fn
	}
	return func(ctx context.Context) {
		unlock := r.lockPR(fullName, r.prNumberFor(fullName, key))
		defer unlock()
		if ctx.Err() != nil {
			return
		}
		fn(ctx)
	}
}

// prNumberFor maps a job key to the pull request it may write: a review or
// merge key already names the PR, while an issue job only carries the issue
// number and learns the PR from the state.
func (r *Router) prNumberFor(fullName, key string) int {
	number := jobNumber(key)
	if number == 0 || r.store == nil {
		return number
	}
	if st := r.store.Issue(fullName, number); st.PRNumber > 0 {
		return st.PRNumber
	}
	return number
}

func (r *Router) lockPR(fullName string, number int) func() {
	if number <= 0 {
		return func() {}
	}
	key := fmt.Sprintf("%s#%d", fullName, number)
	r.mu.Lock()
	// A zero Router (constructed directly, as the tests do) has no map yet.
	if r.prLocks == nil {
		r.prLocks = map[string]*sync.Mutex{}
	}
	lock := r.prLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		r.prLocks[key] = lock
	}
	r.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

// jobNumber reads the number a job key names: "<repo>#<n>" or
// "<repo>#<n>#suffix", where the repo itself never contains a '#'.
func jobNumber(key string) int {
	parts := strings.SplitN(key, "#", 3)
	if len(parts) < 2 {
		return 0
	}
	number, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return number
}

func (r *Router) cancelActive(fullName string, number int) {
	// Every key that can hold an agent for the issue: the plan/work job, its
	// CI settle, and the plan-skipping bug/build starts.
	for _, key := range issueJobKeys(fullName, number) {
		r.mu.Lock()
		cancel := r.cancels[key]
		r.mu.Unlock()
		if cancel != nil {
			r.log.Debug("cancel active job %s", key)
			cancel()
		}
	}
}

// issueJobKeys lists every job key that may hold an agent for one issue.
func issueJobKeys(fullName string, number int) []string {
	key := fmt.Sprintf("%s#%d", fullName, number)
	return []string{key, key + "#ci", key + "#bug", key + "#build", mergeJobKey(fullName, number)}
}

// mergeJobKey is the fast merge lane's key for an issue. The heavy fallback
// still uses the issue's work key when it enters the work queue.
func mergeJobKey(fullName string, number int) string {
	return fmt.Sprintf("%s#%d#merge", fullName, number)
}

// waitCISettle makes a merge wait for the issue's background CI job, so two
// agents never edit the same worktree at once.
func (r *Router) waitCISettle(ctx context.Context, fullName string, number int) {
	key := fmt.Sprintf("%s#%d#ci", fullName, number)
	r.mu.Lock()
	active := r.active[key] || r.queued[key]
	r.mu.Unlock()
	if active {
		r.log.Info("merge for %s#%d waits for the running CI job", fullName, number)
	}
	r.waitInactive(ctx, key, 20*time.Minute)
}

// PoolDepth is the number of jobs waiting in one repository's queues.
type PoolDepth struct {
	Plan int
	Work int
	CI   int
}

type RouterSnapshot struct {
	Active map[string]bool
	Queued map[string]bool
	Pools  map[string]PoolDepth
}

// Snapshot copies the live scheduler state for the web dashboard.
func (r *Router) Snapshot() RouterSnapshot {
	r.mu.Lock()
	active := make(map[string]bool, len(r.active))
	for key := range r.active {
		active[key] = true
	}
	queued := make(map[string]bool, len(r.queued))
	for key := range r.queued {
		queued[key] = true
	}
	r.mu.Unlock()
	pools := make(map[string]PoolDepth, len(r.pools))
	for name, pool := range r.pools {
		pools[name] = PoolDepth{Plan: len(pool.plan), Work: len(pool.work), CI: len(pool.ci)}
	}
	return RouterSnapshot{Active: active, Queued: queued, Pools: pools}
}

// Idle reports whether no job is running or queued.
func (r *Router) Idle() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active) == 0 && len(r.queued) == 0
}

func (r *Router) waitInactive(ctx context.Context, key string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		active := r.active[key]
		queued := r.queued[key]
		r.mu.Unlock()
		if !active && !queued {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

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
		if !isApproverLogin(reactor, app.Repo.Approvers) && !strings.EqualFold(reactor, r.agentLogin) {
			r.log.Debug("ignore 👍 from non-approver @%s on %s#%d", reactor, fullName, number)
			return
		}
		login, ok := r.commentThumbsUp(ctx, app, commentID)
		if !ok {
			r.log.Debug("👍 from @%s not on comment %d yet", reactor, commentID)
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
		if !isApproverLogin(reactor, app.Repo.Approvers) && !strings.EqualFold(reactor, r.agentLogin) {
			r.log.Debug("ignore 👍 from non-approver @%s on %s#%d", reactor, fullName, number)
			return
		}
		login, ok := r.commentThumbsUp(ctx, app, commentID)
		if !ok {
			r.log.Debug("👍 from @%s not on comment %d yet", reactor, commentID)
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
	if !isApproverLogin(reactor, app.Repo.Approvers) && !strings.EqualFold(reactor, r.agentLogin) {
		r.log.Debug("ignore 👍 from non-approver @%s on %s#%d", reactor, fullName, number)
		return
	}
	login, ok := r.commentThumbsUp(ctx, app, commentID)
	if !ok {
		r.log.Debug("👍 from @%s not on comment %d yet", reactor, commentID)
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

// jobPending reports whether a job currently owns the key, either running or
// waiting in its queue.
func (r *Router) jobPending(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[key] || r.queued[key]
}

// checkConclusionGreen reports whether a completed check run passed.
func checkConclusionGreen(conclusion string) bool {
	switch conclusion {
	case "success", "neutral", "skipped":
		return true
	}
	return false
}

// checksAllGreen reports whether every check run finished successfully.
func checksAllGreen(runs CheckRuns) bool {
	if len(runs.CheckRuns) == 0 {
		return false
	}
	for _, run := range runs.CheckRuns {
		conclusion := ""
		if run.Conclusion != nil {
			conclusion = *run.Conclusion
		}
		if run.Status != "completed" || !checkConclusionGreen(conclusion) {
			return false
		}
	}
	return true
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
	r.enqueue(fullName, key+"#build", stageWork, func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		if current.Phase != "implementing" {
			return
		}
		doImplement(jobCtx, app, trigger, issue, current)
	})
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
		r.enqueue(repo, key, stageWork, func(jobCtx context.Context) {
			issue, err := app.GH.GetIssue(jobCtx, repo, number)
			if err != nil {
				blockIssue(jobCtx, app, number, err)
				return
			}
			if issue.State != "open" {
				return
			}
			current := r.store.Issue(repo, number)
			if current.Phase != "blocked" {
				return
			}
			doImplement(jobCtx, app, trigger, issue, current)
		})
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
	}, func(jobCtx context.Context) {
		issue, err := app.GH.GetIssue(jobCtx, fullName, number)
		if err != nil {
			blockIssue(jobCtx, app, number, err)
			return
		}
		if issue.State != "open" {
			return
		}
		current := r.store.Issue(fullName, number)
		if current.Phase != "implementing" {
			return
		}
		doImplement(jobCtx, app, trigger, issue, current)
	})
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

// wasReopened reports whether an open issue left a terminal state. A done
// issue was closed by its merge, so still being open means it was reopened.
// A cancelled issue only resumes when the user had closed it (a cancel
// comment keeps the issue open).
func wasReopened(st IssueState) bool {
	return st.Phase == "done" || (st.Phase == "cancelled" && st.IssueClosed)
}

func (r *Router) HandleTrigger(ctx context.Context, fullName string, trigger Trigger) {
	app := r.contexts[fullName]
	if app == nil {
		r.log.Warn("no context for repo %s", fullName)
		return
	}
	r.log.Debug("trigger %s type=%s issue=%d sender=%s delivery=%s", fullName, trigger.Type, trigger.IssueNumber, trigger.Sender, trigger.DeliveryID)

	if trigger.DeliveryID != "" {
		if r.store.IsDeliveryProcessed(fullName, trigger.DeliveryID) {
			r.log.Debug("skip processed delivery %s", trigger.DeliveryID)
			return
		}
		r.store.MarkDeliveryProcessed(fullName, trigger.DeliveryID)
	}
	selfComment := strings.EqualFold(trigger.Sender, r.agentLogin)
	if selfComment {
		if trigger.Type != "comment" || isAgentComment(trigger.CommentBody) {
			r.log.Debug("ignore trigger from agent itself")
			return
		}
		// The bot account is also the owner's GitHub identity in practice; a
		// comment that the daemon did not write is a human command.
		r.log.Info("comment %d from the bot account has no agent marker; treating it as a user command", trigger.CommentID)
	}

	if trigger.Type == "comment" {
		wasProcessed := r.store.IsCommentProcessed(fullName, trigger.IssueNumber, trigger.CommentID)
		if r.shouldSkipComment(fullName, trigger) {
			r.log.Debug("skip processed comment %d", trigger.CommentID)
			return
		}
		r.store.MarkCommentProcessed(fullName, trigger.IssueNumber, trigger.CommentID)

		st := r.store.Issue(fullName, trigger.IssueNumber)
		// Only the author's own words count: quoted lines (usually the
		// bot's own failure notice, which itself contains an "@agent
		// continue" hint) must not address the agent or carry a command.
		unquoted := stripQuotedLines(trigger.CommentBody)
		words := strings.TrimSpace(stripMention(unquoted, r.agentLogin))
		mentioned := isMention(unquoted, r.agentLogin) || (words != "" && isMention(trigger.CommentBody, r.agentLogin))
		isApprover := selfComment
		for _, login := range app.Repo.Approvers {
			if strings.EqualFold(login, trigger.Sender) {
				isApprover = true
				break
			}
		}
		command := resolveCommand(unquoted, isApprover, r.agentLogin)
		// 👀 means "seen": every approver comment on a tracked issue gets
		// one, and so does any @-mention from anyone else. What the bot
		// writes or does beyond that still needs an approver mention.
		if !selfComment && ((st.Phase != "" && isApprover) || mentioned) {
			react(ctx, app, trigger, "eyes")
		}
		r.log.Info("comment trigger %s#%d from @%s mentioned=%v command=%s", fullName, trigger.IssueNumber, trigger.Sender, mentioned, firstNonEmpty(command, "-"))

		key := fmt.Sprintf("%s#%d", fullName, trigger.IssueNumber)

		if command == "cancel" && (st.Phase == "new" || st.Phase == "planning" || st.Phase == "awaiting_approval" || st.Phase == "blocked" || st.Phase == "implementing" || st.Phase == "pr_open") {
			r.requestCancel(ctx, app, fullName, trigger.IssueNumber, trigger)
			return
		}

		if command == "merge" && (st.Phase == "pr_open" || (st.Phase == "blocked" && st.PRNumber > 0)) {
			r.enqueueIssueMerge(app, fullName, trigger.IssueNumber, trigger)
			return
		}

		// A merge command on a pull request the daemon does not own lands it
		// directly: resolve conflicts, run the checks and squash-merge.
		if command == "merge" {
			mergeKey := fmt.Sprintf("%s#%d#mergepr", fullName, trigger.IssueNumber)
			r.enqueue(fullName, mergeKey, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil || issue.State != "open" {
					return
				}
				if issue.PullRequest == nil {
					app.Log.Info("merge command on %s#%d which is not a pull request", fullName, trigger.IssueNumber)
					return
				}
				pr, err := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("merge PR %s#%d: %v", fullName, trigger.IssueNumber, err)
					return
				}
				doMergePR(jobCtx, app, trigger, pr)
			})
			return
		}

		if command == "approve" && (st.Phase == "awaiting_approval" || st.Phase == "blocked") {
			app.GH.SetAgentState(ctx, fullName, trigger.IssueNumber, workingLabel)
			app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
				state.Phase = "implementing"
			})
			r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				doImplement(jobCtx, app, trigger, issue, st)
			})
			return
		}

		if command == "apply" && isApprover {
			r.enqueueReviewFix(ctx, app, fullName, trigger.IssueNumber, trigger.Sender)
			return
		}

		if command == "review" && isApprover {
			reviewKey := fmt.Sprintf("%s#%d#review", fullName, trigger.IssueNumber)
			r.store.SetReviewPhase(fullName, trigger.IssueNumber, "reviewing")
			r.enqueue(fullName, reviewKey, stagePlan, func(jobCtx context.Context) {
				// Nothing before doReviewPR is a review result: clear the row
				// when the target turns out not to be reviewable.
				clearReview := func(phase string) {
					r.store.SetReviewPhase(fullName, trigger.IssueNumber, phase)
				}
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("review %s#%d: %v", fullName, trigger.IssueNumber, err)
					clearReview("reviewfailed")
					return
				}
				if issue.State != "open" {
					clearReview("")
					return
				}
				if issue.PullRequest == nil {
					_, _ = app.GH.PostComment(jobCtx, fullName, trigger.IssueNumber,
						fmt.Sprintf(app.text(trigger.IssueNumber, "router.review_not_pr"), r.agentLogin))
					clearReview("")
					return
				}
				pr, err := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("review %s#%d: get PR: %v", fullName, trigger.IssueNumber, err)
					clearReview("reviewfailed")
					return
				}
				doReviewPR(jobCtx, app, trigger, pr)
			})
			return
		}

		if mentioned && isApprover && (st.Phase == "" || st.Phase == "new") {
			r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				if issue.PullRequest != nil {
					if !mentioned || !isApprover {
						app.Log.Info("ignoring comment on pull request %s#%d (no approver instruction)", fullName, trigger.IssueNumber)
						return
					}
					pr, prErr := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
					if prErr != nil {
						app.Log.Warn("modify PR %s#%d: %v", fullName, trigger.IssueNumber, prErr)
						return
					}
					// An instruction-only modify leaves the merge to the
					// maintainer: only the review thumbs-up pre-approves it.
					doModifyPR(jobCtx, app, trigger, pr, strings.TrimSpace(stripMention(trigger.CommentBody, r.agentLogin)), false)
					return
				}
				if isRelevantIssue(issue, r.agentLogin) || mentioned {
					r.startIssueFirstStage(jobCtx, app, trigger, issue)
				}
			})
			return
		}

		// "<approval word> <instructions>" on a pending plan starts the work and
		// forwards the rest of the comment to the coding stage.
		if command == "" && mentioned && isApprover && (st.Phase == "awaiting_approval" || st.Phase == "blocked") {
			if approved, notes := approvalWithNotes(unquoted, r.agentLogin); approved {
				app.GH.SetAgentState(ctx, fullName, trigger.IssueNumber, workingLabel)
				app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
					state.Phase = "implementing"
				})
				r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
					issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
					if err != nil {
						blockIssue(jobCtx, app, trigger.IssueNumber, err)
						return
					}
					if issue.State != "open" {
						return
					}
					// The approval above already moved the phase to implementing
					// before queueing, so checking for the old phase here would
					// always bail and leave the issue stuck without a job. Only
					// skip when something else (cancel, restart) superseded it.
					current := r.store.Issue(fullName, trigger.IssueNumber)
					if current.Phase != "implementing" {
						return
					}
					if notes != "" && !wasProcessed {
						app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
							state.ExtraNotes = appendExtraNotes(state.ExtraNotes, notes)
						})
						app.Log.Info("owner approved %s#%d with instructions: %s", fullName, trigger.IssueNumber, notes)
					}
					current = r.store.Issue(fullName, trigger.IssueNumber)
					doImplement(jobCtx, app, trigger, issue, current)
				})
				return
			}
		}

		// Feedback on a pending plan rewrites the plan instead of being dropped.
		if mentioned && words != "" && isApprover && st.Phase == "awaiting_approval" {
			r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				current := r.store.Issue(fullName, trigger.IssueNumber)
				if current.Phase != "awaiting_approval" {
					return
				}
				r.log.Info("plan feedback on %s#%d; regenerating the plan", fullName, trigger.IssueNumber)
				doPlan(jobCtx, app, trigger, issue)
			})
			return
		}

		// A mention with prose (not a command) on an issue with an open PR is
		// feedback: keep working on the same branch instead of merging.
		if mentioned && words != "" && isApprover && st.Phase == "pr_open" {
			r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				doRevise(jobCtx, app, trigger, issue, st)
			})
			return
		}

		r.handleUnroutedComment(ctx, app, fullName, trigger, st, unquoted, words, mentioned, isApprover, wasProcessed)
		return
	}

	if trigger.Type == "issue" {
		st := r.store.Issue(fullName, trigger.IssueNumber)
		if st.Phase != "" && st.Phase != "new" && st.Phase != "planning" {
			r.log.Debug("issue trigger for %s#%d ignored (phase=%s)", fullName, trigger.IssueNumber, st.Phase)
			return
		}
		key := fmt.Sprintf("%s#%d", fullName, trigger.IssueNumber)
		r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
			issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
			if err != nil {
				blockIssue(jobCtx, app, trigger.IssueNumber, err)
				return
			}
			if issue.State != "open" {
				return
			}
			if !isRelevantIssue(issue, r.agentLogin) && st.Phase != "planning" {
				return
			}
			comments, err := app.GH.ListComments(jobCtx, fullName, trigger.IssueNumber)
			if err == nil {
				ids := make([]int64, 0, len(comments))
				last := int64(0)
				for _, comment := range comments {
					ids = append(ids, comment.ID)
					last = comment.ID
				}
				app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
					state.Phase = "new"
					state.ProcessedComments = ids
					state.LastCommentID = last
				})
			}
			r.startIssueFirstStage(jobCtx, app, trigger, issue)
		})
	}
}

func isChatter(text string) bool {
	words := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(text)), func(r rune) bool {
		switch r {
		case ' ', '\t', '\r', '\n', '.', '!', '！', '?', '？', ',', '，', '。', '~', '～', '…':
			return true
		default:
			return false
		}
	})
	if len(words) == 0 {
		return false
	}
	phrases := []string{"thank you so much", "looks good to me", "thanks a lot", "thank you", "looks good", "got it", "thanks", "thx", "lgtm", "good", "好的", "谢谢", "收到", "明白", "ok", "okay"}
	for len(words) > 0 {
		matched := false
		for _, phrase := range phrases {
			phraseWords := strings.Fields(phrase)
			if len(phraseWords) > len(words) {
				continue
			}
			equal := true
			for i, word := range phraseWords {
				if words[i] != word {
					equal = false
					break
				}
			}
			if equal {
				words = words[len(phraseWords):]
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// replyToComment posts a short collaborator reply on the issue. The body
// comes from the scaffold catalogs, never from the comment text, so a
// stranger's words can never steer what the bot writes.
func (r *Router) replyToComment(ctx context.Context, app *AppContext, trigger Trigger, key string, args ...any) {
	body := app.text(trigger.IssueNumber, key, args...)
	if _, err := app.GH.PostComment(ctx, app.Repo.FullName, trigger.IssueNumber, body); err != nil {
		r.log.Warn("reply to comment %d on %s#%d: %v", trigger.CommentID, app.Repo.FullName, trigger.IssueNumber, err)
		return
	}
	r.log.Info("replied to comment %d on %s#%d (%s)", trigger.CommentID, app.Repo.FullName, trigger.IssueNumber, key)
}

// ExtraNotes is rendered verbatim into the implement prompt, so one long
// comment must not inflate it. The caller skips a comment it already filed;
// this only bounds a single note and the combined text. The cap mirrors the
// plan's 55 KB prompt limit.
const (
	maxExtraNoteLines  = 40
	maxExtraNotesBytes = 55000
)

// appendExtraNotes merges a comment-derived note into ExtraNotes, keeping the
// newest lines of the note and the newest part of the combined text.
func appendExtraNotes(existing, note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return existing
	}
	note = strings.TrimSpace(tailString(note, maxExtraNoteLines))
	merged := note
	if existing = strings.TrimSpace(existing); existing != "" {
		merged = existing + "\n" + note
	}
	if len(merged) > maxExtraNotesBytes {
		merged = strings.ToValidUTF8(merged[len(merged)-maxExtraNotesBytes:], "")
	}
	return merged
}

// handleUnroutedComment answers an approver comment that matched no command
// and no task route, so the daemon never silently ignores the owner. It only
// ever replies or files notes: it never starts work, and a non-approver
// never reaches it (their @-mentions get the 👀 above and nothing else).
// A comment that is only a quote has nothing new to answer and stays silent.
func (r *Router) handleUnroutedComment(ctx context.Context, app *AppContext, fullName string, trigger Trigger, st IssueState, unquoted, words string, mentioned, isApprover, wasProcessed bool) {
	if !isApprover || !mentioned {
		r.log.Info("comment on %s#%d ignored (phase=%s)", fullName, trigger.IssueNumber, firstNonEmpty(st.Phase, "none"))
		return
	}
	if strings.TrimSpace(unquoted) == "" {
		r.log.Info("comment on %s#%d ignored (quote only)", fullName, trigger.IssueNumber)
		return
	}
	if words == "" {
		r.replyToComment(ctx, app, trigger, "router.reply.ack")
		return
	}
	if isChatter(words) {
		if st.Phase == "blocked" {
			r.replyToComment(ctx, app, trigger, "router.reply.retry_hint", r.agentLogin)
			return
		}
		r.log.Info("comment on %s#%d ignored (chatter)", fullName, trigger.IssueNumber)
		return
	}
	switch st.Phase {
	case "blocked":
		if looksLikeQuestion(words) {
			if strings.TrimSpace(st.BlockedReason) != "" {
				// BlockedReason can be raw agent output or a multi-KB error;
				// only the last lines are useful, and an inner fence must not
				// break out of the ``` block the reply wraps it in.
				reason := strings.ReplaceAll(tailString(st.BlockedReason, 10), "```", "` ` `")
				r.replyToComment(ctx, app, trigger, "router.reply.blocked_reason", reason, r.agentLogin)
			} else {
				r.replyToComment(ctx, app, trigger, "router.reply.ack")
			}
			return
		}
		// An edit is re-delivered with Trigger.Reprocess; the original note is
		// already in ExtraNotes, so keep it instead of duplicating the text.
		if wasProcessed {
			r.log.Info("edited comment %d on %s#%d already filed; keeping previous notes", trigger.CommentID, fullName, trigger.IssueNumber)
			return
		}
		// Extra instructions for the retry: the implement prompt renders
		// ExtraNotes, so they are carried into the next run.
		note := strings.TrimSpace(words)
		app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
			state.ExtraNotes = appendExtraNotes(state.ExtraNotes, note)
		})
		r.replyToComment(ctx, app, trigger, "router.reply.notes_saved", r.agentLogin)
	case "planning", "implementing":
		r.replyToComment(ctx, app, trigger, "router.reply.working")
	case "merging":
		r.replyToComment(ctx, app, trigger, "router.reply.merging")
	case "done":
		r.replyToComment(ctx, app, trigger, "router.reply.done")
	case "cancelled":
		r.replyToComment(ctx, app, trigger, "router.reply.cancelled")
	default:
		r.replyToComment(ctx, app, trigger, "router.reply.ack")
	}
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
