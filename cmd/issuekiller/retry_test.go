package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsNetworkFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "url error from the GitHub client",
			err:  &url.Error{Op: "Get", URL: "https://api.github.com/user", Err: errors.New("dial tcp: i/o timeout")},
			want: true,
		},
		{
			name: "a real HTTP timeout is still an outage",
			err:  &url.Error{Op: "Get", URL: "https://api.github.com/user", Err: context.DeadlineExceeded},
			want: true,
		},
		{
			name: "a wrapped job deadline is not an outage",
			err:  fmt.Errorf("plan failed: %w", context.DeadlineExceeded),
			want: false,
		},
		{
			name: "opencode provider event",
			err:  errors.New("plan failed: coding agent exited 1 (no stderr): ETIMEDOUT: Unable to connect. Is the computer able to access the url?"),
			want: true,
		},
		{
			name: "proxy refused the connection",
			err:  errors.New("implement failed: dial socks5 proxy: dial tcp 192.168.10.10:10808: connect: connection refused"),
			want: true,
		},
		{
			name: "dns failure",
			err:  &net.DNSError{Err: "no such host", Name: "api.github.com"},
			want: true,
		},
		{
			name: "git behind a dead proxy",
			err:  errors.New("fetch base: git fetch failed: fatal: unable to access 'https://github.com/acme/app.git/': Failed to connect to github.com port 443 after 75001 ms: Couldn't connect to server"),
			want: true,
		},
		{
			name: "cancelled stays a cancellation",
			err:  fmt.Errorf("job failed: %w", context.Canceled),
			want: false,
		},
		{
			name: "stage timeout is the agent's own problem",
			err:  errors.New("coding agent timed out after 15m0s"),
			want: false,
		},
		{
			name: "a rejected credential must not be retried",
			err:  &APIError{Status: http.StatusUnauthorized, Message: "Bad credentials"},
			want: false,
		},
		{
			name: "empty plan is a real failure",
			err:  errors.New("plan is empty"),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNetworkFailure(tc.err); got != tc.want {
				t.Fatalf("isNetworkFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestNetworkRetryDelayCaps(t *testing.T) {
	want := map[int]time.Duration{
		0: time.Minute,
		1: time.Minute,
		2: 2 * time.Minute,
		3: 4 * time.Minute,
		4: 8 * time.Minute,
		5: 15 * time.Minute,
		9: 15 * time.Minute,
	}
	for attempt, expected := range want {
		if got := networkRetryDelay(attempt); got != expected {
			t.Fatalf("networkRetryDelay(%d) = %s, want %s", attempt, got, expected)
		}
	}
}

func TestNetworkRetryStageOnlyCoversTheFirstPass(t *testing.T) {
	network := errors.New("plan failed: ETIMEDOUT: Unable to connect")
	cases := []struct {
		name string
		st   IssueState
		err  error
		want string
	}{
		{"planning resumes the plan", IssueState{Phase: "planning"}, network, "plan"},
		{"first implementation resumes the work", IssueState{Phase: "implementing"}, network, "work"},
		{"a fetch before the work is resumed", IssueState{Phase: "implementing"}, errors.New("fetch base: git fetch failed: Failed to connect"), "work"},
		{"a revision already has a PR", IssueState{Phase: "implementing", PRNumber: 7}, network, ""},
		{"an open PR belongs to the CI scans", IssueState{Phase: "pr_open", PRNumber: 7}, network, ""},
		{"a real failure is not resumed", IssueState{Phase: "planning"}, errors.New("plan is empty"), ""},
		{"a push after the implementation is not redone", IssueState{Phase: "implementing"}, errors.New("push: Failed to connect to github.com"), ""},
		{"a failed PR creation is not redone", IssueState{Phase: "implementing"}, errors.New("create PR: dial tcp: i/o timeout"), ""},
		{"a commit failure is not redone", IssueState{Phase: "implementing"}, errors.New("commit: unable to connect"), ""},
		{"a self-review repair failure is not redone", IssueState{Phase: "implementing"}, errors.New("self-review repair: Failed to connect"), ""},
		{"a failed plan post is not redone", IssueState{Phase: "planning"}, errors.New("post plan: Failed to connect"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkRetryStage(tc.st, tc.err); got != tc.want {
				t.Fatalf("networkRetryStage(%+v) = %q, want %q", tc.st, got, tc.want)
			}
		})
	}
}

func TestNetworkRetryDue(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		at   string
		want bool
	}{
		{"missing timestamp retries now", "", true},
		{"past timestamp is due", now.Add(-time.Minute).Format(time.RFC3339), true},
		{"future timestamp waits", now.Add(time.Hour).Format(time.RFC3339), false},
		{"unparsable timestamp retries now", "not-a-date", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkRetryDue(IssueState{NetworkRetryAt: tc.at}, now); got != tc.want {
				t.Fatalf("networkRetryDue(%q) = %v, want %v", tc.at, got, tc.want)
			}
		})
	}
}

