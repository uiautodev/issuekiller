package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

// jobPending reports whether a job currently owns the key, either running or
// waiting in its queue.
func (r *Router) jobPending(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[key] || r.queued[key]
}
