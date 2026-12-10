package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSelfReviewNeedsFix(t *testing.T) {
	finding := []reviewFinding{{Path: "a.go", Line: 7, Body: "blocks forever"}}
	cases := []struct {
		name   string
		review reviewResult
		want   bool
	}{
		{"approve clean", reviewResult{Verdict: "approve"}, false},
		{"comment clean", reviewResult{Verdict: "comment"}, false},
		{"empty verdict", reviewResult{}, false},
		{"approve with findings", reviewResult{Verdict: "approve", Findings: finding}, true},
		{"comment with findings", reviewResult{Verdict: "comment", Findings: finding}, true},
		{"request changes without findings", reviewResult{Verdict: "request_changes"}, true},
		{"request changes variant", reviewResult{Verdict: "changes_requested"}, true},
	}
	for _, tc := range cases {
		if got := selfReviewNeedsFix(tc.review); got != tc.want {
			t.Errorf("%s: needsFix = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestRunSelfReviewApprovesWithoutRepair(t *testing.T) {
	reviews, repairs := 0, 0
	out := runSelfReview(context.Background(), selfReviewSteps{
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			return reviewResult{Verdict: "approve", Summary: "looks right"}, true
		},
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			repairs++
			return nil, true, nil
		},
	})
	if reviews != 1 || repairs != 0 {
		t.Fatalf("reviews = %d, repairs = %d; want 1 and 0", reviews, repairs)
	}
	if !out.Attempted || out.Missing || out.Applied || !out.ChecksOK || !out.FinalOK {
		t.Fatalf("outcome = %+v", out)
	}
	if out.Final.Verdict != "approve" || out.Final.Summary != "looks right" {
		t.Fatalf("final = %+v", out.Final)
	}
}

func TestRunSelfReviewRepairsOnceWhenTheRecheckApproves(t *testing.T) {
	var reviews, repairs int
	var instructions string
	out := runSelfReview(context.Background(), selfReviewSteps{
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			if reviews == 1 {
				return reviewResult{
					Verdict:  "request_changes",
					Summary:  "the retry loop never stops",
					Findings: []reviewFinding{{Path: "a.go", Line: 7, Body: "blocks forever"}},
				}, true
			}
			return reviewResult{Verdict: "approve", Summary: "fixed"}, true
		},
		repair: func(_ context.Context, got string) ([]CheckResult, bool, error) {
			repairs++
			instructions = got
			return []CheckResult{{Name: "go test", OK: true}}, true, nil
		},
	})
	if reviews != 2 || repairs != 1 {
		t.Fatalf("reviews = %d, repairs = %d; want 2 and 1", reviews, repairs)
	}
	for _, want := range []string{"a.go:7", "blocks forever", "the retry loop never stops"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("repair instructions missing %q:\n%s", want, instructions)
		}
	}
	if !out.Applied || out.Rounds != 1 || !out.FinalOK || !out.ChecksOK {
		t.Fatalf("outcome = %+v", out)
	}
	if selfReviewNeedsFix(out.Final) {
		t.Fatalf("final review still needs a fix: %+v", out.Final)
	}
	if len(out.Checks) != 1 || !out.Checks[0].OK {
		t.Fatalf("checks = %+v", out.Checks)
	}
}

