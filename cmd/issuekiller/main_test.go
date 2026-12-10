package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testProxyPassword is a placeholder credential; the tests below assert it
// never reaches an error message, a log line or the wizard output.
const testProxyPassword = "s3cr3t-proxy-pw"

func TestParseProxy(t *testing.T) {
	proxy, err := parseProxy("socks5h://127.0.0.1:10808")
	if err != nil {
		t.Fatal(err)
	}
	if proxy.Scheme != "socks5h" || proxy.Host != "127.0.0.1" || proxy.Port != "10808" {
		t.Fatalf("unexpected proxy: %+v", proxy)
	}
	if proxy.goEnvValue() != "socks5://127.0.0.1:10808" {
		t.Fatalf("go env value = %q", proxy.goEnvValue())
	}

	typo, err := parseProxy("socks5h:/x127.0.0.1:10808")
	if err != nil {
		t.Fatal(err)
	}
	if typo.Raw != "socks5h://127.0.0.1:10808" {
		t.Fatalf("typo raw = %q", typo.Raw)
	}

	if _, err := parseProxy("ftp://127.0.0.1:21"); err == nil {
		t.Fatal("expected unsupported protocol error")
	}
	// parseProxy errors reach daemon.log, the terminal and the dashboard, so
	// they must name the problem without echoing the password.
	for _, raw := range []string{
		"http://user:" + testProxyPassword + "@host",     // missing port
		"http://user:" + testProxyPassword + "@host:abc", // invalid port
		"http:user:" + testProxyPassword + "@host:3128",  // missing "//" keeps userinfo in Opaque
		"http:/user:" + testProxyPassword + "@host:3128", // single slash keeps userinfo in the path
	} {
		_, err := parseProxy(raw)
		if err == nil {
			t.Fatalf("parseProxy(%q) succeeded, want an error", raw)
		}
		if strings.Contains(err.Error(), testProxyPassword) {
			t.Fatalf("parseProxy(%q) error leaks the password: %v", raw, err)
		}
	}
	// A diagnosable cause must survive the redaction: the invalid port is what
	// tells the user which part of the URL to fix.
	if _, err := parseProxy("http://user:" + testProxyPassword + "@host:abc"); err == nil || !strings.Contains(err.Error(), "invalid port") {
		t.Fatalf("invalid port error lost its cause: %v", err)
	}
	empty, err := parseProxy("")
	if err != nil || empty != nil {
		t.Fatalf("empty proxy = %+v, %v", empty, err)
	}
}

func TestRedactProxyURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "http password",
			raw:  "http://user:" + testProxyPassword + "@host:3128",
			want: "http://user:***@host:3128",
		},
		{
			name: "socks password",
			raw:  "socks5h://user:" + testProxyPassword + "@host:1080",
			want: "socks5h://user:***@host:1080",
		},
		{
			name: "username without password",
			raw:  "http://user@host:3128",
			want: "http://user@host:3128",
		},
		{
			name: "no userinfo",
			raw:  "http://host:3128",
			want: "http://host:3128",
		},
		{
			name: "empty",
			raw:  "",
			want: "",
		},
		{
			name: "at sign in path does not move the mask",
			raw:  "http://user:" + testProxyPassword + "@host:3128/path@x",
			want: "http://user:***@host:3128/path@x",
		},
		{
			name: "at sign in query does not move the mask",
			raw:  "http://user:" + testProxyPassword + "@host:3128?x=@y",
			want: "http://user:***@host:3128?x=@y",
		},
		{
			name: "opaque userinfo without slashes",
			raw:  "http:user:" + testProxyPassword + "@host:3128",
			want: "invalid-proxy (redacted)",
		},
		{
			name: "single slash userinfo",
			raw:  "http:/user:" + testProxyPassword + "@host:3128",
			want: "invalid-proxy (redacted)",
		},
		{
			name: "invalid URL with password",
			raw:  "http://user:" + testProxyPassword + "@[example.invalid",
			want: "invalid-proxy (redacted)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactProxyURL(tt.raw)
			if got != tt.want {
				t.Fatalf("redactProxyURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
			if strings.Contains(got, testProxyPassword) {
				t.Fatalf("redacted URL contains the password: %q", got)
			}
		})
	}
}

