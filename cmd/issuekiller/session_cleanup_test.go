package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// cleanupRunner records the session ids cleanSession passes on, and can fail
// like a CLI that refuses to delete its history.
type cleanupRunner struct {
	ids     []string
	err     error
	cleaned chan string
}

func (r *cleanupRunner) ID() string { return "fake" }

func (r *cleanupRunner) Run(context.Context, RunnerOptions) (RunnerResult, error) {
	return RunnerResult{}, nil
}

func (r *cleanupRunner) CleanSession(_ context.Context, sessionID string) error {
	r.ids = append(r.ids, sessionID)
	if r.cleaned != nil {
		r.cleaned <- sessionID
	}
	return r.err
}

func withCleanupRunner(t *testing.T, runner *cleanupRunner) {
	t.Helper()
	old := runnerFor
	runnerFor = func(string) (CodingRunner, error) { return runner, nil }
	t.Cleanup(func() { runnerFor = old })
}

func cleanupTestAPI(t *testing.T) *AppContext {
	t.Helper()
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	return &AppContext{
		Cfg:   &Config{},
		Repo:  RepoConfig{FullName: "o/r", Name: "r", Owner: "o", CodingAgent: "opencode"},
		Local: &LocalRepo{Dir: t.TempDir(), Base: "master"},
		GH:    gh,
		Store: newTestStore(t),
		Log:   NewSilentLogger(),
	}
}

// A failed cleanup is a WARN, never a phase change: cancel already happened and
// the state must still drop the session id.
func TestFinishMergedPRCleansSessionsAndWorktree(t *testing.T) {
	oldState := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = oldState })
	app := cleanupTestAPI(t)
	worktree := filepath.Join(treesDir(), "issue-30")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	app.Store.UpdateIssue("o/r", 30, func(st *IssueState) {
		st.Phase = "blocked"
		st.PRNumber = 33
		st.Branch = "agent/issue-30"
		st.Worktree = worktree
		trackSession(st, "sess-30")
	})
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)

	finishMergedPR(context.Background(), app, 33)

	got := app.Store.Issue("o/r", 30)
	if got.Phase != "done" {
		t.Fatalf("phase = %q, want done", got.Phase)
	}
	if got.SessionID != "" || len(got.SessionIDs) != 0 {
		t.Fatalf("session state = %q %v, want empty", got.SessionID, got.SessionIDs)
	}
	if got.Worktree != "" || got.Branch != "" {
		t.Fatalf("worktree state = %q %q, want empty", got.Worktree, got.Branch)
	}
	if !slices.Equal(runner.ids, []string{"sess-30"}) {
		t.Fatalf("cleaned ids = %v, want [sess-30]", runner.ids)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree %s still exists after the reviewed PR merged", worktree)
	}
}

func TestFinishMergedPRQueuesCleanupWhenRouterPresent(t *testing.T) {
	oldState := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = oldState })
	app := cleanupTestAPI(t)
	worktree := filepath.Join(treesDir(), "issue-31")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	app.Store.UpdateIssue("o/r", 31, func(st *IssueState) {
		st.Phase = "blocked"
		st.PRNumber = 33
		st.Branch = "agent/issue-31"
		st.Worktree = worktree
		trackSession(st, "sess-31")
	})
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)
	queued := 0
	app.EnqueueCleanup = func(number int) {
		queued = number
	}

	finishMergedPR(context.Background(), app, 33)

	if queued != 31 {
		t.Fatalf("queued cleanup for #%d, want #31", queued)
	}
	if got := app.Store.Issue("o/r", 31); got.Phase != "done" {
		t.Fatalf("phase = %q, want done", got.Phase)
	}
	// The queued cleanup owns the deletion; finishing the marker must not have
	// touched the session or worktree yet.
	if got := app.Store.Issue("o/r", 31); got.SessionID != "sess-31" {
		t.Fatalf("session = %q, want it kept for the queued cleanup", got.SessionID)
	}
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("worktree removed before the cleanup job ran: %v", err)
	}
	if len(runner.ids) != 0 {
		t.Fatalf("session deleted before the cleanup job ran: %v", runner.ids)
	}

	finishIssueCleanup(context.Background(), app, 31)
	got := app.Store.Issue("o/r", 31)
	if got.SessionID != "" || len(got.SessionIDs) != 0 || got.Worktree != "" || got.Branch != "" {
		t.Fatalf("state after cleanup = %+v", got)
	}
	if !slices.Equal(runner.ids, []string{"sess-31"}) {
		t.Fatalf("cleaned ids = %v, want [sess-31]", runner.ids)
	}
}

