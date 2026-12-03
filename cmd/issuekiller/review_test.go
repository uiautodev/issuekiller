package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveReviewCommand(t *testing.T) {
	for _, body := range []string{"@bot review", "@bot CR", "@bot review pr", "@bot 审查"} {
		if got := resolveCommand(body, true, "bot"); got != "review" {
			t.Fatalf("%q -> %q, want review", body, got)
		}
	}
	for _, body := range []string{"@bot apply", "@bot apply review", "@bot 应用"} {
		if got := resolveCommand(body, true, "bot"); got != "apply" {
			t.Fatalf("%q -> %q, want apply", body, got)
		}
	}
}

func TestLoadReviewResult(t *testing.T) {
	dir := t.TempDir()
	raw := `{"verdict":"request_changes","summary":"needs a timeout","comments":[{"path":"a.py","line":12,"body":"blocks forever"}]}`
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	result := loadReviewResult(dir, "fallback")
	if result.Verdict != "request_changes" || result.Summary != "needs a timeout" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Findings) != 1 || result.Findings[0].Line != 12 {
		t.Fatalf("findings = %+v", result.Findings)
	}

	missing := loadReviewResult(t.TempDir(), "agent text")
	if missing.Verdict != "comment" || missing.Summary != "agent text" {
		t.Fatalf("missing review.json -> %+v", missing)
	}
}