func TestGitProxyEntries(t *testing.T) {
	proxy, _ := parseProxy("socks5h://127.0.0.1:10808")
	entries := gitProxyEntries(proxy)
	if len(entries) != 2 || entries[0][0] != "http.proxy" || entries[1][1] != "socks5h://127.0.0.1:10808" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if gitProxyEntries(nil) != nil {
		t.Fatal("nil proxy should have no entries")
	}
}

func TestNormalizeRepos(t *testing.T) {
	raw := json.RawMessage(`{"me/one": {}, "me/two": {"codingAgent": "claude"}}`)
	repos, err := normalizeRepos(raw, repoOptions{Approvers: []string{"me"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 {
		t.Fatalf("len = %d", len(repos))
	}
	if repos[0].Approvers[0] != "me" {
		t.Fatalf("approvers = %+v", repos[0].Approvers)
	}
	if repos[0].CodingAgent != "opencode" {
		t.Fatalf("default codingAgent = %q", repos[0].CodingAgent)
	}
	if repos[1].CodingAgent != "claude" {
		t.Fatalf("codingAgent = %q", repos[1].CodingAgent)
	}
	if _, err := normalizeRepos(json.RawMessage(`{"me/x": {"codingAgent": "vim"}}`), repoOptions{}); err == nil {
		t.Fatal("expected unsupported codingAgent error")
	}

	if _, err := normalizeRepos(json.RawMessage(`["me/dup","me/dup"]`), repoOptions{}); err == nil {
		t.Fatal("expected duplicate error")
	}
	if _, err := normalizeRepos(json.RawMessage(`"nope"`), repoOptions{}); err == nil {
		t.Fatal("expected type error")
	}
	if _, err := normalizeRepos(json.RawMessage(`[]`), repoOptions{}); err == nil {
		t.Fatal("expected empty error")
	}
}

// autoReview is on by default (the repo owner asked for review-on-receipt) and
// only an explicit false per repo opts out.
func TestAutoReviewConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		body string
		want bool
	}{
		{`{"repos": ["acme/one"]}`, true},
		{`{"repos": {"acme/one": {}}}`, true},
		{`{"repos": {"acme/one": {"autoReview": true}}}`, true},
		{`{"repos": [{"repo": "acme/one", "autoReview": true}]}`, true},
		{`{"repos": {"acme/one": {"autoReview": false}}}`, false},
		{`{"repos": [{"repo": "acme/one", "autoReview": false}]}`, false},
	}
	for _, c := range cases {
		write(c.body)
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if got := cfg.Repos[0].AutoReview; got != c.want {
			t.Fatalf("%s: autoReview = %v, want %v", c.body, got, c.want)
		}
	}
}

func TestIsMentionAndCommands(t *testing.T) {
	if !isMention("hey @my-agent look", "my-agent") {
		t.Fatal("expected mention")
	}
	if isMention("hey @my-agent-2", "my-agent") {
		t.Fatal("longer login must not match")
	}
	if isMention("nothing here", "my-agent") {
		t.Fatal("unexpected mention")
	}

	cases := map[string]string{
		"@my-agent lgtm":             "approve",
		"@my-agent continue":         "approve",
		"@my-agent 继续":               "approve",
		"@my-agent lgtm 👍":           "approve",
		"@my-agent 合并":               "merge",
		"@my-agent 合并吧":              "merge",
		"@my-agent merge":            "merge",
		"@my-agent ship":             "merge",
		"@my-agent cancel":           "cancel",
		"@my-agent 停止":               "cancel",
		"lgtm":                       "",
		"@my-agent looks good, lgtm": "",
		"@my-agent 样式有点丑，合并到 input-group 里": "",
		"@my-agent 继续改":           "",
		"@my-agent 这个方案 lgtm，but": "",
		// Quoted lines are stripped before parsing: a quote-reply that ends
		// in a command parses, and a mention that only exists inside the
		// quote does not count.
		"> ### 🤖 流程出错\n> ```\n> fetch base: git fetch failed (exit 128)\n> ```\n> \n> 回复 `@my-agent continue` 重试。\n\n@my-agent continue": "approve",
		"@my-agent continue\n> some quoted noise": "approve",
		"> 回复 `@my-agent continue` 重试。":           "",
		"> @my-agent lgtm":                        "",
		"> ### 🤖 流程出错\n> ```\n> boom\n> ```":      "",
	}
	for input, expected := range cases {
		if got := resolveCommand(input, true, "my-agent"); got != expected {
			t.Fatalf("resolveCommand(%q) = %q, want %q", input, got, expected)
		}
	}
	if got := resolveCommand("@my-agent lgtm", false, "my-agent"); got != "" {
		t.Fatalf("non-approver command = %q, want empty", got)
	}
}

func TestStripQuotedLines(t *testing.T) {
	cases := map[string]string{
		"@bot continue":                     "@bot continue",
		"> quoted\n\n@bot continue":         "@bot continue",
		"> a\n> b\n\n@bot lgtm\n> trailing": "@bot lgtm",
		"> only a quote":                    "",
		"> nested\n>> deeper\n\ntext":       "text",
		"  > indented quote\ntext":          "text",
		"":                                  "",
	}
	for input, expected := range cases {
		if got := stripQuotedLines(input); got != expected {
			t.Fatalf("stripQuotedLines(%q) = %q, want %q", input, got, expected)
		}
	}
}

func TestLooksLikeQuestion(t *testing.T) {
	cases := map[string]bool{
		"为什么失败了？":                           true,
		"为什么失败了":                            true,
		"怎么做":                               true,
		"好了吗":                               true,
		"is this done?":                     true,
		"why did it fail?":                  true,
		"can you retry":                     false,
		"Do the same for the CLI flag":      false,
		"Can you also add a test":           false,
		"Can you also add a test?":          false,
		"Can you retry?":                    false,
		"Could you add a test?":             false,
		"Could you tell me why it failed?":  true,
		"Can you explain why CI failed?":    true,
		"How did this happen?":              true,
		"https://host/x?tab=readme":         false,
		"look at https://host/x?tab=readme": false,
		"why did it fail":                   false,
		"thanks, looks good":                false,
		"顺便把超时也修了":                          false,
		"继续":                                false,
		"ok":                                false,
		"收到":                                false,
	}
	for input, expected := range cases {
		if got := looksLikeQuestion(input); got != expected {
			t.Fatalf("looksLikeQuestion(%q) = %v, want %v", input, got, expected)
		}
	}
}

func TestIsRelevantIssue(t *testing.T) {
	base := Issue{Number: 1, User: User{Login: "human"}}
	if !isRelevantIssue(Issue{Number: 1, User: User{Login: "human"}, Assignees: []User{{Login: "my-agent"}}}, "my-agent") {
		t.Fatal("assignee should be relevant")
	}
	mentioned := base
	mentioned.Body = "cc @my-agent"
	if !isRelevantIssue(mentioned, "my-agent") {
		t.Fatal("mention should be relevant")
	}
	pr := base
	pr.PullRequest = &struct{}{}
	if isRelevantIssue(pr, "my-agent") {
		t.Fatal("PR must be ignored")
	}
	self := base
	self.User = User{Login: "my-agent"}
	if isRelevantIssue(self, "my-agent") {
		t.Fatal("self-authored issue must be ignored")
	}
}

func TestClosablePhase(t *testing.T) {
	for _, phase := range []string{"new", "planning", "implementing", "awaiting_approval", "blocked", "pr_open", "cancelled"} {
		if !closablePhase(phase) {
			t.Fatalf("%q should be closable", phase)
		}
	}
	for _, phase := range []string{"", "done", "merging"} {
		if closablePhase(phase) {
			t.Fatalf("%q should not be closable", phase)
		}
	}
}

func TestIsAgentComment(t *testing.T) {
	if !isAgentComment("### 🤖 修复计划\n\nReply **LGTM** to proceed.") {
		t.Fatal("legacy bot heading should be daemon output")
	}
	if !isAgentComment("### 🤖 已完成\n\n" + agentCommentMarker) {
		t.Fatal("marked comment should be daemon output")
	}
	if !isAgentComment("### 🤖 已完成\n\n" + legacyAgentCommentMarker) {
		t.Fatal("comment written before the rename should still be daemon output")
	}
	if isAgentComment("lgtm") {
		t.Fatal("a plain command from the bot account is not daemon output")
	}
	if isAgentComment("看起来不错，`### 🤖` 是标题") {
		t.Fatal("inline heading text must not be treated as daemon output")
	}
}

// The rename must not lose the token or the worktrees of an existing install.
func TestMigrateStateDirAdoptsLegacyDirectory(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, legacyStateDirName)
	for _, rel := range []string{"token", "worktrees/acme", "state.json", "logs"} {
		if err := os.MkdirAll(filepath.Join(legacy, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacy, rel), []byte(rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := migrateStateDirIn(home); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"token", "worktrees/acme", "state.json", "logs"} {
		if _, err := os.Stat(filepath.Join(home, stateDirName, rel)); err != nil {
			t.Fatalf("%s was not adopted: %v", rel, err)
		}
	}
	if _, err := os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy directory still exists: %v", err)
	}
}

func TestMigrateStateDirKeepsExistingNewDirectory(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, stateDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, stateDirName, "token"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, legacyStateDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, legacyStateDirName, "token"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := migrateStateDirIn(home); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, stateDirName, "token"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("token = %q, want the existing new directory untouched", data)
	}
	if _, err := os.Stat(filepath.Join(home, legacyStateDirName, "token")); err != nil {
		t.Fatalf("legacy directory should be left alone: %v", err)
	}
}