// blockedAPI is a fake GitHub issue that tracks the two lifecycle labels and
// the posted comments, so a test can assert what the owner would actually see.
type blockedAPI struct {
	mu            sync.Mutex
	labels        []string
	comments      []string
	failAll       bool
	labelStatus   int
	commentStatus int
}

func (b *blockedAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		failComment := b.commentStatus != 0 && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments")
		if b.failAll || (b.labelStatus != 0 && strings.Contains(r.URL.Path, "/labels")) || failComment {
			// 4xx instead of a 5xx by default: the client retries transient
			// server errors with a backoff, which would only slow the test down.
			status := b.labelStatus
			if failComment {
				status = b.commentStatus
			}
			if b.failAll {
				status = http.StatusBadRequest
			}
			w.WriteHeader(status)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
			payload := make([]map[string]string, 0, len(b.labels))
			for _, name := range b.labels {
				payload = append(payload, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(payload)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/labels/"):
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			kept := b.labels[:0]
			for _, item := range b.labels {
				if item != name {
					kept = append(kept, item)
				}
			}
			b.labels = kept
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			var body struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			b.labels = append(b.labels, body.Labels...)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			b.comments = append(b.comments, body.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 900 + len(b.comments)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (b *blockedAPI) snapshot() (labels, comments []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.labels...), append([]string(nil), b.comments...)
}

func (b *blockedAPI) setFailAll(fail bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failAll = fail
}

func (b *blockedAPI) setFailLabels(status int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.labelStatus = status
}

func (b *blockedAPI) setFailComments(status int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commentStatus = status
}

func newBlockedTestApp(t *testing.T) (*blockedAPI, *AppContext) {
	t.Helper()
	fixture := &blockedAPI{}
	gh, _ := newFakeAPI(t, fixture.handler(t))
	store := newTestStore(t)
	app := &AppContext{
		Cfg:        &Config{},
		Repo:       RepoConfig{FullName: "acme/app", Language: "en"},
		GH:         gh,
		Store:      store,
		Log:        NewSilentLogger(),
		AgentLogin: "bot",
	}
	return fixture, app
}

func newBlockedTestRouter(store *Store, app *AppContext) *Router {
	return NewRouter(
		&Config{PlanParallel: 1, ImplementParallel: 1},
		map[string]*AppContext{"acme/app": app},
		"bot", store, NewSilentLogger(),
	)
}

func TestBlockIssueSchedulesNetworkRetry(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.Phase = "planning" })

	blockIssue(context.Background(), app, 5, errors.New("plan failed: coding agent exited 1 (no stderr): ETIMEDOUT: Unable to connect"))

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" || st.NetworkRetryStage != "plan" || st.NetworkRetries != 1 {
		t.Fatalf("state = %+v, want a blocked plan retry on its first attempt", st)
	}
	if st.BlockNoticePending {
		t.Fatal("a network failure must wait for the retry, not leave a notice debt")
	}
	labels, comments := fixture.snapshot()
	if len(comments) != 0 {
		t.Fatalf("posted %d comments during the outage, want none: %v", len(comments), comments)
	}
	if !hasLabelName(labels, workingLabel) {
		t.Fatalf("labels = %v, want %s while the retry is pending", labels, workingLabel)
	}
	at, err := time.Parse(time.RFC3339, st.NetworkRetryAt)
	if err != nil {
		t.Fatalf("NetworkRetryAt = %q: %v", st.NetworkRetryAt, err)
	}
	if wait := time.Until(at); wait < 30*time.Second || wait > 2*time.Minute {
		t.Fatalf("first retry in %s, want about a minute", wait)
	}
}

func TestBlockIssueRetryKeepsTheAttemptCount(t *testing.T) {
	_, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "planning"
		st.NetworkRetryStage = "plan"
		st.NetworkRetries = 3
	})

	blockIssue(context.Background(), app, 5, errors.New("plan failed: ETIMEDOUT: Unable to connect"))

	st := app.Store.Issue("acme/app", 5)
	if st.NetworkRetries != 3 {
		t.Fatalf("NetworkRetries = %d, want the retry job's attempt to be kept", st.NetworkRetries)
	}
	at, err := time.Parse(time.RFC3339, st.NetworkRetryAt)
	if err != nil {
		t.Fatalf("NetworkRetryAt = %q: %v", st.NetworkRetryAt, err)
	}
	if wait := time.Until(at); wait < 3*time.Minute || wait > 5*time.Minute {
		t.Fatalf("next retry in %s, want the 4m step of the backoff", wait)
	}
}