func TestRunSelfReviewStopsRepairingWhenTheRecheckApproves(t *testing.T) {
	reviews, repairs := 0, 0
	out := runSelfReview(context.Background(), selfReviewSteps{
		// A budget larger than one round proves the loop stops because the
		// re-check approved, not because the cap was reached.
		maxRounds: 3,
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			if reviews <= 1 {
				return reviewResult{Verdict: "request_changes", Findings: []reviewFinding{{Path: "a.go", Line: 1, Body: "bug"}}}, true
			}
			return reviewResult{Verdict: "approve"}, true
		},
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			repairs++
			return nil, true, nil
		},
	})
	if reviews != 2 || repairs != 1 {
		t.Fatalf("reviews = %d, repairs = %d; want 2 and 1: the approved re-check stops a 3-round budget early", reviews, repairs)
	}
	if !out.Applied || out.Rounds != 1 || selfReviewNeedsFix(out.Final) {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestRunSelfReviewCapsRepairRounds(t *testing.T) {
	reviews, repairs := 0, 0
	finding := reviewResult{
		Verdict:  "comment",
		Findings: []reviewFinding{{Path: "b.go", Line: 3, Body: "still wrong"}},
	}
	out := runSelfReview(context.Background(), selfReviewSteps{
		maxRounds: 3,
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			return finding, true
		},
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			repairs++
			return nil, true, nil
		},
	})
	if reviews != 4 || repairs != 3 {
		t.Fatalf("reviews = %d, repairs = %d; want 4 and 3 (the configured rounds cap the loop)", reviews, repairs)
	}
	if !out.Applied || out.Rounds != 3 || !out.FinalOK || !selfReviewNeedsFix(out.Final) {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestRunSelfReviewMissingResultStillContinues(t *testing.T) {
	repairs := 0
	out := runSelfReview(context.Background(), selfReviewSteps{
		review: func(context.Context) (reviewResult, bool) { return reviewResult{}, false },
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			repairs++
			return nil, true, nil
		},
	})
	if repairs != 0 {
		t.Fatalf("repairs = %d, want 0 when the review produced nothing", repairs)
	}
	if !out.Attempted || !out.Missing || out.Applied || !out.ChecksOK {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestRunSelfReviewStopsWhenChecksFailAfterRepair(t *testing.T) {
	reviews := 0
	out := runSelfReview(context.Background(), selfReviewSteps{
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			return reviewResult{Verdict: "request_changes", Findings: []reviewFinding{{Path: "a.go", Line: 1, Body: "bug"}}}, true
		},
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			return []CheckResult{{Name: "go test", OK: false}}, false, nil
		},
	})
	if reviews != 1 {
		t.Fatalf("reviews = %d, want 1: the stage blocks on the failed checks", reviews)
	}
	if !out.Applied || out.Rounds != 1 || out.ChecksOK || !out.FinalOK {
		t.Fatalf("outcome = %+v", out)
	}
	if len(out.Checks) != 1 || out.Checks[0].OK {
		t.Fatalf("checks = %+v", out.Checks)
	}
}

func TestRunSelfReviewRepairErrorIsReported(t *testing.T) {
	reviews := 0
	out := runSelfReview(context.Background(), selfReviewSteps{
		review: func(context.Context) (reviewResult, bool) {
			reviews++
			return reviewResult{Verdict: "request_changes"}, true
		},
		repair: func(context.Context, string) ([]CheckResult, bool, error) {
			return nil, false, context.Canceled
		},
	})
	if reviews != 1 || !out.Applied || out.Rounds != 1 || out.Err == nil {
		t.Fatalf("reviews = %d, outcome = %+v", reviews, out)
	}
}

func TestSelfReviewAnswered(t *testing.T) {
	if selfReviewAnswered(reviewResult{}) {
		t.Fatal("an empty review counts as an answer")
	}
	for _, review := range []reviewResult{
		{Verdict: "approve"},
		{Summary: "no findings"},
		{Findings: []reviewFinding{{Path: "a.go", Body: "x"}}},
		{Security: &securityScan{Risk: "none"}},
	} {
		if !selfReviewAnswered(review) {
			t.Errorf("review %+v not counted as an answer", review)
		}
	}
}

