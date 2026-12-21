package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestWebSnapshotOnlyListsTrackedTasks(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.UpdateIssue("o/r", 1, func(state *IssueState) {
		state.Phase = "planning"
		state.Issue = &IssueMeta{Title: "tracked", URL: "https://example.com/1"}
	})
	store.UpdateIssue("o/r", 2, func(state *IssueState) {
		// A comment watermark with no phase must not show up as a task.
		state.LastCommentID = 5
	})

	cfg := &Config{File: "config.json", PlanParallel: 5, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1}, map[string]*AppContext{"o/r": {}}, "bot", store, NewSilentLogger())
	web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

	snapshot := web.snapshot()
	if len(snapshot.Tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(snapshot.Tasks))
	}
	task := snapshot.Tasks[0]
	if task.Number != 1 || task.Title != "tracked" || task.PhaseLabel != "规划中" {
		t.Fatalf("task = %+v", task)
	}
	if len(snapshot.Repos) != 1 || snapshot.Repos[0].Issues != 1 {
		t.Fatalf("repo counts = %+v", snapshot.Repos)
	}
}

func TestWebSnapshotListsPullRequestReviews(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.UpdateIssue("o/r", 1, func(state *IssueState) {
		state.Phase = "implementing"
		state.Issue = &IssueMeta{Title: "issue task", URL: "https://example.com/1"}
	})
	// A reviewed PR keeps Phase empty: its review is a separate board row.
	store.SetPRMeta("o/r", 7, &IssueMeta{Title: "review me", URL: "https://example.com/pull/7"})
	store.SetReviewPhase("o/r", 7, "reviewing")
	store.SetPRMeta("o/r", 8, &IssueMeta{Title: "already reviewed", URL: "https://example.com/pull/8"})
	store.SetReviewPhase("o/r", 8, "reviewed")

	if issue := store.Issue("o/r", 7); issue.Phase != "" || issue.ReviewPhase != "reviewing" {
		t.Fatalf("review state = phase %q review %q, want empty phase and reviewing", issue.Phase, issue.ReviewPhase)
	}

	cfg := &Config{File: "config.json", PlanParallel: 5, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1}, map[string]*AppContext{"o/r": {}}, "bot", store, NewSilentLogger())
	web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

	snapshot := web.snapshot()
	if len(snapshot.Tasks) != 3 {
		t.Fatalf("tasks = %d, want issue plus two reviews: %+v", len(snapshot.Tasks), snapshot.Tasks)
	}
	byNumber := map[int]webTask{}
	for _, task := range snapshot.Tasks {
		byNumber[task.Number] = task
	}
	review := byNumber[7]
	if review.Kind != "review" || review.Phase != "reviewing" || review.PhaseLabel != "审查中" {
		t.Fatalf("review task = %+v", review)
	}
	if review.Title != "review me" || review.PRNumber != 7 || review.PRURL != "https://example.com/pull/7" {
		t.Fatalf("review link = %+v", review)
	}
	if done := byNumber[8]; done.Kind != "review" || done.Phase != "reviewed" {
		t.Fatalf("finished review task = %+v", done)
	}
	if issue := byNumber[1]; issue.Kind != "issue" || issue.Phase != "implementing" {
		t.Fatalf("issue task = %+v", issue)
	}
	if len(snapshot.Repos) != 1 || snapshot.Repos[0].Issues != 1 {
		t.Fatalf("repo issue count = %+v, want only the issue task", snapshot.Repos)
	}
	if snapshot.Repos[0].Counts["reviewing"] != 1 || snapshot.Repos[0].Counts["reviewed"] != 1 {
		t.Fatalf("repo review counts = %+v", snapshot.Repos[0].Counts)
	}
}

func TestWebSnapshotShowsReviewFixAsRunningWork(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.SetPRMeta("o/r", 7, &IssueMeta{Title: "apply review", URL: "https://example.com/pull/7"})
	store.SetReviewPhase("o/r", 7, "reviewed")

	cfg := &Config{File: "config.json", PlanParallel: 5, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1}, map[string]*AppContext{"o/r": {}}, "bot", store, NewSilentLogger())
	web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

	block := make(chan struct{})
	router.enqueue("o/r", "o/r#99", stageWork, func(context.Context) { <-block })
	deadline := time.Now().Add(2 * time.Second)
	for !router.Snapshot().Active["o/r#99"] {
		if time.Now().After(deadline) {
			t.Fatal("the blocking job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	started := make(chan struct{})
	router.enqueue("o/r", reviewFixKey("o/r", 7), stageWork, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})

	// Queued behind the other work: still the approver's accepted 👍, so it
	// must be listed as working instead of falling back to "reviewed".
	task := reviewTask(t, web.snapshot(), 7)
	if task.Phase != "reviewfixing" || task.PhaseLabel != "修复审查意见" || !task.Queued || task.Active {
		t.Fatalf("queued review fix = %+v", task)
	}
	if snapshot := web.snapshot(); snapshot.Waiting != 0 {
		t.Fatalf("waiting = %d, want a running review fix to stop asking the approver", snapshot.Waiting)
	}

	close(block)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the review fix never started")
	}
	task = reviewTask(t, web.snapshot(), 7)
	if task.Phase != "reviewfixing" || !task.Active || task.Queued {
		t.Fatalf("running review fix = %+v", task)
	}
}