func TestBlockIssueStillPostsTheFailureNotice(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "implementing"
		st.NetworkRetryStage = "plan"
		st.NetworkRetries = 2
	})

	blockIssue(context.Background(), app, 5, errors.New("implement failed: coding agent exited 1 (no stderr): tests failed"))

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" || st.NetworkRetryStage != "" || st.NetworkRetries != 0 {
		t.Fatalf("state = %+v, want a plain blocked task with no retry armed", st)
	}
	labels, comments := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, want %s", labels, awaitingLabel)
	}
	if len(comments) != 1 {
		t.Fatalf("posted %d comments, want the failure notice", len(comments))
	}
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending set although the notice landed")
	}
	if st.StatusCommentID == 0 {
		t.Fatal("StatusCommentID not recorded, so a 👍 cannot retry")
	}
}

func TestBlockIssueKeepsTheNoticeDebtWhenTheAPIIsDown(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.Phase = "implementing" })
	fixture.setFailComments(http.StatusBadGateway)

	blockIssue(context.Background(), app, 5, errors.New("implement failed: coding agent exited 1 (no stderr): tests failed"))

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" {
		t.Fatalf("Phase = %q, want blocked", st.Phase)
	}
	if !st.BlockNoticePending {
		t.Fatal("BlockNoticePending = false, want the poll to repost the notice")
	}
	_, comments := fixture.snapshot()
	if len(comments) != 0 {
		t.Fatalf("posted %d comments through a dead API, want none", len(comments))
	}
}

// A permanent 4xx on POST /comments is not retried by the poll: a 403 after a
// token change, a 404/410 for a deleted issue or a 422 for a locked one never
// delivers the notice, so the debt must not survive the first scan.
func TestBlockIssueDoesNotRetryAPermanentlyRejectedNotice(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.Phase = "implementing" })
	fixture.setFailComments(http.StatusForbidden)

	blockIssue(context.Background(), app, 5, errors.New("implement failed: coding agent exited 1 (no stderr): tests failed"))

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" {
		t.Fatalf("Phase = %q, want blocked", st.Phase)
	}
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending = true, want a rejected notice left alone")
	}
	labels, _ := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, want %s", labels, awaitingLabel)
	}

	// Even once the API accepts comments again, the poll must not post a notice
	// that the owner never had a chance to answer during the rejection.
	fixture.setFailComments(0)
	router := newBlockedTestRouter(app.Store, app)
	router.retryNetworkBlocked(context.Background(), app)
	if _, comments := fixture.snapshot(); len(comments) != 0 {
		t.Fatalf("posted %d comments through the poll, want a rejected notice not retried", len(comments))
	}
}