func TestEnvValuePrefersRenamedVariable(t *testing.T) {
	t.Setenv("ISSUEKILLER_TEST_VALUE", "new")
	t.Setenv("GHIK_TEST_VALUE", "old")
	if got := envValue("ISSUEKILLER_TEST_VALUE", "GHIK_TEST_VALUE"); got != "new" {
		t.Fatalf("value = %q, want the renamed variable", got)
	}
	t.Setenv("ISSUEKILLER_TEST_VALUE", "")
	if got := envValue("ISSUEKILLER_TEST_VALUE", "GHIK_TEST_VALUE"); got != "old" {
		t.Fatalf("value = %q, want the legacy fallback", got)
	}
}

func TestIsDaemonChildAcceptsLegacyVariable(t *testing.T) {
	t.Setenv(daemonChildEnv, "")
	t.Setenv(legacyDaemonChildEnv, "1")
	if !isDaemonChild() {
		t.Fatal("GHIK_DAEMON_CHILD should still mark a daemon child")
	}
	t.Setenv(legacyDaemonChildEnv, "")
	if isDaemonChild() {
		t.Fatal("an unset child marker must not detach from the parent")
	}
	t.Setenv(daemonChildEnv, "1")
	if !isDaemonChild() {
		t.Fatal("ISSUEKILLER_DAEMON_CHILD should mark a daemon child")
	}
}

