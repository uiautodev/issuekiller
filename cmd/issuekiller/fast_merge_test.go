package main

import (
	"context"
	"encoding/json"
	"net/http"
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

func TestFastMergeReady(t *testing.T) {
	conclusion := func(value string) *string { return &value }
	pr := PullRequest{
		Number: 50, State: "open", Mergeable: boolPtr(true), MergeableState: "clean",
	}
	pr.Head.SHA = "abc123"
	pr.Base.Ref = "master"

	cases := []struct {
		name  string
		pr    func(*PullRequest)
		runs  CheckRuns
		ready bool
	}{
		{"green", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, true},
		{"draft", func(p *PullRequest) { p.Draft = true }, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, false},
		{"conflict", func(p *PullRequest) {
			p.Mergeable = boolPtr(false)
			p.MergeableState = "dirty"
		}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("success")},
		}}, false},
		{"pending check", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "in_progress"},
		}}, false},
		{"failed check", func(*PullRequest) {}, CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
			{Name: "test", Status: "completed", Conclusion: conclusion("failure")},
		}}, false},
		{"no checks yet", func(*PullRequest) {}, CheckRuns{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := pr
			tc.pr(&candidate)
			gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/check-runs") {
					_ = json.NewEncoder(w).Encode(tc.runs)
					return
				}
				w.WriteHeader(http.StatusOK)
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
