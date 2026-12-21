package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fastMergeTestApp(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*AppContext, *Router, *callLog) {
	t.Helper()
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "pr_open"
		st.PRNumber = 50
		st.PRURL = "https://github.com/acme/app/pull/50"
		st.Branch = "agent/issue-5"
	})
	gh, calls := newFakeAPI(t, handler)
	cfg := &Config{PlanParallel: 1, ImplementParallel: 1, MaxFixRounds: 1}
	app := &AppContext{
		Cfg:   cfg,
		Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
		Local: &LocalRepo{Base: "master"},
		GH:    gh,
		Store: store,
		Log:   NewSilentLogger(),
	}
	router := NewRouter(cfg, map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())
	return app, router, calls
}

// occupyWorkQueue holds the repo's only work worker until the returned
// release function is called, so a queued job stays on the work channel.
func occupyWorkQueue(t *testing.T, router *Router) func() {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	router.enqueue("acme/app", "acme/app#999", stageWork, func(context.Context) {
		close(started)
		<-release
	})
	<-started
	return func() { close(release) }
}

func fastMergeHandler(prReady, conflict bool) func(w http.ResponseWriter, r *http.Request) {
	state := "clean"
	if !prReady {
		state = "dirty"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/50":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 50, "state": "open", "mergeable": prReady, "mergeable_state": state,
				"head": map[string]any{"sha": "abc123", "ref": "agent/issue-5"},
				"base": map[string]any{"ref": "master"},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/abc123/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{"name": "test", "status": "completed", "conclusion": "success"},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/app/pulls/50/merge":
			if conflict {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Merge conflict"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": true, "message": "merged"})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}
}

// A clean, green PR merges on the merge lane even while the only work worker
// is occupied by a long implementation.
func TestFastMergeBypassesBusyWorkQueue(t *testing.T) {
	app, router, calls := fastMergeTestApp(t, fastMergeHandler(true, false))
	release := occupyWorkQueue(t, router)
	defer release()

	router.enqueueMerge(app, "acme/app", 5, "owner")
	waitFor(t, 2*time.Second, "fast merge to finish", func() bool {
		return app.Store.Issue("acme/app", 5).Phase == "done"
	})

	merged := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPut && call.path == "/repos/acme/app/pulls/50/merge" {
			merged = true
		}
	}
	if !merged {
		t.Fatal("the PR was not merged through the fast path")
	}
}

// A conflicting or unmergeable PR must not merge on the lane; it is handed to
// the work queue and the full doMerge flow.
func TestFastMergeFallsBackToWorkQueueWhenNotMergeable(t *testing.T) {
	app, router, calls := fastMergeTestApp(t, fastMergeHandler(false, false))
	release := occupyWorkQueue(t, router)

	router.enqueueMerge(app, "acme/app", 5, "owner")
	waitFor(t, 2*time.Second, "heavy merge job to be queued", func() bool {
		return router.jobPending("acme/app#5") && !router.jobPending(mergeJobKey("acme/app", 5))
	})
	release()

	waitFor(t, 3*time.Second, "heavy merge flow to park the issue", func() bool {
		return app.Store.Issue("acme/app", 5).Phase == "blocked"
	})
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPut && strings.HasSuffix(call.path, "/merge") {
			t.Fatal("an unmergeable PR must not be sent to the merge API on the fast path")
		}
	}
}

// When the merge API refuses the fast attempt (the base moved), the lane
// falls back to the full merge flow instead of failing without a retry.
func TestFastMergeFallsBackWhenMergeAPIRefuses(t *testing.T) {
	app, router, _ := fastMergeTestApp(t, fastMergeHandler(true, true))
	release := occupyWorkQueue(t, router)

	router.enqueueMerge(app, "acme/app", 5, "owner")
	waitFor(t, 2*time.Second, "heavy merge job to be queued", func() bool {
		return router.jobPending("acme/app#5") && !router.jobPending(mergeJobKey("acme/app", 5))
	})
	release()
	waitFor(t, 3*time.Second, "fallback flow to finish", func() bool {
		phase := app.Store.Issue("acme/app", 5).Phase
		return phase == "blocked" || phase == "done"
	})
}

func directMergeRouter(store *Store) (*Router, *repoPool) {
	pool := &repoPool{
		plan:    make(chan routerJob, 4),
		work:    make(chan routerJob, 4),
		merge:   make(chan routerJob, 4),
		ci:      make(chan routerJob, 4),
		cleanup: make(chan routerJob, 4),
	}
	router := &Router{
		store:   store,
		log:     NewSilentLogger(),
		pools:   map[string]*repoPool{"acme/app": pool},
		active:  map[string]bool{},
		queued:  map[string]bool{},
		cancels: map[string]context.CancelFunc{},
	}
	return router, pool
}