func TestResolveCommandApproverOnly(t *testing.T) {
	for _, body := range []string{"@my-agent lgtm", "@my-agent 合并", "@my-agent cancel"} {
		if got := resolveCommand(body, false, "my-agent"); got != "" {
			t.Fatalf("non-approver %q = %q, want empty", body, got)
		}
	}
}

func TestWasReopened(t *testing.T) {
	if !wasReopened(IssueState{Phase: "done"}) {
		t.Fatal("an open done issue was reopened")
	}
	if wasReopened(IssueState{Phase: "cancelled"}) {
		t.Fatal("cancel via comment keeps the issue open; must not resume")
	}
	if !wasReopened(IssueState{Phase: "cancelled", IssueClosed: true}) {
		t.Fatal("cancelled by closing the issue should resume when reopened")
	}
	for _, phase := range []string{"", "new", "planning", "implementing", "pr_open", "blocked"} {
		if wasReopened(IssueState{Phase: phase}) {
			t.Fatalf("%q must not count as reopened", phase)
		}
	}
}

func TestHasThumbsUp(t *testing.T) {
	reactions := []Reaction{
		{Content: "eyes", User: User{Login: "alice"}},
		{Content: "+1", User: User{Login: "bob"}},
	}
	if !hasThumbsUp(reactions, "bob") {
		t.Fatal("bob's 👍 should be found")
	}
	if hasThumbsUp(reactions, "alice") {
		t.Fatal("alice only left 👀")
	}
	if hasThumbsUp([]Reaction{{Content: "-1", User: User{Login: "bob"}}}, "bob") {
		t.Fatal("👎 must not approve")
	}
}

