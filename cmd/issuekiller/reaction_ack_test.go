package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func newStatusCommentStore(t *testing.T, number int, phase string, statusID int64) *Store {
	t.Helper()
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", number, func(st *IssueState) {
		st.Phase = phase
		st.StatusCommentID = statusID
	})
	return store
}

func TestPostStatusCommentRemembersID(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.Phase = "blocked" })
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/5/comments") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 4242})
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Store: store, Log: NewSilentLogger()}
	postStatusComment(context.Background(), app, 5, "blocked")
	if got := store.Issue("acme/app", 5).StatusCommentID; got != 4242 {
		t.Fatalf("StatusCommentID = %d, want 4242", got)
	}
}

// A 👍 on the bot's "something went wrong" message must acknowledge with 👀 and
// retry the blocked task.
func TestReactionOnStatusCommentRetries(t *testing.T) {
	store := newStatusCommentStore(t, 5, "blocked", 42)
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/comments/42/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/5"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "closed"})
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

	router.HandleReaction(context.Background(), "acme/app", 5, 42, "owner", "+1")

	state := store.Issue("acme/app", 5)
	if state.Phase != "implementing" {
		t.Fatalf("phase = %q, want implementing (retry queued)", state.Phase)
	}
	if state.StatusCommentID != 0 {
		t.Fatalf("StatusCommentID = %d, want consumed", state.StatusCommentID)
	}
	eyes := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/comments/42/reactions") &&
			strings.Contains(call.body, "eyes") {
			eyes = true
		}
	}
	if !eyes {
		t.Fatalf("no 👀 acknowledgment was posted: %+v", calls.snapshot())
	}
}

func TestReactionOnPlanAcknowledgesWithEyes(t *testing.T) {
	store := newStatusCommentStore(t, 6, "awaiting_approval", 0)
	store.UpdateIssue("acme/app", 6, func(st *IssueState) { st.PlanCommentID = 77 })
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/comments/77/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/6"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "closed"})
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

	router.HandleReaction(context.Background(), "acme/app", 6, 77, "owner", "+1")

	eyes := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/comments/77/reactions") &&
			strings.Contains(call.body, "eyes") {
			eyes = true
		}
	}
	if !eyes {
		t.Fatalf("plan approval was not acknowledged: %+v", calls.snapshot())
	}
}

// A network retry keeps the row blocked without a status comment. The poller
// must not adopt the newest bot comment here: that is the plan the owner
// already approved, and acting on its 👍 restarts the work immediately,
// bypassing the backoff and the attempt budget.
func TestCheckReactionsDoesNotBypassArmedNetworkRetry(t *testing.T) {
	cases := []struct {
		name     string
		statusID int64
	}{
		{"untracked status comment would adopt the approved plan", 0},
		{"a stale status comment is not consumed either", 42},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
			store.UpdateIssue("acme/app", 5, func(st *IssueState) {
				st.Phase = "blocked"
				st.BlockedReason = "plan failed: ETIMEDOUT: Unable to connect"
				st.NetworkRetryStage = "plan"
				st.NetworkRetries = 1
				st.NetworkRetryAt = "2999-01-01T00:00:00Z"
				st.StatusCommentID = tc.statusID
			})
			gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 77, "body": "### 🤖 Plan\n\n<!-- ghik:agent -->"},
					})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/comments/") &&
					strings.HasSuffix(r.URL.Path, "/reactions"):
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"content": "+1", "user": map[string]string{"login": "owner"}},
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

			state := store.Issue("acme/app", 5)
			if state.Phase != "blocked" || state.NetworkRetryStage != "plan" || state.NetworkRetries != 1 {
				t.Fatalf("state = %+v, want the network retry left armed", state)
			}
			for _, call := range calls.snapshot() {
				if call.method == http.MethodGet && call.path == "/repos/acme/app/issues/5/comments" {
					t.Fatalf("the poll adopted the approved plan comment: %+v", call)
				}
				if call.method == http.MethodPost && strings.HasSuffix(call.path, "/reactions") &&
					strings.Contains(call.body, "eyes") {
					t.Fatalf("the poll acknowledged a 👍 during the backoff: %+v", call)
				}
			}
		})
	}
}