// A rejected label (403, or 422 when EnsureLabels could not create the label)
// must not suppress the failure comment. The owner can act on the comment even
// though the label stays wrong, and a permanent 4xx is not retried forever.
func TestBlockIssuePostsTheNoticeWhenTheLabelWriteFails(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) { st.Phase = "implementing" })
	fixture.setFailLabels(http.StatusForbidden)

	blockIssue(context.Background(), app, 5, errors.New("implement failed: coding agent exited 1 (no stderr): tests failed"))

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" {
		t.Fatalf("Phase = %q, want blocked", st.Phase)
	}
	if st.StatusCommentID == 0 {
		t.Fatal("StatusCommentID = 0, want the posted failure notice recorded")
	}
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending = true, want a permanent label error left alone")
	}
	labels, comments := fixture.snapshot()
	if hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, the fake API refused the label write", labels)
	}
	if len(comments) != 1 {
		t.Fatalf("posted %d comments, want the failure notice despite the label error", len(comments))
	}

	router := newBlockedTestRouter(app.Store, app)
	router.retryNetworkBlocked(context.Background(), app)
	if _, again := fixture.snapshot(); len(again) != 1 {
		t.Fatalf("posted %d comments after the notice landed, want 1", len(again))
	}
}

// A transient label failure stays owed, but the notice itself is not posted a
// second time: the poll retries only the missing label.
func TestFinishBlockNoticeRetriesOnlyTheMissingLabel(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "implement failed: tests failed"
	})
	fixture.setFailLabels(http.StatusBadGateway)

	if finishBlockNotice(context.Background(), app, 5, "failure") {
		t.Fatal("finishBlockNotice reported success although the label write failed")
	}
	st := app.Store.Issue("acme/app", 5)
	if !st.BlockNoticePending {
		t.Fatal("BlockNoticePending = false, want the label retried by the poll")
	}
	if st.StatusCommentID == 0 {
		t.Fatal("StatusCommentID = 0, want the landed comment remembered")
	}
	_, comments := fixture.snapshot()
	if len(comments) != 1 {
		t.Fatalf("posted %d comments, want one", len(comments))
	}

	fixture.setFailLabels(0)
	router := newBlockedTestRouter(app.Store, app)
	router.retryNetworkBlocked(context.Background(), app)

	st = app.Store.Issue("acme/app", 5)
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending stayed set after the label landed")
	}
	labels, again := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, want %s after the retry", labels, awaitingLabel)
	}
	if len(again) != 1 {
		t.Fatalf("posted %d comments after the label retry, want no duplicate", len(again))
	}
}

func TestRepostBlockNoticeKeepsTheDebtUntilItLands(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "plan failed: ETIMEDOUT: Unable to connect"
		st.BlockNoticePending = true
	})
	fixture.setFailComments(http.StatusBadGateway)
	router := newBlockedTestRouter(app.Store, app)

	router.retryNetworkBlocked(context.Background(), app)
	if !app.Store.Issue("acme/app", 5).BlockNoticePending {
		t.Fatal("BlockNoticePending cleared although the repost failed")
	}

	fixture.setFailComments(0)
	router.retryNetworkBlocked(context.Background(), app)
	st := app.Store.Issue("acme/app", 5)
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending stayed set after the repost landed")
	}
	if st.StatusCommentID == 0 {
		t.Fatal("StatusCommentID not recorded after the repost")
	}
	labels, comments := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, want %s", labels, awaitingLabel)
	}
	if len(comments) != 1 {
		t.Fatalf("posted %d comments, want one failure notice", len(comments))
	}

	// The debt is paid: another scan must not post a second notice.
	router.retryNetworkBlocked(context.Background(), app)
	if _, again := fixture.snapshot(); len(again) != 1 {
		t.Fatalf("posted %d comments after the debt was paid, want 1", len(again))
	}
}