func mergingTestIssue(t *testing.T) *Store {
	t.Helper()
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "merging"
		st.PRNumber = 50
		st.PRURL = "https://github.com/acme/app/pull/50"
		st.Branch = "agent/issue-5"
	})
	return store
}

// A pending work, CI or review-fix job owns the issue: the merge lane hands
// the merge to the work queue instead of racing that job or merging in front
// of it.
func TestMergeLaneFallsBackWhenIssueJobIsPending(t *testing.T) {
	workKey := "acme/app#5"
	cases := []struct {
		name string
		key  string
	}{
		{"work", workKey},
		{"ci", workKey + "#ci"},
		{"review fix", reviewFixKey("acme/app", 50)},
	}
	for _, tc := range cases {
		for _, running := range []bool{true, false} {
			name := tc.name + " queued"
			if running {
				name = tc.name + " running"
			}
			t.Run(name, func(t *testing.T) {
				store := mergingTestIssue(t)
				gh, calls := newFakeAPI(t, fastMergeHandler(true, false))
				app := &AppContext{
					Cfg:   &Config{MaxFixRounds: 1},
					Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
					Local: &LocalRepo{Base: "master"},
					GH:    gh,
					Store: store,
					Log:   NewSilentLogger(),
				}
				router, pool := directMergeRouter(store)
				if running {
					router.active[tc.key] = true
				} else {
					router.queued[tc.key] = true
				}

				router.runMergeLane(context.Background(), app, "acme/app", 5, Trigger{
					Type: "reaction", IssueNumber: 5, Sender: "owner", Key: "merge-test",
				})

				if !router.jobPending(workKey) {
					t.Fatal("the merge was not handed to the work queue")
				}
				wantQueued := 0
				if tc.key != workKey {
					wantQueued = 1
				}
				if got := len(pool.work); got != wantQueued {
					t.Fatalf("queued work jobs = %d, want %d", got, wantQueued)
				}
				if got := store.Issue("acme/app", 5).Phase; got != "merging" {
					t.Fatalf("phase = %q, want merging while the fallback waits", got)
				}
				for _, call := range calls.snapshot() {
					if strings.HasSuffix(call.path, "/pulls/50") ||
						(call.method == http.MethodPut && strings.HasSuffix(call.path, "/merge")) {
						t.Fatalf("pending %s job was bypassed: %+v", tc.name, call)
					}
				}
			})
		}
	}
}

// A PR merged or closed before the lane ran finishes through its terminal
// path without falling back to the heavy merge flow.
func TestMergeLaneHandlesClosedPR(t *testing.T) {
	cases := []struct {
		name      string
		merged    bool
		wantPhase string
	}{
		{"already merged", true, "done"},
		{"closed unmerged", false, "cancelled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := mergingTestIssue(t)
			gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5":
					_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "state": "open"})
				case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/50":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"number": 50, "state": "closed", "merged": tc.merged,
					})
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
					_ = json.NewEncoder(w).Encode([]any{})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{})
				}
			})
			app := &AppContext{
				Cfg:   &Config{MaxFixRounds: 1},
				Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
				Local: &LocalRepo{Dir: t.TempDir(), Base: "master"},
				GH:    gh,
				Store: store,
				Log:   NewSilentLogger(),
			}
			router, pool := directMergeRouter(store)

			router.runMergeLane(context.Background(), app, "acme/app", 5, Trigger{
				Type: "reaction", IssueNumber: 5, Sender: "owner", Key: "merge-test",
			})

			got := store.Issue("acme/app", 5)
			if got.Phase != tc.wantPhase {
				t.Fatalf("phase = %q, want %q", got.Phase, tc.wantPhase)
			}
			if len(pool.work) != 0 {
				t.Fatalf("closed PR queued %d work jobs, want 0", len(pool.work))
			}
			for _, call := range calls.snapshot() {
				if call.method == http.MethodPut && strings.HasSuffix(call.path, "/merge") {
					t.Fatalf("closed PR was sent to the merge API: %+v", call)
				}
			}
		})
	}
}