// The reaction webhook must apply the same guard as the poll: while a network
// retry is armed, a 👍 on the last bot comment (usually the approved plan, or a
// stale status comment) must not restart the work outside the backoff.
func TestHandleReactionDoesNotBypassArmedNetworkRetry(t *testing.T) {
	cases := []struct {
		name      string
		statusID  int64
		commentID int64
	}{
		{"the webhook would adopt the approved plan", 0, 77},
		{"a stale status comment is not consumed either", 42, 42},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
			store.UpdateIssue("acme/app", 5, func(st *IssueState) {
				st.Phase = "blocked"
				st.BlockedReason = "plan failed: ETIMEDOUT: Unable to connect"
				st.NetworkRetryStage = "plan"
				st.NetworkRetries = 1
				st.NetworkRetryAt = "2999-01-01T00:00:00Z"
				st.StatusCommentID = tc.statusID
				st.PlanCommentID = 77
			})
			gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 77, "body": "### 🤖 Plan\n\n<!-- ghik:agent -->"},
					})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/comments/") &&
					strings.HasSuffix(r.URL.Path, "/reactions"):
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"content": "+1", "user": map[string]string{"login": "owner"}},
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

			router.HandleReaction(context.Background(), "acme/app", 5, tc.commentID, "owner", "+1")

			state := store.Issue("acme/app", 5)
			if state.Phase != "blocked" || state.NetworkRetryStage != "plan" || state.NetworkRetries != 1 {
				t.Fatalf("state = %+v, want the network retry left armed", state)
			}
			if state.StatusCommentID != tc.statusID {
				t.Fatalf("StatusCommentID = %d, want %d", state.StatusCommentID, tc.statusID)
			}
			for _, call := range calls.snapshot() {
				if call.method == http.MethodPost && strings.HasSuffix(call.path, "/reactions") &&
					strings.Contains(call.body, "eyes") {
					t.Fatalf("the webhook acknowledged a 👍 during the backoff: %+v", call)
				}
			}
		})
	}
}

// blockIssue could not post the failure notice, so the newest bot comment is
// still the plan the owner approved. The poll must not adopt it while the
// notice is owed: doing so would restart the work and then drop the debt.
func TestCheckReactionsDoesNotAdoptThePlanWhileANoticeIsOwed(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "implement failed: tests failed"
		st.BlockNoticePending = true
		st.PlanCommentID = 77
	})
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 77, "body": "### 🤖 Plan\n\n<!-- ghik:agent -->"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/comments/") &&
			strings.HasSuffix(r.URL.Path, "/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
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

	state := store.Issue("acme/app", 5)
	if state.Phase != "blocked" || !state.BlockNoticePending || state.StatusCommentID != 0 {
		t.Fatalf("state = %+v, want the notice debt and no adopted status comment", state)
	}
	for _, call := range calls.snapshot() {
		if call.method == http.MethodGet && call.path == "/repos/acme/app/issues/5/comments" {
			t.Fatalf("the poll adopted the approved plan anyway: %+v", call)
		}
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/reactions") &&
			strings.Contains(call.body, "eyes") {
			t.Fatalf("the poll acknowledged a 👍 while the notice was owed: %+v", call)
		}
	}
}

// The reaction webhook must apply the same notice-debt guard: a 👍 on the plan
// may arrive before the poll reposts the failure notice.
func TestHandleReactionDoesNotRestartWhileANoticeIsOwed(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "implement failed: tests failed"
		st.BlockNoticePending = true
		st.PlanCommentID = 77
	})
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 77, "body": "### 🤖 Plan\n\n<!-- ghik:agent -->"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/comments/") &&
			strings.HasSuffix(r.URL.Path, "/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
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

	router.HandleReaction(context.Background(), "acme/app", 5, 77, "owner", "+1")

	state := store.Issue("acme/app", 5)
	if state.Phase != "blocked" || !state.BlockNoticePending || state.StatusCommentID != 0 {
		t.Fatalf("state = %+v, want the notice debt and no adopted status comment", state)
	}
	for _, call := range calls.snapshot() {
		if call.method == http.MethodGet && call.path == "/repos/acme/app/issues/5/comments" {
			t.Fatalf("the webhook adopted the approved plan anyway: %+v", call)
		}
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/reactions") &&
			strings.Contains(call.body, "eyes") {
			t.Fatalf("the webhook acknowledged a 👍 while the notice was owed: %+v", call)
		}
	}
}

// State written by an older build has no statusCommentId. The poller must still
// find the bot's last message, adopt the 👍 that is already on it and retry.
func TestCheckReactionsAdoptsUntrackedStatusComment(t *testing.T) {
	store := &Store{file: filepath.Join(t.TempDir(), "state.json"), state: State{Version: 1, Repos: map[string]*RepoState{}}}
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "revision failed: coding agent timed out"
	})
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 5, "state": "open"}})
		case strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 900, "body": "### 🤖 Something went wrong\n\n<!-- ghik:agent -->"},
			})
		case strings.Contains(r.URL.Path, "/issues/comments/900/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content": "+1", "user": map[string]string{"login": "owner"}},
			})
		case strings.Contains(r.URL.Path, "/issues/comments/") && strings.HasSuffix(r.URL.Path, "/reactions"):
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case strings.Contains(r.URL.Path, "/issues/5"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "closed"})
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

	state := store.Issue("acme/app", 5)
	if state.Phase != "implementing" {
		t.Fatalf("phase = %q, want implementing (retry queued)", state.Phase)
	}
	if state.StatusCommentID != 0 {
		t.Fatalf("StatusCommentID = %d, want consumed", state.StatusCommentID)
	}
	eyes := false
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/comments/900/reactions") &&
			strings.Contains(call.body, "eyes") {
			eyes = true
		}
	}
	if !eyes {
		t.Fatalf("no 👀 acknowledgment was posted: %+v", calls.snapshot())
	}
}