func TestMissingHookEvents(t *testing.T) {
	if got := missingHookEvents(hookEvents); len(got) != 0 {
		t.Fatalf("nothing should be missing, got %v", got)
	}
	got := missingHookEvents([]string{"issues", "issue_comment"})
	want := []string{"reaction", "pull_request", "pull_request_review", "pull_request_review_comment"}
	if len(got) != len(want) {
		t.Fatalf("missing events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("missing events = %v, want %v", got, want)
		}
	}
}

func TestChecksSummary(t *testing.T) {
	got := checksSummary("zh", []CheckResult{{Name: "go test", OK: true}, {Name: "lint", OK: true}})
	want := "✅ 检查通过（2 项）\n- ✅ go test\n- ✅ lint"
	if got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	got = checksSummary("zh", []CheckResult{{Name: "go test", OK: true}, {Name: "lint", OK: false}})
	want = "❌ 检查未通过（1/2 项）\n- ✅ go test\n- ❌ lint"
	if got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if got := checksSummary("zh", nil); got != "" {
		t.Fatalf("empty summary = %q", got)
	}
	if got := checkLabel(CheckResult{Cmd: "node /tmp/run/verify.js verify"}); got != "node verify.js verify" {
		t.Fatalf("fallback label = %q", got)
	}
}