// A review that finished writing review.json just before a kill must still be
// posted: the run spent minutes on builds and tests, and discarding a complete
// result for a one-line failure comment wastes all of it.
func TestReviewResultFromKill(t *testing.T) {
	dir := t.TempDir()
	raw := `{"verdict":"request_changes","summary":"blocks on shutdown"}`
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	review, ok := reviewResultFromKill(dir, RunnerResult{TimedOut: true}, fmt.Errorf("coding agent timed out after 30m"))
	if !ok || review.Verdict != "request_changes" {
		t.Fatalf("timed-out review not adopted: %+v ok=%v", review, ok)
	}
	// The stall watchdog cancels the context too, so its kill has TimedOut
	// false; a finished review is just as worth keeping.
	review, ok = reviewResultFromKill(dir, RunnerResult{}, fmt.Errorf("%w: no output for 15m", errRunnerStalled))
	if !ok || review.Verdict != "request_changes" {
		t.Fatalf("stalled review not adopted: %+v ok=%v", review, ok)
	}

	if _, ok := reviewResultFromKill(dir, RunnerResult{}, nil); ok {
		t.Fatal("a clean exit is handled by loadReviewResult, not by the kill path")
	}
	if _, ok := reviewResultFromKill(dir, RunnerResult{}, fmt.Errorf("coding agent exited 1")); ok {
		t.Fatal("an ordinary exit error must not adopt a review")
	}
	if _, ok := reviewResultFromKill(t.TempDir(), RunnerResult{TimedOut: true}, fmt.Errorf("coding agent timed out after 30m")); ok {
		t.Fatal("a missing review.json must not be adopted")
	}

	// A half-written file (or one without a summary) is not a review.
	empty := t.TempDir()
	if err := os.WriteFile(filepath.Join(empty, "review.json"), []byte(`{"comments":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := reviewResultFromKill(empty, RunnerResult{TimedOut: true}, fmt.Errorf("coding agent timed out after 30m")); ok {
		t.Fatal("a review without a summary must not be adopted")
	}
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "review.json"), []byte(`{"verdict":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := reviewResultFromKill(broken, RunnerResult{}, fmt.Errorf("%w: no output for 15m", errRunnerStalled)); ok {
		t.Fatal("a truncated review.json must not be adopted")
	}
}

// The run directory is reused across passes, so a review.json from an earlier
// run must be gone before the agent starts.
func TestClearReviewResult(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "review.json")
	if err := os.WriteFile(path, []byte(`{"summary":"stale"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	clearReviewResult(dir)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale review.json still present: %v", err)
	}
	clearReviewResult(dir) // a missing file is not an error
}

// An adopted review must not look fully verified: the agent was killed before
// its final check.
func TestReviewWithInterruptedNote(t *testing.T) {
	app := &AppContext{Repo: RepoConfig{Language: "en"}}
	got := reviewWithInterruptedNote(app, 5, reviewResult{Summary: "looks fine"})
	if !strings.HasPrefix(got.Summary, "looks fine\n\n") || !strings.Contains(got.Summary, app.text(5, "review.interrupted_note")) {
		t.Fatalf("summary = %q", got.Summary)
	}
}

func TestDiffRightLines(t *testing.T) {
	files := []PRFile{{
		Filename: "adbutils/_adb.py",
		Patch: "@@ -100,6 +100,14 @@ def close(self):\n context\n+added\n" +
			"@@ -137,7 +149,11 @@ def read(self):\n context\n" +
			"@@ -200,2 +210,0 @@ def gone(self):\n-removed\n",
	}}
	lines := diffRightLines(files)["adbutils/_adb.py"]
	for _, want := range []int{100, 113, 149, 159} {
		if !lines[want] {
			t.Fatalf("line %d not allowed", want)
		}
	}
	for _, unwanted := range []int{99, 114, 148, 160, 210} {
		if lines[unwanted] {
			t.Fatalf("line %d allowed but outside the diff", unwanted)
		}
	}
	if _, ok := diffRightLines(files)["other.py"]; ok {
		t.Fatal("unchanged file should have no allowed lines")
	}
}

func TestInlineReviewComments(t *testing.T) {
	findings := []reviewFinding{
		{Path: "a.py", Line: 3, Body: "one"},
		{Path: "", Line: 4, Body: "no path"},
		{Path: "b.py", Line: 0, Body: "not in the diff"},
		{Path: "c.py", Line: 9, Body: ""},
	}
	allowed := map[string]map[int]bool{"a.py": {3: true}}
	inline, rest := inlineReviewComments(findings, allowed)
	if len(inline) != 1 || inline[0].Path != "a.py" || inline[0].Side != "RIGHT" {
		t.Fatalf("inline = %+v", inline)
	}
	if len(rest) != 3 {
		t.Fatalf("rest = %+v, want the three unusable findings", rest)
	}

	many := make([]reviewFinding, 0, 15)
	all := map[string]map[int]bool{"a.py": {}}
	for i := 0; i < 15; i++ {
		many = append(many, reviewFinding{Path: "a.py", Line: i + 1, Body: "x"})
		all["a.py"][i+1] = true
	}
	inline, rest = inlineReviewComments(many, all)
	if len(inline) != 10 || len(rest) != 5 {
		t.Fatalf("inline = %d, rest = %d, want the 10 cap", len(inline), len(rest))
	}
}

func TestRenderReviewBody(t *testing.T) {
	app := &AppContext{AgentLogin: "bot"}
	body := renderReviewBody(app, 5, reviewResult{
		Verdict: "request_changes",
		Summary: "This retry loop can spin forever.",
	})
	for _, want := range []string{"### 🤖 Review", "This retry loop can spin forever.", "⚠️ request changes", "@bot review"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

func TestFindingsFallback(t *testing.T) {
	app := &AppContext{AgentLogin: "bot"}
	if got := findingsFallback(app, 5, nil); got != "" {
		t.Fatalf("fallback for no findings = %q", got)
	}
	got := findingsFallback(app, 5, []reviewFinding{{Path: "a.py", Line: 7, Body: "line one\nline two"}})
	if !strings.Contains(got, "`a.py:7`") || strings.Contains(got, "\nline two") {
		t.Fatalf("fallback = %q", got)
	}
}

func TestReviewInstructions(t *testing.T) {
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/5/reviews/9"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   9,
				"user": map[string]string{"login": "bot"},
				"body": "### 🤖 Review\n\nneeds a timeout\n\n**Verdict:** ⚠️ request changes\n\n🤖 Generated by [issuekiller](x)",
			})
		case strings.HasSuffix(r.URL.Path, "/pulls/5/comments"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "path": "a.py", "line": 4, "body": "blocks forever", "pull_request_review_id": 9},
				{"id": 2, "path": "b.py", "line": 8, "body": "from another review", "pull_request_review_id": 8},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Log: NewSilentLogger(), AgentLogin: "bot"}
	pr := PullRequest{Number: 5}

	got, err := reviewInstructions(context.Background(), app, pr, 9)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"needs a timeout", "a.py:4", "blocks forever"} {
		if !strings.Contains(got, want) {
			t.Fatalf("instructions missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"### 🤖 Review", "**Verdict:**", "from another review", "🤖 Generated by"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("instructions contain %q:\n%s", unwanted, got)
		}
	}
}

func TestReviewSummary(t *testing.T) {
	body := "### 🤖 Review\n\nreal text\n\n**Verdict:** ✅ approve\n\n🤖 Generated by [x](y)"
	if got := reviewSummary(body); got != "real text" {
		t.Fatalf("summary = %q", got)
	}
}

func TestCreatePRReview(t *testing.T) {
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "state": "COMMENTED"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := gh.CreatePRReview(context.Background(), "acme/app", 5, "abc123", "body", "COMMENT", []PRReviewComment{
		{Path: "a.py", Line: 4, Side: "RIGHT", Body: "note"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := calls.snapshot()[0]
	if got.method != http.MethodPost || got.path != "/repos/acme/app/pulls/5/reviews" {
		t.Fatalf("call = %+v", got)
	}
	var payload struct {
		Body     string            `json:"body"`
		Event    string            `json:"event"`
		CommitID string            `json:"commit_id"`
		Comments []PRReviewComment `json:"comments"`
	}
	if err := json.Unmarshal([]byte(got.body), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.CommitID != "abc123" || payload.Event != "COMMENT" || payload.Body != "body" {
		t.Fatalf("payload = %+v", payload)
	}
	if len(payload.Comments) != 1 || payload.Comments[0].Path != "a.py" {
		t.Fatalf("comments = %+v", payload.Comments)
	}
}

// TestReviewEvent covers the verdict-to-event mapping: only a real request for
// changes blocks the PR, and never the bot's own PR (GitHub refuses it).
func TestReviewEvent(t *testing.T) {
	app := &AppContext{AgentLogin: "bot"}
	human := PullRequest{User: User{Login: "human"}}
	self := PullRequest{User: User{Login: "BOT"}}
	for _, tc := range []struct {
		name    string
		pr      PullRequest
		verdict string
		want    string
	}{
		{"request changes", human, "request_changes", "REQUEST_CHANGES"},
		{"wordy request changes", human, "request changes", "REQUEST_CHANGES"},
		{"approve stays a comment", human, "approve", "COMMENT"},
		{"comment", human, "comment", "COMMENT"},
		{"empty falls back to comment", human, "", "COMMENT"},
		{"own PR cannot request changes", self, "request_changes", "COMMENT"},
	} {
		if got := reviewEvent(app, tc.pr, tc.verdict); got != tc.want {
			t.Fatalf("%s: %q -> %q, want %q", tc.name, tc.verdict, got, tc.want)
		}
	}
}

// A REQUEST_CHANGES GitHub refuses must not lose the review: the same payload
// is retried once as COMMENT, so the findings still reach the PR.
func TestSubmitReviewFallsBackToComment(t *testing.T) {
	var events []string
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/reviews") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload struct {
			Event string `json:"event"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		events = append(events, payload.Event)
		if payload.Event == "REQUEST_CHANGES" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Review cannot request changes"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 11, "state": "COMMENTED"})
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Log: NewSilentLogger(), AgentLogin: "bot"}
	review, err := submitReview(context.Background(), app, PullRequest{Number: 5, User: User{Login: "human"}}, "request_changes", "body", nil)
	if err != nil {
		t.Fatal(err)
	}
	if review.ID != 11 {
		t.Fatalf("review = %+v, want the COMMENT retry's id", review)
	}
	if strings.Join(events, ",") != "REQUEST_CHANGES,COMMENT" {
		t.Fatalf("events = %v, want a single COMMENT retry", events)
	}
}

// Only the bot's own changes-requested reviews are withdrawn: another
// reviewer's block is theirs to clear. GitHub pages this list oldest-first, so
// the test puts the block on the second page: a single-page read would leave a
// long-lived PR blocked after a clean re-review.
func TestDismissStaleChangesRequested(t *testing.T) {
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/5/reviews"):
			if r.URL.Query().Get("page") == "1" {
				old := make([]map[string]any, 0, 100)
				for i := 0; i < 100; i++ {
					old = append(old, map[string]any{
						"id": 1000 + i, "state": "COMMENTED", "user": map[string]string{"login": "bot"},
					})
				}
				_ = json.NewEncoder(w).Encode(old)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 3, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "bot"}},
				{"id": 4, "state": "COMMENTED", "user": map[string]string{"login": "bot"}},
				{"id": 5, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "human"}},
				{"id": 6, "state": "APPROVED", "user": map[string]string{"login": "bot"}},
				{"id": 7, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "other-bot"}},
			})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/dismissals"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 3, "state": "DISMISSED"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Log: NewSilentLogger(), AgentLogin: "bot"}
	if err := dismissStaleChangesRequested(context.Background(), app, 5, "review.dismissed"); err != nil {
		t.Fatalf("dismissal error = %v", err)
	}

	var dismissed []apiCall
	pages := 0
	for _, call := range calls.snapshot() {
		if call.method == http.MethodGet && strings.HasPrefix(call.path, "/repos/acme/app/pulls/5/reviews") {
			pages++
		}
		if call.method == http.MethodPut {
			dismissed = append(dismissed, call)
		}
	}
	if pages != 2 {
		t.Fatalf("review pages fetched = %d, want 2", pages)
	}
	if len(dismissed) != 1 || dismissed[0].path != "/repos/acme/app/pulls/5/reviews/3/dismissals" {
		t.Fatalf("dismissals = %+v, want only the bot's review 3", dismissed)
	}
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(dismissed[0].body), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Message != app.text(5, "review.dismissed") {
		t.Fatalf("dismissal message = %q", payload.Message)
	}
}