// The fast merge lane reserves its own key; the issue row must still show the
// merge as active or queued so the active filter and elapsed clock see it.
func TestWebSnapshotCountsFastMergeOnIssueRow(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	for _, running := range []bool{true, false} {
		name := "queued"
		if running {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			store, err := LoadStore()
			if err != nil {
				t.Fatal(err)
			}
			store.UpdateIssue("o/r", 5, func(state *IssueState) {
				state.Phase = "merging"
				state.PRNumber = 50
				state.PRURL = "https://example.com/pull/50"
				state.Issue = &IssueMeta{Title: "merge me", URL: "https://example.com/5"}
			})
			router := &Router{
				active: map[string]bool{},
				queued: map[string]bool{},
			}
			key := mergeJobKey("o/r", 5)
			if running {
				router.active[key] = true
			} else {
				router.queued[key] = true
			}
			cfg := &Config{File: "config.json", PlanParallel: 5, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
			web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

			snapshot := web.snapshot()
			if len(snapshot.Tasks) != 1 {
				t.Fatalf("tasks = %d, want 1", len(snapshot.Tasks))
			}
			task := snapshot.Tasks[0]
			if task.Kind != "issue" || task.Number != 5 || task.Phase != "merging" {
				t.Fatalf("task = %+v", task)
			}
			if task.Active != running || task.Queued == running {
				t.Fatalf("active = %v, queued = %v, want running = %v", task.Active, task.Queued, running)
			}
		})
	}
}

func reviewTask(t *testing.T, snapshot webSnapshot, number int) webTask {
	t.Helper()
	for _, task := range snapshot.Tasks {
		if task.Number == number && task.Kind == "review" {
			return task
		}
	}
	t.Fatalf("no review row for #%d in %+v", number, snapshot.Tasks)
	return webTask{}
}

func TestWebIssueServesPullRequestReview(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.SetReviewPhase("o/r", 7, "reviewing")
	web := &webServer{cfg: &Config{File: "config.json", WebPort: 8787}, store: store, log: NewSilentLogger()}

	request := httptest.NewRequest(http.MethodGet, "/api/issue?repo=o/r&number=7", nil)
	recorder := httptest.NewRecorder()
	web.handleIssue(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the review task details: %s", recorder.Code, recorder.Body.String())
	}
	var state IssueState
	if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Phase != "" || state.ReviewPhase != "reviewing" {
		t.Fatalf("state = %+v", state)
	}

	missing := httptest.NewRecorder()
	web.handleIssue(missing, httptest.NewRequest(http.MethodGet, "/api/issue?repo=o/r&number=8", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown task status = %d, want 404", missing.Code)
	}
}

func TestWebSnapshotCountsTasksWaitingForUser(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	phases := map[int]string{
		1: "planning",
		2: "awaiting_approval",
		3: "blocked",
		4: "pr_open",
		5: "done",
	}
	for number, phase := range phases {
		store.UpdateIssue("o/r", number, func(state *IssueState) {
			state.Phase = phase
			state.Issue = &IssueMeta{Title: "task", URL: "https://example.com"}
			if phase == "pr_open" || phase == "blocked" {
				state.PRNumber = 40 + number
			}
		})
	}
	// A reviewed PR waits for the 👍 that fixes and merges it, so its row counts
	// as waiting instead of disappearing with the finished work.
	store.SetPRMeta("o/r", 9, &IssueMeta{Title: "reviewed", URL: "https://example.com/pull/9"})
	store.SetReviewPhase("o/r", 9, "reviewed")
	store.SetPRMeta("o/r", 10, &IssueMeta{Title: "failed review", URL: "https://example.com/pull/10"})
	store.SetReviewPhase("o/r", 10, "reviewfailed")

	cfg := &Config{File: "config.json", PlanParallel: 5, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1}, map[string]*AppContext{"o/r": {}}, "bot", store, NewSilentLogger())
	web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

	snapshot := web.snapshot()
	if snapshot.Waiting != 4 {
		t.Fatalf("waiting = %d, want 4 (awaiting_approval, blocked, pr_open, reviewed)", snapshot.Waiting)
	}
	for _, phase := range []string{"planning", "done", "reviewfailed"} {
		if phaseNeedsUser(phase) {
			t.Fatalf("%s must not count as waiting", phase)
		}
	}
}