func TestRouterSeparatesPlanAndWorkPools(t *testing.T) {
	cfg := &Config{PlanParallel: 1, ImplementParallel: 1}
	contexts := map[string]*AppContext{"repo": {}}
	router := NewRouter(cfg, contexts, "bot", nil, NewSilentLogger())

	block := make(chan struct{})
	started := make(chan struct{})
	planRan := make(chan struct{})
	t.Cleanup(func() { close(block) })

	router.enqueue("repo", "repo#1", stageWork, func(ctx context.Context) {
		close(started)
		<-block
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("work job did not start")
	}

	router.enqueue("repo", "repo#2", stagePlan, func(ctx context.Context) { close(planRan) })
	select {
	case <-planRan:
	case <-time.After(2 * time.Second):
		t.Fatal("plan job was blocked behind the work pool")
	}
}

func TestLoadConfigParallelKeys(t *testing.T) {
	cases := []struct {
		body       string
		want       int
		deprecated bool
	}{
		{`{"repos":["me/app"],"implementParallel":2}`, 2, false},
		{`{"repos":["me/app"],"maxParallel":3}`, 3, true},
		{`{"repos":["me/app"]}`, 1, false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if cfg.ImplementParallel != c.want || cfg.DeprecatedMaxParallel != c.deprecated {
			t.Fatalf("%s: implementParallel=%d deprecated=%v", c.body, cfg.ImplementParallel, cfg.DeprecatedMaxParallel)
		}
	}
}

// The review has its own budget: sharing planTimeoutMin cut complete reviews off
// at the last step, because a review builds and tests base and head.
func TestLoadConfigReviewTimeout(t *testing.T) {
	cases := []struct {
		body string
		want time.Duration
	}{
		{`{"repos":["me/app"]}`, defaultReviewTimeout},
		{`{"repos":["me/app"],"planTimeoutMin":5}`, defaultReviewTimeout},
		{`{"repos":["me/app"],"reviewTimeoutMin":45}`, 45 * time.Minute},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if cfg.ReviewTimeout != c.want {
			t.Fatalf("%s: reviewTimeout = %s, want %s", c.body, cfg.ReviewTimeout, c.want)
		}
	}
}

func TestLoadConfigSelfReviewRounds(t *testing.T) {
	cases := []struct {
		body string
		want int
	}{
		{`{"repos":["me/app"]}`, defaultSelfReviewRounds},
		{`{"repos":["me/app"],"selfReviewRounds":0}`, defaultSelfReviewRounds},
		{`{"repos":["me/app"],"selfReviewRounds":3}`, 3},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if cfg.SelfReviewRounds != c.want {
			t.Fatalf("%s: selfReviewRounds = %d, want %d", c.body, cfg.SelfReviewRounds, c.want)
		}
	}
}

func TestLoadConfigRelease(t *testing.T) {
	body := `{"repos":{"me/app":{"release":{"enabled":true,"intervalDays":3}},"me/plain":{}}}`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 2 {
		t.Fatalf("repos = %+v", cfg.Repos)
	}
	// The object form is sorted by repo name.
	want := ReleaseConfig{Enabled: true, IntervalDays: 3, Time: "09:00", VPrefix: true}
	if cfg.Repos[0].Release != want {
		t.Fatalf("release = %+v, want %+v", cfg.Repos[0].Release, want)
	}
	defaults := ReleaseConfig{Enabled: false, IntervalDays: 1, Time: "09:00", VPrefix: true}
	if cfg.Repos[1].Release != defaults {
		t.Fatalf("default release = %+v, want %+v", cfg.Repos[1].Release, defaults)
	}

	// release.time is optional; an explicit time is validated and stored as
	// HH:MM, including the single-digit form a human may type.
	timed := `{"repos":{"me/app":{"release":{"enabled":true,"time":"18:30"}},"me/early":{"release":{"time":"7:05"}}}}`
	if err := os.WriteFile(path, []byte(timed), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Repos[0].Release; got != (ReleaseConfig{Enabled: true, IntervalDays: 1, Time: "18:30", VPrefix: true}) {
		t.Fatalf("timed release = %+v", got)
	}
	if got := cfg.Repos[1].Release; got.Time != "07:05" {
		t.Fatalf("single-digit time was not normalized: %+v", got)
	}
	for _, bad := range []string{"9", "24:00", "09:60", "9:5", "noon", "09:00:00"} {
		body := `{"repos":{"me/app":{"release":{"time":"` + bad + `"}}}}`
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Fatalf("release.time %q must be rejected", bad)
		}
	}

	// release.vPrefix is optional: absent keeps the historical v1.2.3 form,
	// false switches this repo to bare 1.2.4 tags.
	bare := `{"repos":{"me/app":{"release":{"enabled":true,"vPrefix":false}},"me/plain":{}}}`
	if err := os.WriteFile(path, []byte(bare), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].Release.VPrefix {
		t.Fatalf("vPrefix:false was not kept: %+v", cfg.Repos[0].Release)
	}
	if !cfg.Repos[1].Release.VPrefix {
		t.Fatalf("an absent vPrefix must default to true: %+v", cfg.Repos[1].Release)
	}

	// bugBump/featureBump were removed when the bump became conventional; an
	// older config must keep loading instead of failing on the unknown keys.
	legacy := `{"repos":{"me/app":{"release":{"enabled":true,"bugBump":"major","featureBump":"patch"}}}}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatalf("legacy bump keys must be ignored: %v", err)
	}
	if got := cfg.Repos[0].Release; got != (ReleaseConfig{Enabled: true, IntervalDays: 1, Time: "09:00", VPrefix: true}) {
		t.Fatalf("legacy release = %+v", got)
	}
}

func TestLoadConfigRepoObjectArray(t *testing.T) {
	// repos may be an array of objects (one entry per override), not only an
	// array of names or a keyed object. A failed []string decode used to leave a
	// partially filled slice and append an empty repo, so this pins the shape.
	body := `{"repos":[{"repo":"me/app","codingAgent":"claude","release":{"enabled":true,"intervalDays":2}},{"repo":"me/plain"}]}`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 2 {
		t.Fatalf("repos = %+v", cfg.Repos)
	}
	if cfg.Repos[0].FullName != "me/app" || cfg.Repos[0].CodingAgent != "claude" {
		t.Fatalf("first repo = %+v", cfg.Repos[0])
	}
	want := ReleaseConfig{Enabled: true, IntervalDays: 2, Time: "09:00", VPrefix: true}
	if cfg.Repos[0].Release != want {
		t.Fatalf("release = %+v, want %+v", cfg.Repos[0].Release, want)
	}
	if cfg.Repos[1].FullName != "me/plain" || cfg.Repos[1].Release.Enabled {
		t.Fatalf("second repo = %+v", cfg.Repos[1])
	}
}

func TestIssueByPRAndFeedback(t *testing.T) {
	old := stateDirOverride
	stateDirOverride = t.TempDir()
	t.Cleanup(func() { stateDirOverride = old })

	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.UpdateIssue("o/r", 9, func(state *IssueState) {
		state.Phase = "pr_open"
		state.PRNumber = 42
	})
	if number, st, ok := store.IssueByPR("o/r", 42); !ok || number != 9 || st.Phase != "pr_open" {
		t.Fatalf("IssueByPR = %d %+v %v", number, st, ok)
	}
	if _, _, ok := store.IssueByPR("o/r", 43); ok {
		t.Fatal("unknown PR should not match")
	}
	if store.IsFeedbackProcessed("o/r", 9, 77) {
		t.Fatal("feedback should start unprocessed")
	}
	store.MarkFeedbackProcessed("o/r", 9, 77)
	if !store.IsFeedbackProcessed("o/r", 9, 77) {
		t.Fatal("feedback should be marked processed")
	}
}

func TestRouterPoolsArePerRepo(t *testing.T) {
	cfg := &Config{PlanParallel: 1, ImplementParallel: 1}
	contexts := map[string]*AppContext{"a/a": {}, "b/b": {}}
	router := NewRouter(cfg, contexts, "bot", nil, NewSilentLogger())

	block := make(chan struct{})
	started := make(chan struct{})
	second := make(chan struct{})
	t.Cleanup(func() { close(block) })

	router.enqueue("a/a", "a/a#1", stageWork, func(ctx context.Context) {
		close(started)
		<-block
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first repo job did not start")
	}

	router.enqueue("b/b", "b/b#1", stageWork, func(ctx context.Context) { close(second) })
	select {
	case <-second:
	case <-time.After(2 * time.Second):
		t.Fatal("repo b was blocked by repo a")
	}
}

func TestApprovalWithNotes(t *testing.T) {
	cases := []struct {
		body  string
		ok    bool
		notes string
	}{
		{"@bot ok 不过你需要用Android 虚拟机测试一下。", true, "不过你需要用Android 虚拟机测试一下。"},
		{"@bot ok", true, ""},
		{"@bot okay!", true, ""},
		{"@bot lgtm", true, ""},
		{"@bot go 补个单测", true, "补个单测"},
		{"@bot continue 继续改", true, "继续改"},
		{"@bot approve", true, ""},
		{"@bot goodex", false, ""},
		{"@bot 可以。另外补个单测", false, ""},
		{"@bot 这个方案有问题", false, ""},
		{"@bot ok, but keep it small", true, "but keep it small"},
		{"@bot OK 不过...", true, "不过..."},
		{"lgtm 但没有提到我", false, ""},
		// A quote-reply: the approval word must be in the author's own
		// words, not in the quoted text.
		{"> ### 🤖 流程出错\n> 回复 `@bot continue` 重试。\n\n@bot ok 顺便把超时修了", true, "顺便把超时修了"},
		{"> @bot ok 补个单测", false, ""},
	}
	for _, c := range cases {
		ok, notes := approvalWithNotes(c.body, "bot")
		if ok != c.ok || notes != c.notes {
			t.Fatalf("approvalWithNotes(%q) = %v, %q; want %v, %q", c.body, ok, notes, c.ok, c.notes)
		}
	}
}

func TestHasLabel(t *testing.T) {
	issue := Issue{Labels: []Label{{Name: "Bug"}, {Name: "ui"}}}
	if !hasLabel(issue, "bug") {
		t.Fatal("bug label should match case-insensitively")
	}
	if hasLabel(issue, "feature") {
		t.Fatal("unexpected label match")
	}
}

func TestBugInstructions(t *testing.T) {
	if got := bugInstructions(Issue{}); got != "" {
		t.Fatalf("non-bug issue should have no instructions, got %q", got)
	}
	text := bugInstructions(Issue{Labels: []Label{{Name: "bug"}}})
	for _, want := range []string{"Reproduce", "abort", "regression test"} {
		if !strings.Contains(text, want) {
			t.Fatalf("bug instructions missing %q", want)
		}
	}
}

func TestLoadManifestAbort(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(`{"abort":true,"summary":"not reproducible"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := loadManifest(dir)
	if !manifest.Abort || manifest.Summary != "not reproducible" {
		t.Fatalf("manifest = %+v", manifest)
	}
}