// The merge path is the last chance to clear a stale block: `@bot merge` and
// the 👍 fix path can land a PR without a fresh review, so the dismissal note
// must not claim a later review cleared it.
func TestMergePRDismissesStaleReviewFirst(t *testing.T) {
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/5/reviews"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 3, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "bot"}},
			})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/dismissals"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/pulls/5/merge"):
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Log: NewSilentLogger(), AgentLogin: "bot"}
	merged, err := mergePR(context.Background(), app, PullRequest{Number: 5})
	if err != nil || !merged.Merged {
		t.Fatalf("merge = %+v, err = %v", merged, err)
	}
	var order []string
	var message string
	for _, call := range calls.snapshot() {
		if call.method == http.MethodPut && strings.HasSuffix(call.path, "/dismissals") {
			var payload struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(call.body), &payload); err != nil {
				t.Fatal(err)
			}
			message = payload.Message
		}
		if call.method == http.MethodPut {
			order = append(order, call.path)
		}
	}
	if len(order) != 2 || order[0] != "/repos/acme/app/pulls/5/reviews/3/dismissals" ||
		order[1] != "/repos/acme/app/pulls/5/merge" {
		t.Fatalf("calls = %v, want the dismissal before the merge", order)
	}
	if message != app.text(5, "review.dismissed_merge") {
		t.Fatalf("merge dismissal message = %q, want the merge wording", message)
	}
}