func TestCleanupSettlerWaitsForCIJob(t *testing.T) {
	app := cleanupTestAPI(t)
	app.Store.UpdateIssue("o/r", 5, func(st *IssueState) {
		st.Phase = "done"
		trackSession(st, "sess-5")
	})
	runner := &cleanupRunner{cleaned: make(chan string, 1)}
	withCleanupRunner(t, runner)
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"o/r": app}, "bot", app.Store, NewSilentLogger())

	started := make(chan struct{})
	release := make(chan struct{})
	if !router.enqueue("o/r", "o/r#5#ci", stageCI, func(context.Context) {
		close(started)
		<-release
	}) {
		t.Fatal("could not start the fake CI job")
	}
	<-started
	app.EnqueueCleanup(5)

	select {
	case id := <-runner.cleaned:
		t.Fatalf("cleanup ran %s while the CI job was active", id)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	router.waitInactive(context.Background(), "o/r#5#ci", 2*time.Second)

	select {
	case id := <-runner.cleaned:
		if id != "sess-5" {
			t.Fatalf("cleaned %q, want sess-5", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not run after the CI job finished")
	}
	if got := app.Store.Issue("o/r", 5); got.SessionID != "" || len(got.SessionIDs) != 0 {
		t.Fatalf("session state = %q %v, want empty", got.SessionID, got.SessionIDs)
	}
}

func TestDoCancelCleansSessionBestEffort(t *testing.T) {
	app := cleanupTestAPI(t)
	app.Store.UpdateIssue("o/r", 5, func(st *IssueState) {
		st.Phase = "implementing"
		st.SessionID = "sess-5"
		st.SessionIDs = []string{"sess-4", "sess-5"}
		st.Branch = "agent/issue-5"
	})
	runner := &cleanupRunner{err: errors.New("delete refused")}
	withCleanupRunner(t, runner)

	doCancel(context.Background(), app, Trigger{}, Issue{Number: 5}, app.Store.Issue("o/r", 5))

	got := app.Store.Issue("o/r", 5)
	if got.Phase != "cancelled" {
		t.Fatalf("phase = %q, want cancelled after a failed cleanup", got.Phase)
	}
	if got.SessionID != "" || len(got.SessionIDs) != 0 {
		t.Fatalf("session state = %q %v, want empty after cancel", got.SessionID, got.SessionIDs)
	}
	if !slices.Equal(runner.ids, []string{"sess-4", "sess-5"}) {
		t.Fatalf("cleaned ids = %v, want [sess-4 sess-5]", runner.ids)
	}
}

func TestFinishMergedIssueCleansSession(t *testing.T) {
	app := cleanupTestAPI(t)
	app.Store.UpdateIssue("o/r", 7, func(st *IssueState) {
		st.Phase = "merging"
		st.SessionID = "sess-7"
		st.Branch = "agent/issue-7"
		st.PRNumber = 70
	})
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)

	finishMergedIssue(context.Background(), app, 7, app.Store.Issue("o/r", 7))

	got := app.Store.Issue("o/r", 7)
	if got.Phase != "done" {
		t.Fatalf("phase = %q, want done", got.Phase)
	}
	if got.SessionID != "" {
		t.Fatalf("session id = %q, want empty after a merge", got.SessionID)
	}
	if !slices.Equal(runner.ids, []string{"sess-7"}) {
		t.Fatalf("cleaned ids = %v, want [sess-7]", runner.ids)
	}
}

func TestFinishMergedIssueUsesStoredSessionAfterMergeRounds(t *testing.T) {
	app := cleanupTestAPI(t)
	app.Store.UpdateIssue("o/r", 8, func(st *IssueState) {
		st.Phase = "merging"
		trackSession(st, "sess-old")
		st.Branch = "agent/issue-8"
		st.PRNumber = 80
	})
	stale := app.Store.Issue("o/r", 8)
	// A conflict resolution or CI repair wrote newer ids after doMerge took its
	// snapshot; cleanup must use the store, not this stale copy.
	app.Store.UpdateIssue("o/r", 8, func(st *IssueState) {
		trackSession(st, "sess-new")
		trackSession(st, "sess-newer")
	})
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)

	finishMergedIssue(context.Background(), app, 8, stale)

	got := app.Store.Issue("o/r", 8)
	if got.Phase != "done" {
		t.Fatalf("phase = %q, want done", got.Phase)
	}
	if got.SessionID != "" || len(got.SessionIDs) != 0 {
		t.Fatalf("session state = %q %v, want empty after a merge", got.SessionID, got.SessionIDs)
	}
	if !slices.Equal(runner.ids, []string{"sess-old", "sess-new", "sess-newer"}) {
		t.Fatalf("cleaned ids = %v, want the whole stored history", runner.ids)
	}
}

func TestTrackSessionKeepsEveryID(t *testing.T) {
	var st IssueState
	trackSession(&st, "first")
	trackSession(&st, "second")
	trackSession(&st, "first")
	if st.SessionID != "first" {
		t.Fatalf("current session = %q, want first", st.SessionID)
	}
	if !slices.Equal(st.SessionIDs, []string{"first", "second"}) {
		t.Fatalf("session history = %v", st.SessionIDs)
	}
}

func TestCleanReplacedSessionKeepsTheStoredID(t *testing.T) {
	app := cleanupTestAPI(t)
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)

	cleanReplacedSession(context.Background(), app, "kept", "kept")
	if len(runner.ids) != 0 {
		t.Fatalf("cleaned the stored session: %v", runner.ids)
	}
	cleanReplacedSession(context.Background(), app, "kept", "failed-run")
	if !slices.Equal(runner.ids, []string{"failed-run"}) {
		t.Fatalf("cleaned ids = %v, want [failed-run]", runner.ids)
	}
}

func TestCancelUnmergedPRCleansSession(t *testing.T) {
	app := cleanupTestAPI(t)
	app.Store.UpdateIssue("o/r", 9, func(st *IssueState) {
		st.Phase = "merging"
		st.SessionID = "sess-9"
		st.Branch = "agent/issue-9"
		st.PRNumber = 90
	})
	runner := &cleanupRunner{}
	withCleanupRunner(t, runner)

	cancelUnmergedPR(context.Background(), app, Issue{Number: 9}, app.Store.Issue("o/r", 9))

	got := app.Store.Issue("o/r", 9)
	if got.Phase != "cancelled" {
		t.Fatalf("phase = %q, want cancelled", got.Phase)
	}
	if got.SessionID != "" {
		t.Fatalf("session id = %q, want empty after a closed PR", got.SessionID)
	}
	if !slices.Equal(runner.ids, []string{"sess-9"}) {
		t.Fatalf("cleaned ids = %v, want [sess-9]", runner.ids)
	}
}
