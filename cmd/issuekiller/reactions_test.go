package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The reaction webhook is not always delivered, so the poller must apply 👍 on
// the review prompt even though a reviewed PR has no task phase. The prompt
// stays stored while the fix job owns it (so a restart can re-enqueue it) and
// is cleared only when that job is done. A second scan must not read the same
// 👍 again while the job is pending.
func TestCheckReactionsAppliesReviewThumbOnce(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = ""
		st.ReviewCommentID = 77
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/issues/comments/77/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
			})
		case strings.HasSuffix(r.URL.Path, "/issues/5"):
			// Hold the fix job here so the prompt can be observed while it runs.
			once.Do(func() { close(started) })
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "open"})
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	app := &AppContext{
		Cfg:   &Config{PlanParallel: 1, ImplementParallel: 1},
		Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
		GH:    gh,
		Store: store,
		Log:   NewSilentLogger(),
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.checkReactions(context.Background(), app)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the review fix never started")
	}
	if got := store.Issue("acme/app", 5).ReviewCommentID; got != 77 {
		t.Fatalf("review prompt = %d, want it kept while the fix runs", got)
	}

	reactions := func() int {
		count := 0
		for _, call := range calls.snapshot() {
			if call.method == http.MethodGet && strings.HasSuffix(call.path, "/issues/comments/77/reactions") {
				count++
			}
		}
		return count
	}
	before := reactions()
	router.checkReactions(context.Background(), app)
	if got := reactions(); got != before {
		t.Fatalf("the prompt was re-read %d times while the fix was pending", got-before)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for store.Issue("acme/app", 5).ReviewCommentID != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("review prompt = %d, want it consumed after the fix",
				store.Issue("acme/app", 5).ReviewCommentID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A scan checks the fix key before reading ReviewCommentID again: a job that
// consumed the prompt and dropped its key must not yield the stale id, and a
// prompt cleared by the job must not be re-read even if the key is idle.
func TestIdleReviewPromptRechecksAfterKeyIsIdle(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.ReviewCommentID = 77 })
	router := &Router{
		store:  store,
		log:    NewSilentLogger(),
		active: map[string]bool{},
		queued: map[string]bool{},
	}
	fixKey := reviewFixKey("acme/app", 5)

	router.active[fixKey] = true
	if got := router.idleReviewPrompt("acme/app", 5); got != 0 {
		t.Fatalf("prompt while fix is running = %d, want 0", got)
	}
	delete(router.active, fixKey)
	router.queued[fixKey] = true
	if got := router.idleReviewPrompt("acme/app", 5); got != 0 {
		t.Fatalf("prompt while fix is queued = %d, want 0", got)
	}
	delete(router.queued, fixKey)
	if got := router.idleReviewPrompt("acme/app", 5); got != 77 {
		t.Fatalf("prompt after fix is idle = %d, want 77", got)
	}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.ReviewCommentID = 0 })
	if got := router.idleReviewPrompt("acme/app", 5); got != 0 {
		t.Fatalf("consumed prompt = %d, want 0", got)
	}
}

// A 👍 that is queued behind another task must survive until the fix runs: the
// prompt id is the only record of the approval, so clearing it at enqueue time
// (before the job is durable) loses the review on a restart.
func TestEnqueueReviewFixKeepsPromptWhileQueued(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.ReviewCommentID = 42 })
	gh, _ := newFakeAPI(t, nil)
	app := &AppContext{
		Cfg:   &Config{PlanParallel: 1, ImplementParallel: 1},
		Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
		GH:    gh,
		Store: store,
		Log:   NewSilentLogger(),
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	release := make(chan struct{})
	router.enqueue("acme/app", "acme/app#99", stageWork, func(context.Context) { <-release })
	deadline := time.Now().Add(2 * time.Second)
	for !router.Snapshot().Active["acme/app#99"] {
		if time.Now().After(deadline) {
			t.Fatal("the blocking job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	router.enqueueReviewFix(context.Background(), app, "acme/app", 5, "owner")
	if got := store.Issue("acme/app", 5).ReviewCommentID; got != 42 {
		t.Fatalf("review prompt = %d, want it kept while the fix is queued", got)
	}
	if !router.jobPending(reviewFixKey("acme/app", 5)) {
		t.Fatal("the review fix was not queued")
	}

	close(release)
	deadline = time.Now().Add(2 * time.Second)
	for store.Issue("acme/app", 5).ReviewCommentID != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("review prompt = %d, want it consumed after the fix ran",
				store.Issue("acme/app", 5).ReviewCommentID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A non-approver thumbs-up must not start the fix.
func TestCheckReactionsIgnoresNonApprover(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.ReviewCommentID = 77
	})
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app/issues":
			// pull_request marks it as a PR: the reaction scan must not filter it.
			_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 5, "state": "open", "pull_request": map[string]any{}}})
		case strings.HasSuffix(r.URL.Path, "/issues/comments/77/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "random"}},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	app := &AppContext{
		Repo:  RepoConfig{FullName: "acme/app", Approvers: []string{"owner"}},
		GH:    gh,
		Store: store,
		Log:   NewSilentLogger(),
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.checkReactions(context.Background(), app)
	if got := store.Issue("acme/app", 5).ReviewCommentID; got != 77 {
		t.Fatalf("review prompt = %d, want it kept for a real approver", got)
	}
}