// A dismissed review GitHub refuses must be visible in the merge failure: a
// maintainer who reads only the PR would otherwise see a generic "not
// mergeable" and never learn the bot's block is still holding it.
func TestMergePRReportsUndismissedBlock(t *testing.T) {
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/5/reviews"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 3, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "bot"}},
			})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/dismissals"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Must have write access"}`))
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/pulls/5/merge"):
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = w.Write([]byte(`{"message":"Pull request is not mergeable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	app := &AppContext{Repo: RepoConfig{FullName: "acme/app"}, GH: gh, Log: NewSilentLogger(), AgentLogin: "bot"}
	if _, err := mergePR(context.Background(), app, PullRequest{Number: 5}); err == nil ||
		!strings.Contains(err.Error(), "could not be dismissed") {
		t.Fatalf("merge error = %v, want the undismissed block called out", err)
	}
}

// autoReviewPR builds a pull request for the auto-review tests.
func autoReviewPR(number int, sha string, draft bool, author string) PullRequest {
	pr := PullRequest{Number: number, State: "open", Draft: draft, User: User{Login: author}}
	pr.Head.SHA = sha
	return pr
}

// autoReviewRouter wires an app and router against a fake GitHub API. The
// handler decides what a `GET /pulls/{n}` returns; a queued review job
// re-fetches the PR and stops before the git-heavy doReviewPR when that
// response is a closed or draft PR.
func autoReviewRouter(t *testing.T, gh *GH) (*Router, *AppContext, *Store) {
	t.Helper()
	store := newTestStore(t)
	app := &AppContext{
		Repo:       RepoConfig{FullName: "acme/app", Name: "app", AutoReview: true},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app}, "bot", store, NewSilentLogger())
	return router, app, store
}

// reviewJobRunning reports whether any auto or manual review job is queued or
// active; the decision not to enqueue is synchronous, so this is deterministic.
func reviewJobRunning(snap RouterSnapshot) bool {
	for key := range snap.Active {
		if strings.HasSuffix(key, "#review") {
			return true
		}
	}
	for key := range snap.Queued {
		if strings.HasSuffix(key, "#review") {
			return true
		}
	}
	return false
}