func newOpenURLTestWeb(t *testing.T) *webServer {
	t.Helper()
	old := runOpenURL
	t.Cleanup(func() { runOpenURL = old })
	return &webServer{
		cfg: &Config{File: "config.json", WebPort: 8787},
		log: NewSilentLogger(),
	}
}

func postOpenURL(t *testing.T, web *webServer, body, origin string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/open-url", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	recorder := httptest.NewRecorder()
	web.handleOpenURL(recorder, request)
	return recorder
}

func TestWebOpenURLHandsHTTPLinkToBrowser(t *testing.T) {
	web := newOpenURLTestWeb(t)
	var opened []string
	runOpenURL = func(_ string, rawURL string) error {
		opened = append(opened, rawURL)
		return nil
	}

	recorder := postOpenURL(t, web, `{"url":"https://github.com/uiautodev/issuekiller/pull/7"}`, "http://127.0.0.1:8787")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(opened) != 1 || opened[0] != "https://github.com/uiautodev/issuekiller/pull/7" {
		t.Fatalf("opened = %#v", opened)
	}
	var payload struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil || !payload.OK {
		t.Fatalf("payload = %s", recorder.Body.String())
	}
}

func TestWebOpenURLRejectsUnsafeInput(t *testing.T) {
	web := newOpenURLTestWeb(t)
	opened := 0
	runOpenURL = func(string, string) error {
		opened++
		return nil
	}

	cases := []struct {
		name   string
		body   string
		origin string
		want   int
	}{
		{"file URL", `{"url":"file:///etc/passwd"}`, "", http.StatusBadRequest},
		{"javascript URL", `{"url":"javascript:alert(1)"}`, "", http.StatusBadRequest},
		{"ftp URL", `{"url":"ftp://example.com/x"}`, "", http.StatusBadRequest},
		{"missing host", `{"url":"https://"}`, "", http.StatusBadRequest},
		{"relative URL", `{"url":"//example.com"}`, "", http.StatusBadRequest},
		{"bad body", `{"url":`, "", http.StatusBadRequest},
		{"cross origin", `{"url":"https://example.com"}`, "https://evil.example", http.StatusForbidden},
	}
	for _, tc := range cases {
		recorder := postOpenURL(t, web, tc.body, tc.origin)
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d (%s)", tc.name, recorder.Code, tc.want, recorder.Body.String())
		}
	}
	if opened != 0 {
		t.Fatalf("browser opened %d times for rejected input", opened)
	}
	if recorder := postOpenURL(t, web, `{"url":"https://example.com"}`, ""); recorder.Code != http.StatusOK {
		t.Fatalf("loopback-less POST must work: %d", recorder.Code)
	}
}

func TestWebOpenURLRequiresJSONPost(t *testing.T) {
	web := newOpenURLTestWeb(t)
	called := false
	runOpenURL = func(string, string) error {
		called = true
		return nil
	}
	recorder := httptest.NewRecorder()
	web.handleOpenURL(recorder, httptest.NewRequest(http.MethodGet, "/api/open-url", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", recorder.Code)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/open-url", strings.NewReader(`{"url":"https://example.com"}`))
	request.Header.Set("Content-Type", "text/plain")
	recorder = httptest.NewRecorder()
	web.handleOpenURL(recorder, request)
	if recorder.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status = %d, want 415", recorder.Code)
	}
	if called {
		t.Fatal("rejected requests must not reach the browser")
	}
}

func TestWebOpenURLReportsBrowserFailure(t *testing.T) {
	web := newOpenURLTestWeb(t)
	runOpenURL = func(string, string) error { return errors.New("no browser") }
	recorder := postOpenURL(t, web, `{"url":"https://example.com"}`, "")
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", recorder.Code, recorder.Body.String())
	}
}

func newStaticTestWeb(files fs.FS) *webServer {
	return &webServer{cfg: &Config{File: "config.json", WebPort: 8787}, log: NewSilentLogger(), assets: files}
}

func getStatic(t *testing.T, web *webServer, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	web.handleStatic(recorder, httptest.NewRequest(method, target, nil))
	return recorder
}