func TestReadReviewResultReportsMissingFile(t *testing.T) {
	if _, ok := readReviewResult(t.TempDir(), "fallback"); ok {
		t.Fatal("missing review.json reported as parsed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"verdict":"approve"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if result, ok := readReviewResult(dir, "fallback"); !ok || result.Verdict != "approve" {
		t.Fatalf("result = %+v, ok = %t", result, ok)
	}
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReviewResult(dir, "fallback"); ok {
		t.Fatal("unparsable review.json reported as parsed")
	}
}

func TestSelfReviewMarkdown(t *testing.T) {
	zh := &AppContext{Repo: RepoConfig{Language: "zh"}}
	en := &AppContext{Repo: RepoConfig{Language: "en"}}

	if got := selfReviewMarkdown(zh, 5, selfReviewOutcome{}); got != "" {
		t.Fatalf("disabled self-review rendered %q", got)
	}

	clean := selfReviewMarkdown(zh, 5, selfReviewOutcome{
		Attempted: true,
		FinalOK:   true,
		ChecksOK:  true,
		Final:     reviewResult{Verdict: "approve", Summary: "改动符合计划。"},
	})
	for _, want := range []string{"## 自检", "没有发现问题", "改动符合计划。"} {
		if !strings.Contains(clean, want) {
			t.Errorf("clean section missing %q:\n%s", want, clean)
		}
	}

	fixed := selfReviewMarkdown(zh, 5, selfReviewOutcome{
		Attempted: true,
		Applied:   true,
		Rounds:    1,
		FinalOK:   true,
		ChecksOK:  true,
		Final:     reviewResult{Verdict: "approve", Summary: "已补上超时。"},
	})
	if !strings.Contains(fixed, "已自动修复 1 轮") || !strings.Contains(fixed, "已补上超时。") {
		t.Errorf("fixed section = %q", fixed)
	}

	remaining := selfReviewMarkdown(zh, 5, selfReviewOutcome{
		Attempted: true,
		Applied:   true,
		Rounds:    1,
		FinalOK:   true,
		ChecksOK:  true,
		Final: reviewResult{
			Verdict:  "request_changes",
			Summary:  "仍有一处竞态。",
			Findings: []reviewFinding{{Path: "a.go", Line: 7, Body: "line one\nline two"}},
		},
	})
	for _, want := range []string{"自动修复 1 轮后仍有未解决的意见", "`a.go:7`", "line one line two", "仍有一处竞态。"} {
		if !strings.Contains(remaining, want) {
			t.Errorf("remaining section missing %q:\n%s", want, remaining)
		}
	}

	missing := selfReviewMarkdown(zh, 5, selfReviewOutcome{Attempted: true, Missing: true, ChecksOK: true})
	if !strings.Contains(missing, "review.json") || !strings.Contains(missing, "重点确认") {
		t.Errorf("missing section = %q", missing)
	}

	risky := selfReviewMarkdown(zh, 5, selfReviewOutcome{
		Attempted: true,
		Missing:   true,
		ChecksOK:  true,
	})
	if strings.Contains(risky, "安全判断") {
		t.Errorf("missing section invented a security verdict: %q", risky)
	}
	risky = selfReviewMarkdown(zh, 5, selfReviewOutcome{
		Attempted: true,
		FinalOK:   true,
		ChecksOK:  true,
		Final: reviewResult{
			Verdict:  "approve",
			Security: &securityScan{Risk: "malicious", Reasons: []string{"reads ~/.issuekiller"}},
		},
	})
	if !strings.Contains(risky, "安全判断") || !strings.Contains(risky, "恶意") {
		t.Errorf("security warning missing:\n%s", risky)
	}

	english := selfReviewMarkdown(en, 5, selfReviewOutcome{
		Attempted: true,
		FinalOK:   true,
		ChecksOK:  true,
		Final:     reviewResult{Verdict: "approve"},
	})
	if !strings.Contains(english, "## Self-review") || !strings.Contains(english, "found nothing") {
		t.Errorf("english section = %q", english)
	}

	// A single round must not render as "1 automatic repair rounds": the
	// count is phrased so it stays grammatical for one and for many.
	englishFixed := selfReviewMarkdown(en, 5, selfReviewOutcome{
		Attempted: true,
		Applied:   true,
		Rounds:    1,
		FinalOK:   true,
		ChecksOK:  true,
		Final:     reviewResult{Verdict: "approve"},
	})
	if !strings.Contains(englishFixed, "(rounds used: 1)") {
		t.Errorf("english fixed section = %q", englishFixed)
	}
	englishRemaining := selfReviewMarkdown(en, 5, selfReviewOutcome{
		Attempted: true,
		Applied:   true,
		Rounds:    3,
		FinalOK:   true,
		ChecksOK:  true,
		Final: reviewResult{
			Verdict:  "request_changes",
			Findings: []reviewFinding{{Path: "a.go", Line: 7, Body: "still racy"}},
		},
	})
	if !strings.Contains(englishRemaining, "(rounds used: 3)") || !strings.Contains(englishRemaining, "still open") {
		t.Errorf("english remaining section = %q", englishRemaining)
	}
}

// stageRunner drives doImplement without a coding-agent CLI: the implement
// prompt writes a file, the self-review prompt writes review.json and the
// repair prompt edits the file. Prompt markers are the first lines of the
// embedded prompts.
type stageRunner struct {
	reviewJSON []string
	reviews    int
	repairs    int
	errs       []string
	cleaned    []string
}

func (r *stageRunner) ID() string { return "fake" }

func (r *stageRunner) CleanSession(_ context.Context, sessionID string) error {
	r.cleaned = append(r.cleaned, sessionID)
	return nil
}

func (r *stageRunner) Run(_ context.Context, opts RunnerOptions) (RunnerResult, error) {
	switch {
	case strings.Contains(opts.Prompt, "You are the implementation stage"):
		if err := os.WriteFile(filepath.Join(opts.Cwd, "fix.txt"), []byte("initial\n"), 0o644); err != nil {
			r.errs = append(r.errs, err.Error())
		}
		return RunnerResult{SessionID: "impl-session"}, nil
	case strings.Contains(opts.Prompt, "about to be opened as a pull request"):
		if opts.SessionID != "" {
			r.errs = append(r.errs, "self-review reused session "+opts.SessionID)
		}
		i := r.reviews
		r.reviews++
		if i >= len(r.reviewJSON) {
			i = len(r.reviewJSON) - 1
		}
		if err := os.WriteFile(filepath.Join(opts.RunDir, "review.json"), []byte(r.reviewJSON[i]), 0o644); err != nil {
			r.errs = append(r.errs, err.Error())
		}
		return RunnerResult{Text: "self-review done", SessionID: fmt.Sprintf("self-review-%d", i+1)}, nil
	case strings.Contains(opts.Prompt, "A maintainer asked you to update an existing pull request"):
		r.repairs++
		if opts.SessionID != "impl-session" {
			r.errs = append(r.errs, "repair did not reuse the implement session: "+opts.SessionID)
		}
		if err := os.WriteFile(filepath.Join(opts.Cwd, "fix.txt"), []byte("initial\nfixed\n"), 0o644); err != nil {
			r.errs = append(r.errs, err.Error())
		}
		return RunnerResult{}, nil
	}
	r.errs = append(r.errs, "unexpected prompt: "+firstLine(opts.Prompt))
	return RunnerResult{}, nil
}

func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return text[:i]
	}
	return text
}