func TestFastMergeReady(t *testing.T) {
	conclusion := func(value string) *string { return &value }
	pr := PullRequest{
		Number: 50, State: "open", Mergeable: boolPtr(true), MergeableState: "clean",
	}
	pr.Head.SHA = "abc123"
	pr.Base.Ref = "master"

	cases := []struct {
		name     string
		pr       func(*PullRequest)
		runs     CheckRuns
		required []string
		ready    bool
	}{
		{"green", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, nil, true},
		{"draft", func(p *PullRequest) { p.Draft = true }, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, nil, false},
		{"conflict", func(p *PullRequest) {
			p.Mergeable = boolPtr(false)
			p.MergeableState = "dirty"
		}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, nil, false},
		{"pending check", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "in_progress"},
		}}, nil, false},
		{"failed check", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("failure")},
		}}, nil, false},
		{"no checks yet", func(*PullRequest) {}, CheckRuns{}, nil, false},
		{"required check green ignores unrelated failure", func(*PullRequest) {}, CheckRuns{TotalCount: 2, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
			{Name: "lint", Status: "completed", Conclusion: conclusion("failure")},
		}}, []string{"test"}, true},
		{"required check failed", func(*PullRequest) {}, CheckRuns{TotalCount: 2, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("failure")},
			{Name: "lint", Status: "completed", Conclusion: conclusion("success")},
		}}, []string{"test"}, false},
		{"required check missing", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, []string{"other"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := pr
			tc.pr(&candidate)
			gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/protection/required_status_checks"):
					_ = json.NewEncoder(w).Encode(map[string]any{"contexts": tc.required})
				case strings.HasSuffix(r.URL.Path, "/check-runs"):
					_ = json.NewEncoder(w).Encode(tc.runs)
				default:
					w.WriteHeader(http.StatusOK)
				}
			})
			app := &AppContext{
				Repo: RepoConfig{FullName: "acme/app"},
				GH:   gh,
				Log:  NewSilentLogger(),
			}
			if got := fastMergeReady(context.Background(), app, IssueState{}, candidate); got != tc.ready {
				t.Fatalf("fastMergeReady = %v, want %v", got, tc.ready)
			}
		})
	}
}

// A local commit that was never pushed to the PR branch would be dropped by
// the fast path; readiness must reject it and let doMerge publish it.
func TestFastMergeReadyRejectsStrandedWorktreeCommit(t *testing.T) {
	ctx := context.Background()
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	work := filepath.Join(root, "work")
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if _, err := gitWorktree(ctx, dir, env, 30*time.Second, false, args...); err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
	}
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(root, "init", "-q", "--bare", remote)
	mustGit(root, "init", "-q", "-b", "master", seed)
	write(seed, "a.txt", "one\n")
	mustGit(seed, "add", "a.txt")
	mustGit(seed, "commit", "-q", "-m", "seed")
	mustGit(seed, "remote", "add", "origin", remote)
	mustGit(seed, "push", "-q", "origin", "master")
	mustGit(seed, "checkout", "-q", "-b", "agent/issue-5")
	write(seed, "b.txt", "two\n")
	mustGit(seed, "add", "b.txt")
	mustGit(seed, "commit", "-q", "-m", "pr change")
	mustGit(seed, "push", "-q", "origin", "agent/issue-5")
	prSHA := gitOutput(ctx, seed, env, time.Minute, "rev-parse", "HEAD")
	mustGit(root, "clone", "-q", "-b", "agent/issue-5", remote, work)

	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/check-runs") {
			_ = json.NewEncoder(w).Encode(CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
				{Name: "test", Status: "completed", Conclusion: stringPtr("success")},
			}})
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	app := &AppContext{
		Repo:  RepoConfig{FullName: "acme/app"},
		Local: &LocalRepo{HTTPSURL: remote, Base: "master"},
		GH:    gh,
		Log:   NewSilentLogger(),
	}
	st := IssueState{Worktree: work, Branch: "agent/issue-5"}
	pr := PullRequest{
		Number: 50, State: "open", Mergeable: boolPtr(true), MergeableState: "clean",
	}
	pr.Head.SHA = prSHA
	pr.Base.Ref = "master"

	if !fastMergeReady(ctx, app, st, pr) {
		t.Fatal("a clean worktree at the PR head should be ready for the fast path")
	}
	write(work, "c.txt", "local only\n")
	mustGit(work, "add", "c.txt")
	mustGit(work, "commit", "-q", "-m", "unpushed")
	if fastMergeReady(ctx, app, st, pr) {
		t.Fatal("a stranded local commit must force the full merge flow")
	}
}

func stringPtr(value string) *string { return &value }