func TestEnqueueAutoReview(t *testing.T) {
	var prCalls int32
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5" {
			// Every fetch here is a queued job re-reading the PR; a closed
			// answer stops the job before doReviewPR and its git worktree.
			atomic.AddInt32(&prCalls, 1)
			_ = json.NewEncoder(w).Encode(PullRequest{Number: 5, State: "closed"})
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	router, app, store := autoReviewRouter(t, gh)
	ctx := context.Background()

	router.enqueueAutoReview(ctx, app, autoReviewPR(5, "abc123", false, "human"))
	if got := store.Issue("acme/app", 5).ReviewedSHA; got != "abc123" {
		t.Fatalf("ReviewedSHA = %q, want the queued head", got)
	}
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 1 {
		t.Fatalf("review job made %d PR requests, want 1", got)
	}

	// The same head again is a redelivery or a repeated poll, not a new job.
	router.enqueueAutoReview(ctx, app, autoReviewPR(5, "abc123", false, "human"))
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("the same head must not enqueue a second review")
	}

	// A new push moves the head and reviews again.
	router.enqueueAutoReview(ctx, app, autoReviewPR(5, "def456", false, "human"))
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 2 {
		t.Fatalf("review jobs made %d PR requests, want 2", got)
	}

	// Drafts, the bot's own PRs and closed PRs never queue.
	router.enqueueAutoReview(ctx, app, autoReviewPR(5, "xyz999", true, "human"))
	router.enqueueAutoReview(ctx, app, autoReviewPR(5, "xyz999", false, "bot"))
	router.enqueueAutoReview(ctx, app, PullRequest{Number: 5, State: "closed"})
	if got := store.Issue("acme/app", 5).ReviewedSHA; got != "def456" {
		t.Fatalf("ReviewedSHA = %q, want the last queued head def456", got)
	}
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("draft, self-authored and closed PRs must not enqueue")
	}

	// A repo that opted out never queues, even for a fresh PR.
	app.Repo.AutoReview = false
	router.enqueueAutoReview(ctx, app, autoReviewPR(9, "first", false, "human"))
	app.Repo.AutoReview = true
	if got := store.Issue("acme/app", 9).ReviewedSHA; got != "" {
		t.Fatalf("opted-out repo recorded ReviewedSHA %q", got)
	}
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("an opted-out repo must not enqueue")
	}
}

// A GitHub "Request a review" is an explicit ask: it reviews even when the
// head was already reviewed or the repository opted out of automatic reviews.
func TestEnqueueRequestedReview(t *testing.T) {
	var prCalls int32
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5" {
			// The queued job re-reads the PR; a closed answer stops it before
			// doReviewPR and its git worktree.
			atomic.AddInt32(&prCalls, 1)
			_ = json.NewEncoder(w).Encode(PullRequest{Number: 5, State: "closed"})
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	router, app, store := autoReviewRouter(t, gh)
	ctx := context.Background()
	store.SetReviewedSHA("acme/app", 5, "abc123")
	store.SetReviewPhase("acme/app", 5, "reviewed")

	app.Repo.AutoReview = false
	router.enqueueRequestedReview(ctx, app, autoReviewPR(5, "abc123", false, "human"), "human")
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 1 {
		t.Fatalf("requested review made %d PR requests, want 1", got)
	}

	// Drafts, the bot's own PRs and closed PRs stay out even when requested.
	router.enqueueRequestedReview(ctx, app, autoReviewPR(5, "def456", true, "human"), "human")
	router.enqueueRequestedReview(ctx, app, autoReviewPR(5, "def456", false, "bot"), "human")
	router.enqueueRequestedReview(ctx, app, PullRequest{Number: 5, State: "closed"}, "human")
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("draft, self-authored and closed PRs must not enqueue")
	}
}

