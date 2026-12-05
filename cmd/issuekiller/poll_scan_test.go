package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The reaction, PR-feedback and CI-retry scans must start from the tracked
// state: listing every open issue on each 30 s cycle exhausted the token's
// hourly quota, and a rate-limited daemon cannot see a 👍 at all.
func TestPeriodicScansDoNotListOpenIssues(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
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
	router.checkPRFeedback(context.Background(), app)
	router.retryBlockedCI(context.Background(), app)

	if got := len(calls.snapshot()); got != 0 {
		t.Fatalf("scans made %d API calls without tracked issues: %+v", got, calls.snapshot())
	}
}

// A tracked issue with nothing pending must not cost a request either.
func TestCheckReactionsSkipsIssuesWithoutTargets(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 3, func(st *IssueState) { st.Phase = "done" })
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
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
	if got := len(calls.snapshot()); got != 0 {
		t.Fatalf("checkReactions made %d API calls for a done issue: %+v", got, calls.snapshot())
	}
}

func TestIssueNumbers(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	for _, number := range []int{9, 3, 172} {
		store.UpdateIssue("acme/app", number, func(st *IssueState) { st.Phase = "new" })
	}
	numbers := store.IssueNumbers("acme/app")
	want := []int{3, 9, 172}
	if len(numbers) != len(want) {
		t.Fatalf("IssueNumbers = %v, want %v", numbers, want)
	}
	for i := range want {
		if numbers[i] != want[i] {
			t.Fatalf("IssueNumbers = %v, want %v", numbers, want)
		}
	}
	if got := store.IssueNumbers("other/repo"); got != nil {
		t.Fatalf("IssueNumbers(unknown) = %v, want nil", got)
	}
}

// pollAPI serves the issue listing with one pull request and one plain issue,
// and answers PR fetches: an odd fetch (the poller's own read) sees the open
// PR, an even fetch (a queued review job's re-read) sees a draft and stops
// before the git work.
func pollAPI(t *testing.T, prCalls *int32) (*GH, *callLog) {
	t.Helper()
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "open", "pull_request": map[string]any{}},
				{"number": 7, "state": "open"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5":
			if atomic.AddInt32(prCalls, 1)%2 == 1 {
				_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", false, "human"))
				return
			}
			_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", true, "human"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	})
}

func TestPollOnceAutoReviewFallback(t *testing.T) {
	var prCalls int32
	gh, calls := pollAPI(t, &prCalls)
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", AutoReview: true, Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())
	ctx := context.Background()

	router.PollOnce(ctx, "acme/app")
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 2 {
		t.Fatalf("PR requests = %d, want 2 (poll fetch + job fetch)", got)
	}
	if got := store.Issue("acme/app", 5).ReviewedSHA; got != "abc123" {
		t.Fatalf("ReviewedSHA = %q, want the polled head", got)
	}

	// The poller re-reads PR comments as well: smee never replays a webhook
	// whose fetch failed, so this scan is what makes such a drop recoverable.
	scanned := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodGet && call.path == "/repos/acme/app/issues/5/comments" {
			scanned = true
		}
	}
	if !scanned {
		t.Fatal("the poller did not scan the PR's comments")
	}

	// The next poll sees the same head and must not queue a second review.
	router.PollOnce(ctx, "acme/app")
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a repeated poll with the same head must not enqueue a review")
	}
	if got := atomic.LoadInt32(&prCalls); got != 3 {
		t.Fatalf("PR requests = %d, want 3 (second poll fetch only)", got)
	}
}

// A comment the webhook dropped still reaches the router on the next poll.
func TestPollOnceRecoversAWebhookDroppedPRComment(t *testing.T) {
	const commentID = 9001
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "open", "pull_request": map[string]any{}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":         commentID,
				"body":       "@bot please look at this",
				"user":       map[string]any{"login": "visitor"},
				"created_at": time.Now().UTC().Format(time.RFC3339),
			}})
		default:
			_, _ = w.Write([]byte("{}"))
		}
	})
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.PollOnce(context.Background(), "acme/app")

	if !store.IsCommentProcessed("acme/app", 5, commentID) {
		t.Fatal("the recovered comment was not marked as handled")
	}
	reacted := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPost && strings.HasSuffix(call.path, fmt.Sprintf("/comments/%d/reactions", commentID)) {
			reacted = true
		}
	}
	if !reacted {
		t.Fatalf("the recovered mention never reached the router: %+v", calls.snapshot())
	}
}

// A PR carries instructions from before the daemon knew the row; only a
// comment inside the recovery window may be carried out, older ones are
// recorded so they do not come back on every poll.
func TestPollOnceIgnoresStalePRComments(t *testing.T) {
	const commentID = 9002
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "open", "pull_request": map[string]any{}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":         commentID,
				"body":       "@bot an instruction from hours ago",
				"user":       map[string]any{"login": "visitor"},
				"created_at": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
			}})
		default:
			_, _ = w.Write([]byte("{}"))
		}
	})
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.PollOnce(context.Background(), "acme/app")

	if !store.IsCommentProcessed("acme/app", 5, commentID) {
		t.Fatal("a stale comment must be recorded so it is not re-read every poll")
	}
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPost && strings.HasSuffix(call.path, fmt.Sprintf("/comments/%d/reactions", commentID)) {
			t.Fatalf("a stale comment was acted on: %+v", call)
		}
	}
}

