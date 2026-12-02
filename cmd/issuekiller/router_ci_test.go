package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The CI queue exists so a slow pull-request gate never occupies the
// implementation slot: with a single work worker busy, a CI job must still run.
func TestCIQueueDoesNotBlockOnWork(t *testing.T) {
	router := NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"o/r": {}},
		"bot", nil, NewSilentLogger(),
	)

	workStarted := make(chan struct{})
	releaseWork := make(chan struct{})
	router.enqueue("o/r", "o/r#1", stageWork, func(context.Context) {
		close(workStarted)
		<-releaseWork
	})
	select {
	case <-workStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("work job did not start")
	}

	ciDone := make(chan struct{})
	router.enqueue("o/r", "o/r#1#ci", stageCI, func(context.Context) {
		close(ciDone)
	})
	select {
	case <-ciDone:
	case <-time.After(2 * time.Second):
		close(releaseWork)
		t.Fatal("ci job did not run while the only work worker was busy")
	}
	close(releaseWork)
}

// cancelActive must stop the CI job too, otherwise closing an issue races the
// worktree cleanup against a running repair agent.
func TestCancelActiveStopsCIJob(t *testing.T) {
	router := NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"o/r": {}},
		"bot", nil, NewSilentLogger(),
	)

	started := make(chan struct{})
	stopped := make(chan struct{})
	router.enqueue("o/r", "o/r#2#ci", stageCI, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopped)
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("ci job did not start")
	}

	router.cancelActive("o/r", 2)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelActive did not cancel the ci job")
	}
	router.waitCISettle(context.Background(), "o/r", 2)
}

// The job that opens the PR parks the issue on awaiting-approval, but the CI
// gate may then wait minutes on check runs and run repair agents. The settle
// job owns the label while it runs, so the board shows working until the merge
// prompt is actually posted.
func TestCISettleMovesTheLifecycleLabel(t *testing.T) {
	store := newTestStore(t)
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "pr_open"
		st.PRNumber = 7
	})
	labels := []string{awaitingLabel}
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "state": "open",
				"head": map[string]any{"sha": "abc123"},
				"base": map[string]any{"ref": "master"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/actions/workflows":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/abc123/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{"name": "test", "status": "completed", "conclusion": "success"},
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
			payload := make([]map[string]string, 0, len(labels))
			for _, name := range labels {
				payload = append(payload, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(payload)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/labels/"):
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			kept := labels[:0]
			for _, item := range labels {
				if item != name {
					kept = append(kept, item)
				}
			}
			labels = kept
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			var payload struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			labels = append(labels, payload.Labels...)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 4242})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{
		Cfg:        &Config{},
		Repo:       RepoConfig{FullName: "acme/app", Language: "en"},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app},
		"bot", store, NewSilentLogger(),
	)

	app.EnqueueCI(5)
	router.waitCISettle(context.Background(), "acme/app", 5)

	var transitions []string
	for _, call := range calls.snapshot() {
		switch {
		case call.method == http.MethodDelete && strings.Contains(call.path, "/labels/"):
			transitions = append(transitions, "del:"+call.path[strings.LastIndex(call.path, "/")+1:])
		case call.method == http.MethodPost && strings.HasSuffix(call.path, "/labels"):
			var payload struct {
				Labels []string `json:"labels"`
			}
			if err := json.Unmarshal([]byte(call.body), &payload); err != nil {
				t.Fatal(err)
			}
			for _, name := range payload.Labels {
				transitions = append(transitions, "add:"+name)
			}
		}
	}
	want := []string{"del:" + awaitingLabel, "add:" + workingLabel, "del:" + workingLabel, "add:" + awaitingLabel}
	if strings.Join(transitions, ",") != strings.Join(want, ",") {
		t.Fatalf("label transitions = %v, want %v", transitions, want)
	}
}

// The settle job cannot retry on its own: it runs once per push. A failed
// comment write must be remembered so the poll can repay it.
func TestCISettleRemembersAFailedMergePrompt(t *testing.T) {
	store := newTestStore(t)
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "pr_open"
		st.PRNumber = 7
	})
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "state": "open",
				"head": map[string]any{"sha": "abc123"},
				"base": map[string]any{"ref": "master"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/actions/workflows":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/abc123/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs":  []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
			_ = json.NewEncoder(w).Encode([]map[string]string{{"name": workingLabel}})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/labels/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{
		Cfg:        &Config{},
		Repo:       RepoConfig{FullName: "acme/app", Language: "en"},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app},
		"bot", store, NewSilentLogger(),
	)

	app.EnqueueCI(5)
	router.waitCISettle(context.Background(), "acme/app", 5)

	st := store.Issue("acme/app", 5)
	if st.Phase != "pr_open" {
		t.Fatalf("phase = %q, want pr_open", st.Phase)
	}
	if !st.MergePromptPending {
		t.Fatal("a failed merge prompt was not remembered for the poll")
	}
}

// A green settle whose merge prompt could not be posted leaves the issue on
// pr_open with nothing to approve. The poll must retry the write instead of
// keeping the task on "working" forever.
func TestPollRetriesAMergePromptThatNeverPosted(t *testing.T) {
	store := newTestStore(t)
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "pr_open"
		st.PRNumber = 7
		st.MergePromptPending = true
	})
	failPost := true
	comments := 0
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "state": "open",
				"head": map[string]any{"sha": "abc123"},
				"base": map[string]any{"ref": "master"},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/abc123/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs":  []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
			_ = json.NewEncoder(w).Encode([]map[string]string{{"name": workingLabel}})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/labels/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			if failPost {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			comments++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 4242})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{
		Cfg:        &Config{},
		Repo:       RepoConfig{FullName: "acme/app", Language: "en"},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app},
		"bot", store, NewSilentLogger(),
	)

	router.repostMergePrompt(context.Background(), app)
	if !store.Issue("acme/app", 5).MergePromptPending {
		t.Fatal("MergePromptPending was cleared although the prompt never posted")
	}

	failPost = false
	router.repostMergePrompt(context.Background(), app)
	st := store.Issue("acme/app", 5)
	if st.MergePromptPending {
		t.Fatal("MergePromptPending stayed set after the retry posted the prompt")
	}
	if st.PRCommentID != 4242 {
		t.Fatalf("PRCommentID = %d, want the retried prompt 4242", st.PRCommentID)
	}
	if comments != 1 {
		t.Fatalf("posted %d merge prompts, want 1", comments)
	}

	// The debt is settled: a further scan must not post another invitation.
	router.repostMergePrompt(context.Background(), app)
	if comments != 1 {
		t.Fatalf("posted %d merge prompts, want no duplicate after the retry", comments)
	}
}