func TestRetryNetworkBlockedEnqueuesAndBacksOff(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "implement failed: ETIMEDOUT: Unable to connect"
		st.NetworkRetryStage = "work"
		st.NetworkRetries = 1
		st.NetworkRetryAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
	})
	router := newBlockedTestRouter(app.Store, app)

	// The retry job's first read fails, which leaves the attempt armed just
	// like a second outage; nothing in this test reaches the coding agent.
	fixture.setFailAll(true)
	router.retryNetworkBlocked(context.Background(), app)
	router.waitInactive(context.Background(), "acme/app#5", 2*time.Second)
	fixture.setFailAll(false)

	st := app.Store.Issue("acme/app", 5)
	if st.NetworkRetries != 2 {
		t.Fatalf("NetworkRetries = %d, want the retry to count once it was queued", st.NetworkRetries)
	}
	if st.NetworkRetryStage != "work" {
		t.Fatalf("NetworkRetryStage = %q, want the retry to stay armed", st.NetworkRetryStage)
	}
	at, err := time.Parse(time.RFC3339, st.NetworkRetryAt)
	if err != nil {
		t.Fatalf("NetworkRetryAt = %q: %v", st.NetworkRetryAt, err)
	}
	if time.Until(at) <= 0 {
		t.Fatalf("NetworkRetryAt = %s, want the next attempt in the future", at)
	}

	// Still backing off: a scan inside the window must not spend another try.
	router.retryNetworkBlocked(context.Background(), app)
	if got := app.Store.Issue("acme/app", 5).NetworkRetries; got != 2 {
		t.Fatalf("NetworkRetries = %d after a scan inside the backoff window, want 2", got)
	}
}

func TestRetryNetworkBlockedStopsAtTheBudget(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "blocked"
		st.BlockedReason = "plan failed: ETIMEDOUT: Unable to connect"
		st.NetworkRetryStage = "plan"
		st.NetworkRetries = networkRetryAttempts
	})
	router := newBlockedTestRouter(app.Store, app)

	router.retryNetworkBlocked(context.Background(), app)
	router.waitInactive(context.Background(), "acme/app#5", 2*time.Second)

	st := app.Store.Issue("acme/app", 5)
	if st.NetworkRetryStage != "" || st.NetworkRetries != 0 || st.NetworkRetryAt != "" {
		t.Fatalf("state = %+v, want the exhausted retry cleared", st)
	}
	if st.BlockNoticePending {
		t.Fatal("BlockNoticePending set although the API answered")
	}
	labels, comments := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) {
		t.Fatalf("labels = %v, want %s once the budget ran out", labels, awaitingLabel)
	}
	if len(comments) != 1 {
		t.Fatalf("posted %d comments, want one exhaustion notice", len(comments))
	}
	if !strings.Contains(comments[0], "Gave up after 5 attempts") {
		t.Fatalf("notice = %q, want the retry count", comments[0])
	}

	router.retryNetworkBlocked(context.Background(), app)
	if _, again := fixture.snapshot(); len(again) != 1 {
		t.Fatalf("posted %d comments after giving up, want no duplicate", len(again))
	}
}

func TestRetryNetworkBlockedDropsStaleBookkeeping(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "pr_open"
		st.NetworkRetryStage = "work"
		st.NetworkRetries = 2
		st.NetworkRetryAt = time.Now().Format(time.RFC3339)
		st.BlockNoticePending = true
	})
	router := newBlockedTestRouter(app.Store, app)

	router.retryNetworkBlocked(context.Background(), app)

	st := app.Store.Issue("acme/app", 5)
	if st.NetworkRetryStage != "" || st.NetworkRetries != 0 || st.NetworkRetryAt != "" || st.BlockNoticePending {
		t.Fatalf("state = %+v, want the stale retry bookkeeping cleared", st)
	}
	_, comments := fixture.snapshot()
	if len(comments) != 0 {
		t.Fatalf("posted %d comments for a task that moved on, want none", len(comments))
	}
}