func TestDoImplementSelfReview(t *testing.T) {
	cases := []struct {
		name       string
		autoReview bool
		reviewJSON []string
		wantReview int
		wantRepair int
		wantBody   []string
		wantAbsent []string
	}{
		{
			name:       "clean review opens the PR without a repair",
			autoReview: true,
			reviewJSON: []string{`{"verdict":"approve","summary":"改动符合计划。"}`},
			wantReview: 1,
			wantBody:   []string{"## 自检", "没有发现问题", "改动符合计划。"},
		},
		{
			name:       "findings are repaired and the re-check approves",
			autoReview: true,
			reviewJSON: []string{
				`{"verdict":"request_changes","summary":"缺少超时。","comments":[{"path":"fix.txt","line":1,"body":"没有超时"}]}`,
				`{"verdict":"approve","summary":"已补上超时。"}`,
			},
			wantReview: 2,
			wantRepair: 1,
			wantBody:   []string{"## 自检", "已自动修复 1 轮", "已补上超时。"},
		},
		{
			name:       "persistent findings stop after one repair round",
			autoReview: true,
			reviewJSON: []string{
				`{"verdict":"request_changes","summary":"一直没修好。","comments":[{"path":"fix.txt","line":1,"body":"没有超时"}]}`,
			},
			wantReview: 2,
			wantRepair: 1,
			wantBody:   []string{"## 自检", "自动修复 1 轮后仍有未解决的意见", "一直没修好。", "`fix.txt:1`", "没有超时"},
		},
		{
			name:       "a missing review.json still opens the PR",
			autoReview: true,
			reviewJSON: []string{`not json`},
			wantReview: 1,
			wantBody:   []string{"## 自检", "review.json", "重点确认"},
		},
		{
			name:       "autoReview off skips the self-check",
			autoReview: false,
			wantReview: 0,
			wantAbsent: []string{"## 自检"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldDir := stateDirOverride
			stateDirOverride = t.TempDir()
			t.Cleanup(func() { stateDirOverride = oldDir })

			local := triageTestRepo(t)
			body := ""
			var comments []string
			gh, _ := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
					_ = json.NewEncoder(w).Encode([]Comment{})
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/5/labels"):
					_, _ = w.Write([]byte("[]"))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
					payload, _ := io.ReadAll(r.Body)
					var pr map[string]string
					_ = json.Unmarshal(payload, &pr)
					body = pr["body"]
					_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "html_url": "https://github.com/o/r/pull/12"})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/5/comments"):
					payload, _ := io.ReadAll(r.Body)
					var comment map[string]string
					_ = json.Unmarshal(payload, &comment)
					comments = append(comments, comment["body"])
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 77})
				default:
					_, _ = w.Write([]byte("{}"))
				}
			})
			store := newTestStore(t)
			app := &AppContext{
				Cfg: &Config{PlanTimeout: time.Minute, ImplementTimeout: time.Minute},
				Repo: RepoConfig{
					FullName: "o/r", Name: "r", Owner: "o", CodingAgent: "opencode",
					Language: "zh", AutoReview: tc.autoReview,
				},
				Local: local,
				GH:    gh,
				Store: store,
				Log:   NewSilentLogger(),
				// The daemon sets the committer from the authenticated user; a CI
				// runner has no global git identity, so the test must set one too.
				Identity:   User{Login: "bot", ID: 1},
				AgentLogin: "bot",
			}
			runner := &stageRunner{reviewJSON: tc.reviewJSON}
			oldRunner := runnerFor
			runnerFor = func(string) (CodingRunner, error) { return runner, nil }
			t.Cleanup(func() { runnerFor = oldRunner })

			issue := Issue{Number: 5, Title: "add a flag", Body: "add --json"}
			doImplement(context.Background(), app, Trigger{Type: "issue", IssueNumber: 5, Key: "work"}, issue, IssueState{Plan: "add the flag"})

			if len(runner.errs) > 0 {
				t.Fatalf("runner saw unexpected calls: %v", runner.errs)
			}
			if runner.reviews != tc.wantReview || runner.repairs != tc.wantRepair {
				t.Fatalf("reviews = %d, repairs = %d; want %d and %d", runner.reviews, runner.repairs, tc.wantReview, tc.wantRepair)
			}
			// Every read-only self-review is one-off; the implement session that
			// revise/CI repair continue must survive.
			if len(runner.cleaned) != tc.wantReview {
				t.Fatalf("cleaned = %v, want %d self-review sessions", runner.cleaned, tc.wantReview)
			}
			for _, id := range runner.cleaned {
				if id == "impl-session" {
					t.Fatalf("the implement session was cleaned: %v", runner.cleaned)
				}
			}
			if state := store.Issue("o/r", 5); state.Phase != "pr_open" || state.PRNumber != 12 {
				t.Fatalf("state = %+v, want the PR opened", state)
			}

			// Every repair round leaves one short note on the issue so the
			// owner sees the self-check working before the PR exists.
			var roundNotes []string
			for _, comment := range comments {
				if strings.Contains(comment, "正在自动修复（第") {
					roundNotes = append(roundNotes, comment)
				}
			}
			if len(roundNotes) != tc.wantRepair {
				t.Fatalf("round comments = %d, want %d: %v", len(roundNotes), tc.wantRepair, comments)
			}
			for i, note := range roundNotes {
				want := fmt.Sprintf("第 %d/%d 轮", i+1, app.Cfg.selfReviewRounds())
				if !strings.Contains(note, want) {
					t.Errorf("round comment %d missing %q:\n%s", i+1, want, note)
				}
			}
			if state := store.Issue("o/r", 5); state.StatusCommentID != 0 {
				t.Errorf("progress comment stored as a status comment (id %d)", state.StatusCommentID)
			}
			for _, want := range tc.wantBody {
				if !strings.Contains(body, want) {
					t.Errorf("PR body missing %q:\n%s", want, body)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(body, absent) {
					t.Errorf("PR body contains %q with autoReview off:\n%s", absent, body)
				}
			}
			if tc.wantRepair > 0 {
				worktree := store.Issue("o/r", 5).Worktree
				log := gitOutput(context.Background(), worktree, local.gitEnv(), time.Minute, "log", "--oneline")
				if !strings.Contains(log, "fix: address self-review findings for #5") {
					t.Fatalf("repair commit missing from %q", log)
				}
			}
		})
	}
}

func TestSelfReviewInstructionsCapFindings(t *testing.T) {
	findings := make([]reviewFinding, 0, 12)
	for i := 1; i <= 12; i++ {
		findings = append(findings, reviewFinding{Path: "a.go", Line: i, Body: "problem"})
	}
	got := selfReviewInstructions(reviewResult{Verdict: "request_changes", Findings: findings})
	if count := strings.Count(got, "- a.go:"); count != 10 {
		t.Fatalf("instructions listed %d findings, want 10", count)
	}
	if strings.Contains(got, "a.go:11") {
		t.Fatal("instructions exceeded the cap")
	}
}