func TestWebStaticServesBuiltSPA(t *testing.T) {
	files := fstest.MapFS{
		"index.html":                 {Data: []byte("<html>dashboard</html>")},
		"assets/immutable/app-1.js":  {Data: []byte("console.log(1)")},
		"assets/immutable/app-1.css": {Data: []byte("body{}")},
		"logo.svg":                   {Data: []byte("<svg></svg>")},
	}
	web := newStaticTestWeb(files)

	for _, target := range []string{"/", "/tasks/1", "/deep/link"} {
		recorder := getStatic(t, web, http.MethodGet, target)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", target, recorder.Code)
		}
		if got := recorder.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Fatalf("%s: content type = %q", target, got)
		}
		if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: cache = %q", target, got)
		}
		if !strings.Contains(recorder.Body.String(), "dashboard") {
			t.Fatalf("%s: body = %s", target, recorder.Body.String())
		}
	}

	js := getStatic(t, web, http.MethodGet, "/assets/immutable/app-1.js")
	if js.Code != http.StatusOK || js.Body.String() != "console.log(1)" {
		t.Fatalf("js = %d %q", js.Code, js.Body.String())
	}
	if got := js.Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("js content type = %q", got)
	}
	if got := js.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("js cache = %q", got)
	}

	css := getStatic(t, web, http.MethodGet, "/assets/immutable/app-1.css")
	if got := css.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Fatalf("css content type = %q", got)
	}

	logo := getStatic(t, web, http.MethodGet, "/logo.svg")
	if logo.Code != http.StatusOK || logo.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("logo = %d %q", logo.Code, logo.Header().Get("Content-Type"))
	}
	if got := logo.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Fatalf("logo cache = %q", got)
	}

	head := getStatic(t, web, http.MethodHead, "/")
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD = %d with %d bytes", head.Code, head.Body.Len())
	}
	if head.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("HEAD content type = %q", head.Header().Get("Content-Type"))
	}

	for _, target := range []string{"/assets/missing.js", "/favicon.ico", "/api/unknown"} {
		if recorder := getStatic(t, web, http.MethodGet, target); recorder.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", target, recorder.Code)
		}
	}
}

func TestWebStaticRejectsNonGet(t *testing.T) {
	web := newStaticTestWeb(fstest.MapFS{"index.html": {Data: []byte("ok")}})
	recorder := getStatic(t, web, http.MethodPost, "/")
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", recorder.Code)
	}
	if got := recorder.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestWebStaticHintsWhenFrontendIsNotBuilt(t *testing.T) {
	// A checkout that never ran npm only embeds the tracked .gitkeep.
	web := newStaticTestWeb(fstest.MapFS{".gitkeep": {Data: nil}})
	recorder := getStatic(t, web, http.MethodGet, "/")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("content type = %q", got)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "npm --prefix frontend run build") {
		t.Fatalf("build hint missing: %s", body)
	}
	if !strings.Contains(body, "Build the frontend first") {
		t.Fatalf("english hint missing: %s", body)
	}
}

func TestEmbeddedWebServesDashboardOrHint(t *testing.T) {
	web := newStaticTestWeb(embeddedWeb())
	recorder := getStatic(t, web, http.MethodGet, "/")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "issuekiller") && !strings.Contains(body, "npm --prefix frontend") {
		t.Fatalf("unexpected embedded page: %s", body)
	}
}

func TestWebSnapshotShowsAReviewFlaggedBySecurity(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.SetPRMeta("o/r", 11, &IssueMeta{Title: "install script", URL: "https://example.com/pull/11"})
	store.SetReviewPhase("o/r", 11, "reviewflagged")
	store.SetSecurityRisk("o/r", 11, riskMalicious, []string{"pipes a download into a shell"})

	cfg := &Config{File: "config.json", PlanParallel: 1, ImplementParallel: 1, Repos: []RepoConfig{{FullName: "o/r", CodingAgent: "opencode"}}}
	router := NewRouter(&Config{PlanParallel: 1, ImplementParallel: 1}, map[string]*AppContext{"o/r": {}}, "bot", store, NewSilentLogger())
	web := &webServer{cfg: cfg, router: router, store: store, log: NewSilentLogger()}

	snapshot := web.snapshot()
	if len(snapshot.Tasks) != 1 {
		t.Fatalf("tasks = %+v, want the flagged review", snapshot.Tasks)
	}
	task := snapshot.Tasks[0]
	if task.Kind != "review" || task.Phase != "reviewflagged" || task.PhaseLabel != "安全风险" {
		t.Fatalf("task = %+v", task)
	}
	if snapshot.Waiting != 1 || snapshot.Repos[0].Counts["reviewflagged"] != 1 {
		t.Fatalf("waiting = %d, counts = %+v", snapshot.Waiting, snapshot.Repos[0].Counts)
	}
}