// A retry job moves the phase to planning/implementing before it runs, so the
// poll must not treat that phase as "the retry bookkeeping is stale" while the
// job still owns the key: clearing it resets the attempt budget to one on the
// next failure.
func TestRetryNetworkBlockedLeavesARunningRetryAlone(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	at := time.Now().Add(-time.Minute).Format(time.RFC3339)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "planning"
		st.BlockedReason = "plan failed: ETIMEDOUT: Unable to connect"
		st.NetworkRetryStage = "plan"
		st.NetworkRetries = 2
		st.NetworkRetryAt = at
	})
	router := newBlockedTestRouter(app.Store, app)
	router.mu.Lock()
	router.active["acme/app#5"] = true
	router.mu.Unlock()

	router.retryNetworkBlocked(context.Background(), app)

	st := app.Store.Issue("acme/app", 5)
	if st.NetworkRetryStage != "plan" || st.NetworkRetries != 2 || st.NetworkRetryAt != at {
		t.Fatalf("state = %+v, want the running retry's counters untouched", st)
	}
	if _, comments := fixture.snapshot(); len(comments) != 0 {
		t.Fatalf("posted %d comments for a retry that is still running, want none", len(comments))
	}
}

// A retry job that finishes with failed checks parks the task itself, without
// going through blockIssue. The armed retry must be cleared then, or the poll
// reruns the implementation and finally claims the network never came back.
func TestReportCheckFailuresClearsNetworkRetry(t *testing.T) {
	fixture, app := newBlockedTestApp(t)
	app.Store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "implementing"
		st.NetworkRetryStage = "work"
		st.NetworkRetries = 2
		st.NetworkRetryAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	})

	reportCheckFailures(context.Background(), app, 5, "/tmp/worktree", []CheckResult{
		{Name: "test", OK: false, OutputTail: "boom"},
	})

	st := app.Store.Issue("acme/app", 5)
	if st.Phase != "blocked" || st.BlockedReason != "checks failed" {
		t.Fatalf("state = %+v, want the task parked on its checks", st)
	}
	if st.NetworkRetryStage != "" || st.NetworkRetries != 0 || st.NetworkRetryAt != "" || st.BlockNoticePending {
		t.Fatalf("state = %+v, want the retry bookkeeping cleared", st)
	}
	labels, comments := fixture.snapshot()
	if !hasLabelName(labels, awaitingLabel) || len(comments) != 1 {
		t.Fatalf("labels = %v, comments = %v; want the normal check-failure notice", labels, comments)
	}
}

// A successful retry opens a PR and the CI settle may block it before the next
// scan. That self-park must clear the retry too, otherwise the scan reruns the
// whole implementation instead of leaving the CI block for retryBlockedCI.
func TestSettleCIGateClearsNetworkRetry(t *testing.T) {
	store := newTestStore(t)
	store.UpdateIssue("acme/app", 5, func(st *IssueState) {
		st.Phase = "implementing"
		st.NetworkRetryStage = "work"
		st.NetworkRetries = 3
		st.NetworkRetryAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	})
	gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/workflows"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/abc123/check-runs"):
			_ = json.NewEncoder(w).Encode(CheckRuns{TotalCount: 1, CheckRuns: []CheckRun{
				testCheckRun("test", "completed", conclusion("failure"), time.Now(), nil),
			}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/master/check-runs"):
			_ = json.NewEncoder(w).Encode(CheckRuns{})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 901})
		default:
			w.WriteHeader(http.StatusOK)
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

	pr := PullRequest{Number: 50}
	pr.Head.SHA = "abc123"
	pr.Base.Ref = "master"
	if ready, _ := settleCIGate(context.Background(), app, Issue{Number: 5}, pr); ready {
		t.Fatal("settleCIGate reported a red PR as ready")
	}

	st := store.Issue("acme/app", 5)
	if st.Phase != "blocked" || !st.BlockedByCI {
		t.Fatalf("state = %+v, want a CI-blocked task", st)
	}
	if st.NetworkRetryStage != "" || st.NetworkRetries != 0 || st.NetworkRetryAt != "" || st.BlockNoticePending {
		t.Fatalf("state = %+v, want the retry bookkeeping cleared", st)
	}
}

func hasLabelName(labels []string, want string) bool {
	for _, name := range labels {
		if name == want {
			return true
		}
	}
	return false
}