// Old issues keep the whole-history scan: a mention on a fresh issue is
// usually the first comment and may be hours old by the time the row exists.
func TestPollOnceScansWholeIssueHistory(t *testing.T) {
	const commentID = 9003
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 7, "state": "open"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":         commentID,
				"body":       "@bot plan this",
				"user":       map[string]any{"login": "visitor"},
				"created_at": time.Now().Add(-6 * time.Hour).UTC().Format(time.RFC3339),
			}})
		default:
			_, _ = w.Write([]byte("{}"))
		}
	})
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.PollOnce(context.Background(), "acme/app")

	if !store.IsCommentProcessed("acme/app", 7, commentID) {
		t.Fatal("an issue comment is never too old to be picked up")
	}
}

// A pending review request makes the poll fallback review an already reviewed
// head once; a failed review must not make the poller retry it forever.
func TestPollOnceHonorsAPendingReviewRequest(t *testing.T) {
	var prCalls int32
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "open", "pull_request": map[string]any{}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5":
			// Odd fetches are the poller's read and carry the pending request;
			// even fetches are the queued job's re-read and see a draft.
			if atomic.AddInt32(&prCalls, 1)%2 == 1 {
				pr := autoReviewPR(5, "abc123", false, "human")
				pr.RequestedReviewers = []User{{Login: "bot"}}
				_ = json.NewEncoder(w).Encode(pr)
				return
			}
			_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", true, "human"))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	})
	store := newTestStore(t)
	store.SetReviewedSHA("acme/app", 5, "abc123")
	store.SetReviewPhase("acme/app", 5, "reviewed")
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", AutoReview: true, Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())
	ctx := context.Background()

	router.PollOnce(ctx, "acme/app")
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 2 {
		t.Fatalf("PR requests = %d, want 2 (poll fetch + job fetch)", got)
	}

	// GitHub keeps the request until a review is submitted, so a failed review
	// leaves it pending. The poller must not retry that head forever.
	store.SetReviewPhase("acme/app", 5, "reviewfailed")
	router.PollOnce(ctx, "acme/app")
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a failed requested review must not be retried by the poller")
	}
	if got := atomic.LoadInt32(&prCalls); got != 3 {
		t.Fatalf("PR requests = %d, want 3 (second poll fetch only)", got)
	}
}

func TestPollOnceAutoReviewDisabled(t *testing.T) {
	var prCalls int32
	gh, _ := pollAPI(t, &prCalls)
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", AutoReview: false, Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.PollOnce(context.Background(), "acme/app")
	if got := atomic.LoadInt32(&prCalls); got != 0 {
		t.Fatalf("disabled repo still made %d PR requests, want 0", got)
	}
	if got := store.Issue("acme/app", 5).ReviewedSHA; got != "" {
		t.Fatalf("disabled repo recorded ReviewedSHA %q", got)
	}
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a disabled repo must not enqueue a review")
	}
}

// A reviewed PR waits for the approver on the board, so its row must disappear
// with the PR. Otherwise a merge done on GitHub leaves a "needs me" row that no
// command can ever settle.
func TestPollOnceDropsAReviewRowForAClosedPR(t *testing.T) {
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "closed", "pull_request": map[string]any{}},
			})
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	store := newTestStore(t)
	store.SetPRMeta("acme/app", 5, &IssueMeta{Title: "fix it", URL: "https://example.com/pull/5"})
	store.SetReviewPhase("acme/app", 5, "reviewed")
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", AutoReview: true, Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.PollOnce(context.Background(), "acme/app")

	state := store.Issue("acme/app", 5)
	if state.ReviewPhase != "" || state.ReviewCommentID != 0 || state.ReviewID != 0 {
		t.Fatalf("closed PR kept its review row: %+v", state)
	}
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a closed PR must not be queued for review")
	}
	for _, call := range calls.snapshot() {
		if call.method == http.MethodGet && call.path == "/repos/acme/app/pulls/5" {
			t.Fatalf("a closed PR was re-read: %+v", call)
		}
	}
}

// A row recorded before the PR was merged or closed is only reconciled by the
// startup scan: the poll window does not cover it, and nobody will ever send a
// command for it.
func TestStartupScanDropsAReviewRowForAClosedPR(t *testing.T) {
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues" && r.URL.Query().Get("state") == "open":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "closed", "pull_request": map[string]any{}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/6":
			_, _ = w.Write([]byte(`{"number":6,"state":"open"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/7":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	store := newTestStore(t)
	store.SetPRMeta("acme/app", 5, &IssueMeta{Title: "merged", URL: "https://example.com/pull/5"})
	store.SetReviewPhase("acme/app", 5, "reviewed")
	// A PR the closed listing does not mention keeps its row: the scan works
	// from that one listing instead of a request per tracked row.
	store.SetPRMeta("acme/app", 6, &IssueMeta{Title: "still open", URL: "https://example.com/pull/6"})
	store.SetReviewPhase("acme/app", 6, "reviewed")
	// GitHub hides a removed PR (a spam pull request answers 404 for its
	// issue), so the listing never mentions it and only the read settles it.
	store.SetPRMeta("acme/app", 7, &IssueMeta{Title: "gone", URL: "https://example.com/pull/7"})
	store.SetReviewPhase("acme/app", 7, "reviewed")
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", Approvers: []string{"owner"}},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())

	router.StartupScan(context.Background())

	if state := store.Issue("acme/app", 5); state.ReviewPhase != "" {
		t.Fatalf("startup scan kept a closed PR's review row: %+v", state)
	}
	if state := store.Issue("acme/app", 6); state.ReviewPhase != "reviewed" {
		t.Fatalf("startup scan dropped a live review row: %+v", state)
	}
	if state := store.Issue("acme/app", 7); state.ReviewPhase != "" {
		t.Fatalf("startup scan kept a review row whose PR is gone: %+v", state)
	}
}