// Requesting the bot as a reviewer through GitHub must reach the review job,
// but only when the bot is the reviewer and an approver asked.
func TestDispatchSmeeReviewRequested(t *testing.T) {
	var prCalls int32
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5" {
			// Odd fetches are the event's own read and see the open PR; even
			// fetches are the queued job's re-read and see a draft, which stops
			// the job before doReviewPR.
			if atomic.AddInt32(&prCalls, 1)%2 == 1 {
				_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", false, "human"))
				return
			}
			_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", true, "human"))
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	router, app, store := autoReviewRouter(t, gh)
	app.Repo.Approvers = []string{"owner"}
	store.SetReviewedSHA("acme/app", 5, "abc123")
	store.SetReviewPhase("acme/app", 5, "reviewed")
	log := NewSilentLogger()
	ctx := context.Background()
	request := func(reviewer, sender string) smeeEnvelope {
		return smeeEnvelope{Event: "pull_request", Body: json.RawMessage(fmt.Sprintf(
			`{"action":"review_requested","number":5,"requested_reviewer":{"login":%q},"sender":{"login":%q}}`,
			reviewer, sender))}
	}

	// A request aimed at another reviewer, and a request from a non-approver,
	// do not touch the API at all.
	dispatchSmee(ctx, app, router, request("someone-else", "owner"), log)
	dispatchSmee(ctx, app, router, request("bot", "stranger"), log)
	if got := atomic.LoadInt32(&prCalls); got != 0 {
		t.Fatalf("ignored review requests made %d PR requests, want 0", got)
	}

	// The bot asked by an approver reviews the current head even though that
	// head was already reviewed.
	dispatchSmee(ctx, app, router, request("bot", "owner"), log)
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := atomic.LoadInt32(&prCalls); got != 2 {
		t.Fatalf("PR requests = %d, want 2 (event fetch + job fetch)", got)
	}
}

func TestHookEventsIncludePullRequest(t *testing.T) {
	// The pull_request event feeds the automatic review; hooks created by an
	// older build are reconciled by missingHookEvents (TestMissingHookEvents).
	seen := map[string]bool{}
	for _, event := range hookEvents {
		seen[event] = true
	}
	if !seen["pull_request"] {
		t.Fatalf("hookEvents = %v, want pull_request", hookEvents)
	}
}

func TestDispatchSmeePullRequest(t *testing.T) {
	var prCalls int32
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5" {
			// Odd fetches are an event's own read and see the open PR; even
			// fetches are a queued job's re-read and see a draft, which stops
			// the job before doReviewPR and its git worktree.
			if atomic.AddInt32(&prCalls, 1)%2 == 1 {
				_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", false, "human"))
				return
			}
			_ = json.NewEncoder(w).Encode(autoReviewPR(5, "abc123", true, "human"))
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	router, app, store := autoReviewRouter(t, gh)
	log := NewSilentLogger()
	ctx := context.Background()
	opened := smeeEnvelope{Event: "pull_request", Body: json.RawMessage(`{"action":"opened","number":5,"pull_request":{"number":5}}`)}

	dispatchSmee(ctx, app, router, opened, log)
	router.waitInactive(ctx, "acme/app#5#review", 5*time.Second)
	if got := store.Issue("acme/app", 5).ReviewedSHA; got != "abc123" {
		t.Fatalf("ReviewedSHA = %q, want the fetched head", got)
	}
	if got := atomic.LoadInt32(&prCalls); got != 2 {
		t.Fatalf("PR requests = %d, want 2 (event fetch + job fetch)", got)
	}

	// A redelivery of the same event (or a synchronize with the same head)
	// re-fetches the PR but must not start a second review.
	redelivered := smeeEnvelope{Event: "pull_request", Body: json.RawMessage(`{"action":"synchronize","number":5}`)}
	dispatchSmee(ctx, app, router, redelivered, log)
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a repeated delivery must not enqueue a second review")
	}
	if got := atomic.LoadInt32(&prCalls); got != 3 {
		t.Fatalf("PR requests = %d, want 3 after the redelivery", got)
	}

	// Actions that do not change the reviewable head are ignored outright.
	for _, action := range []string{"closed", "assigned", "labeled", "edited"} {
		dispatchSmee(ctx, app, router, smeeEnvelope{
			Event: "pull_request",
			Body:  json.RawMessage(`{"action":"` + action + `","number":5}`),
		}, log)
	}
	if got := atomic.LoadInt32(&prCalls); got != 3 {
		t.Fatalf("ignored actions made %d PR requests, want none", got)
	}

	// A payload without a top-level number cannot be routed and is dropped.
	dispatchSmee(ctx, app, router, smeeEnvelope{Event: "pull_request", Body: json.RawMessage(`{"action":"opened"}`)}, log)
	if reviewJobRunning(router.Snapshot()) {
		t.Fatal("a number-less pull_request event must be dropped")
	}
}
