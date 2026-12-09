package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOpencodeArgs(t *testing.T) {
	args := opencodeArgs(RunnerOptions{
		Prompt:    "do the thing",
		Model:     "magpie/group/deepseek",
		SessionID: "ses_123",
	})
	for _, want := range []string{"run", "--session", "ses_123", "--model", "magpie/group/deepseek", "--format", "json", "--auto", "do the thing"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if slices.Contains(args, "--agent") {
		t.Fatalf("agent mode must not be passed: %v", args)
	}
}

func TestClaudeArgs(t *testing.T) {
	opts := RunnerOptions{
		Prompt: "plan it",
		Model:  "sonnet",
		RunDir: "/tmp/run",
	}
	args := claudeArgs(opts, "11111111-1111-4111-8111-111111111111")
	for _, want := range []string{"-p", "plan it", "--output-format", "json", "--permission-mode", "bypassPermissions", "--model", "sonnet", "--add-dir", "/tmp/run", "--session-id", "11111111-1111-4111-8111-111111111111"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if slices.Contains(args, "--resume") {
		t.Fatalf("fresh run must not resume: %v", args)
	}

	resumed := claudeArgs(RunnerOptions{Prompt: "fix it", SessionID: "22222222-2222-4222-8222-222222222222"}, "")
	if !slices.Contains(resumed, "--resume") || !slices.Contains(resumed, "22222222-2222-4222-8222-222222222222") {
		t.Fatalf("resume args missing: %v", resumed)
	}
	if slices.Contains(resumed, "--session-id") {
		t.Fatalf("resume must not set a new session id: %v", resumed)
	}
}

func TestCodexArgs(t *testing.T) {
	args := codexArgs(RunnerOptions{
		Cwd:    "/tmp/worktree",
		Prompt: "implement it",
		Model:  "gpt-5.1-codex",
		RunDir: "/tmp/run",
	}, "/tmp/run/last.txt")
	for _, want := range []string{"exec", "implement it", "--cd", "/tmp/worktree", "--full-auto", "--json", "--model", "gpt-5.1-codex", "--add-dir", "/tmp/run", "--output-last-message", "/tmp/run/last.txt"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if slices.Contains(args, "--agent") || slices.Contains(args, "--profile") {
		t.Fatalf("agent/profile must not be passed: %v", args)
	}
}

func TestPiArgs(t *testing.T) {
	fresh := piArgs(RunnerOptions{
		Prompt: "do the thing",
		Model:  "howtofix/deepseek-v4.1-flash-1017",
	}, "11111111-1111-4111-8111-111111111111")
	for _, want := range []string{"-p", "--mode", "json", "--model", "howtofix/deepseek-v4.1-flash-1017", "--session-id", "11111111-1111-4111-8111-111111111111", "do the thing"} {
		if !slices.Contains(fresh, want) {
			t.Fatalf("missing %q in %v", want, fresh)
		}
	}
	if slices.Contains(fresh, "--resume") {
		t.Fatalf("pi must not use --resume: %v", fresh)
	}
	if fresh[len(fresh)-1] != "do the thing" {
		t.Fatalf("prompt must be the last argv entry: %v", fresh)
	}

	// Resume reuses the same --session-id flag with the stored id.
	resumed := piArgs(RunnerOptions{Prompt: "fix it", SessionID: "22222222-2222-4222-8222-222222222222"}, "22222222-2222-4222-8222-222222222222")
	if !slices.Contains(resumed, "--session-id") || !slices.Contains(resumed, "22222222-2222-4222-8222-222222222222") {
		t.Fatalf("resume args missing: %v", resumed)
	}
	if slices.Contains(resumed, "--resume") {
		t.Fatalf("resume must not use --resume: %v", resumed)
	}
}

func TestOmpArgs(t *testing.T) {
	fresh := ompArgs(RunnerOptions{
		Prompt: "do the thing",
		Model:  "howtofix/deepseek-v4.1-flash-1017",
	})
	for _, want := range []string{"-p", "--mode", "json", "--model", "howtofix/deepseek-v4.1-flash-1017", "do the thing"} {
		if !slices.Contains(fresh, want) {
			t.Fatalf("missing %q in %v", want, fresh)
		}
	}
	if slices.Contains(fresh, "--resume") || slices.Contains(fresh, "--session-id") {
		t.Fatalf("fresh run must not resume: %v", fresh)
	}
	if fresh[len(fresh)-1] != "do the thing" {
		t.Fatalf("prompt must be the last argv entry: %v", fresh)
	}

	resumed := ompArgs(RunnerOptions{Prompt: "fix it", SessionID: "22222222-2222-4222-8222-222222222222"})
	if !slices.Contains(resumed, "--resume") || !slices.Contains(resumed, "22222222-2222-4222-8222-222222222222") {
		t.Fatalf("resume args missing: %v", resumed)
	}
	if slices.Contains(resumed, "--session-id") {
		t.Fatalf("omp has no --session-id flag: %v", resumed)
	}
}

// Recorded --mode json excerpts (pi 1.5.2 / omp 18.20.3, trimmed to the
// fields the parser reads).
const (
	piSessionLine   = `{"type":"session","version":3,"id":"01a1e38b-65c1-76a3-9905-b87991f8b2b9","timestamp":"2026-11-16T08:48:46.018Z","cwd":"/tmp/pi-probe"}`
	piUserLine      = `{"type":"message_end","message":{"role":"user","content":"Reply with exactly the word: pong"}}`
	piToolUseLine   = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_8192a3e46aed40d0a5be1d2f","name":"write","arguments":{"path":"/tmp/pi-live/hello.txt","content":"hi\n"}}],"stopReason":"toolUse"}}`
	piStopLine      = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Created hello.txt with \"hi\"."}],"stopReason":"stop"}}`
	piErrorLine     = `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"503: {\"message\":\"Server error\",\"type\":\"server_error\",\"code\":\"system_cpu_overloaded\"}"}}`
	piRetryFailLine = `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"Assistant returned empty stop after retry cap; try switching models or ` + "`/shake images`" + ` to remove archived frames"}`
	piEscapeLine    = "\x1b[?25h\x1b[?2004l\x1b[<u" // pi --resume prints terminal escapes, not JSON
)

func TestPiJSONAccumulator(t *testing.T) {
	acc := &piJSONAccumulator{}
	acc.feed(piSessionLine)
	acc.feed(piUserLine)
	acc.feed(piToolUseLine)
	if acc.sessionID != "01a1e38b-65c1-76a3-9905-b87991f8b2b9" {
		t.Fatalf("sessionID = %q", acc.sessionID)
	}
	if len(acc.texts) != 0 {
		t.Fatalf("user/toolUse messages must add no text: %v", acc.texts)
	}
	if acc.records != 3 {
		t.Fatalf("records = %d, want 3", acc.records)
	}

	// A transient error is superseded by a later good answer.
	acc.feed(piErrorLine)
	if acc.errText == "" {
		t.Fatal("error message must set errText")
	}
	acc.feed(piStopLine)
	if acc.errText != "" {
		t.Fatalf("good answer must clear errText, got %q", acc.errText)
	}
	if len(acc.texts) != 1 || acc.texts[0] != `Created hello.txt with "hi".` {
		t.Fatalf("texts = %v", acc.texts)
	}

	// A failed retry cap is the terminal error.
	acc.feed(piRetryFailLine)
	if acc.errText == "" {
		t.Fatal("failed retry cap must set errText")
	}
}

func TestPiJSONAccumulatorEmptyFailure(t *testing.T) {
	// omp returning empty content: stop with no text, then the retry cap.
	acc := &piJSONAccumulator{}
	acc.feed(piSessionLine)
	acc.feed(`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"stop"}}`)
	acc.feed(piRetryFailLine)
	if acc.text() != "" {
		t.Fatalf("text must be empty, got %q", acc.text())
	}
	if acc.errText == "" {
		t.Fatal("empty failure must set errText from finalError")
	}
}

func TestPiJSONAccumulatorSkipsNonJSON(t *testing.T) {
	acc := &piJSONAccumulator{}
	acc.feed(piEscapeLine)
	acc.feed(piSessionLine)
	if acc.sessionID != "01a1e38b-65c1-76a3-9905-b87991f8b2b9" {
		t.Fatalf("sessionID = %q after escape line", acc.sessionID)
	}
	if acc.records != 1 {
		t.Fatalf("records = %d, want 1: a non-JSON line must not count", acc.records)
	}
}

// pi sends a user message's content as a bare string. Decoding content must
// accept it without dropping the record, and the events after it must still
// land.
func TestPiJSONAccumulatorStringContent(t *testing.T) {
	acc := &piJSONAccumulator{}
	acc.feed(piSessionLine)
	acc.feed(piUserLine)
	acc.feed(`{"type":"message_end","message":{"role":"assistant","content":"pong","stopReason":"stop"}}`)
	if acc.text() != "pong" {
		t.Fatalf("text = %q, want pong", acc.text())
	}
	if acc.records != 3 {
		t.Fatalf("records = %d, want 3", acc.records)
	}
	if acc.errText != "" {
		t.Fatalf("errText = %q", acc.errText)
	}

	// An unknown content shape must not reject the record either: the error
	// fields next to it still have to be read.
	acc.feed(`{"type":"message_end","message":{"role":"assistant","content":{"unexpected":true},"stopReason":"error","errorMessage":"boom"}}`)
	if acc.errText != "boom" {
		t.Fatalf("errText = %q, want boom: a record with an unknown content shape must still decode", acc.errText)
	}
}

func TestPiStreamError(t *testing.T) {
	ok := &piJSONAccumulator{records: 2}
	if err := piStreamError("pi", ok, RunnerResult{Text: "done"}); err != nil {
		t.Fatalf("answered run must pass: %v", err)
	}
	// A terse agent that wrote files and said little is not a failed run.
	if err := piStreamError("pi", ok, RunnerResult{}); err != nil {
		t.Fatalf("terse but parsable run must pass: %v", err)
	}
	if err := piStreamError("omp", ok, RunnerResult{ErrText: "429 too many requests"}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("terminal error must fail the run, got %v", err)
	}

	// No parsable record at all: exit 0 is not success (omp --resume landing on
	// the session picker, or a truncated stream).
	err := piStreamError("omp", &piJSONAccumulator{}, RunnerResult{Code: 0, Stderr: "no session id"})
	if err == nil {
		t.Fatal("a stream with no JSON record must fail the run")
	}
	if !strings.Contains(err.Error(), "without a parsable JSON event") || !strings.Contains(err.Error(), "no session id") {
		t.Fatalf("unhelpful error: %v", err)
	}
}

func TestScanLinesDrainsOverlongRecord(t *testing.T) {
	long := strings.Repeat("a", 400)
	var lines []string
	var truncated []bool
	err := scanLines(strings.NewReader(long+"\n"+piSessionLine+"\ntail"), 256, func(line string, trunc bool) {
		lines = append(lines, line)
		truncated = append(truncated, trunc)
	})
	if err != nil {
		t.Fatalf("scanLines: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3: %v", len(lines), lines)
	}
	if lines[0] != long[:256] || !truncated[0] {
		t.Fatalf("first record = %q truncated=%v", lines[0], truncated[0])
	}
	if lines[1] != piSessionLine || truncated[1] {
		t.Fatalf("record after the long one = %q truncated=%v", lines[1], truncated[1])
	}
	if lines[2] != "tail" || truncated[2] {
		t.Fatalf("trailing record without a newline = %q truncated=%v", lines[2], truncated[2])
	}
}

func TestScanLinesReassemblesRecordsAcrossReads(t *testing.T) {
	record := strings.Repeat("b", 200*1024) // larger than scanLines' read buffer
	var lines []string
	err := scanLines(strings.NewReader(record+"\n"), 8<<20, func(line string, trunc bool) {
		if trunc {
			t.Errorf("record was truncated at %d bytes", len(line))
		}
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("scanLines: %v", err)
	}
	if len(lines) != 1 || lines[0] != record {
		t.Fatalf("records = %d, want one %d-byte record", len(lines), len(record))
	}
}

// A record over the 8MB cap must not stop the scan: the child keeps writing
// and the records after the oversized one still arrive.
func TestRunProcessDrainsOverlongRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	script := "head -c 10000000 /dev/zero | tr '\\0' 'a'; printf '\\n'; printf '%s\\n' '" + piSessionLine + "'"
	var lines []string
	proc, err := runProcess(context.Background(), "sh", []string{"-c", script}, RunnerOptions{Timeout: 60 * time.Second}, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("runProcess: %v", err)
	}
	if proc.Code != 0 {
		t.Fatalf("exit code = %d", proc.Code)
	}
	if len(lines) != 2 {
		t.Fatalf("records = %d, want 2 (the 10MB one and the JSON after it)", len(lines))
	}
	if lines[1] != piSessionLine {
		t.Fatalf("record after the oversized one = %q", lines[1])
	}
}

// A timeout must still kill the agent's children and return promptly: the
// drain grace that covers a lingering grandchild must not delay the stage.
func TestRunProcessTimeoutKillsTheTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	started := time.Now()
	proc, err := runProcess(context.Background(), "sh", []string{"-c", "sleep 30 & wait"}, RunnerOptions{Timeout: 300 * time.Millisecond}, nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	// Every runner copies this into RunnerResult.TimedOut, which is what lets
	// the review keep a finished review.json after the kill.
	if !proc.TimedOut {
		t.Fatal("processResult.TimedOut = false after a timeout kill")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("timeout took %s: the drain must not wait for a killed grandchild", elapsed)
	}
}

// A CLI that goes silent must be killed well before implementTimeoutMin: the
// stage should block with a stall message instead of sitting at agent:working.
func TestRunProcessStall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	t.Run("silent run is killed", func(t *testing.T) {
		started := time.Now()
		_, err := runProcess(context.Background(), "sh", []string{"-c", "sleep 30 & wait"}, RunnerOptions{
			Timeout:      60 * time.Second,
			StallTimeout: 300 * time.Millisecond,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "no output for") {
			t.Fatalf("err = %v, want a stall error", err)
		}
		if strings.Contains(err.Error(), "timed out") {
			t.Fatalf("stall was reported as the total timeout: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Fatalf("stall took %s: the drain must not wait for a killed grandchild", elapsed)
		}
	})
	t.Run("a stall budget at or above the timeout is clamped", func(t *testing.T) {
		// 15m stall == 15m timeout is how the plan and review stages used to
		// run, so a silent CLI was always reported as a timeout. The clamp
		// keeps the watchdog able to fire first without halving the budget.
		started := time.Now()
		_, err := runProcess(context.Background(), "sh", []string{"-c", "sleep 30 & wait"}, RunnerOptions{
			Timeout:      600 * time.Millisecond,
			StallTimeout: time.Hour,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "no output for") {
			t.Fatalf("err = %v, want a stall error", err)
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Fatalf("stall took %s: the clamp must apply to the watchdog", elapsed)
		}
	})
	t.Run("steady output is not a stall", func(t *testing.T) {
		script := "for i in 1 2 3 4 5 6 7 8 9 10; do echo tick; sleep 0.1; done"
		var lines []string
		proc, err := runProcess(context.Background(), "sh", []string{"-c", script}, RunnerOptions{
			Timeout:      30 * time.Second,
			StallTimeout: 300 * time.Millisecond,
		}, func(line string) {
			lines = append(lines, line)
		})
		if err != nil {
			t.Fatalf("runProcess: %v", err)
		}
		if proc.Code != 0 {
			t.Fatalf("exit code = %d", proc.Code)
		}
		if len(lines) != 10 {
			t.Fatalf("records = %d, want 10", len(lines))
		}
	})
}

// The clamp only has to resolve a tie between the two deadlines. A budget that
// already fires first is kept, so a plan's long silent build is not cut in half.
func TestEffectiveStallTimeout(t *testing.T) {
	cases := []struct {
		name                 string
		timeout, stall, want time.Duration
	}{
		{"plan default keeps almost the whole budget", 15 * time.Minute, 15 * time.Minute, 14 * time.Minute},
		{"short plan budget is not halved", 5 * time.Minute, 15 * time.Minute, 4 * time.Minute},
		{"implement stalls early", 60 * time.Minute, 15 * time.Minute, 15 * time.Minute},
		{"review scales with its own timeout", 30 * time.Minute, 30 * time.Minute, 29 * time.Minute},
		{"review below the timeout is left alone", 30 * time.Minute, 20 * time.Minute, 20 * time.Minute},
		{"scaled down for a test timeout", 600 * time.Millisecond, time.Hour, 300 * time.Millisecond},
		{"no stage timeout", 0, time.Hour, time.Hour},
	}
	for _, c := range cases {
		if got := effectiveStallTimeout(c.timeout, c.stall); got != c.want {
			t.Fatalf("%s: effectiveStallTimeout(%s, %s) = %s, want %s", c.name, c.timeout, c.stall, got, c.want)
		}
	}
}

// A CLI that dies with nothing on stderr must not produce "exited 1:" and a
// blank detail: the comment then says nothing about what went wrong.
func TestRunProcessExitWithoutStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	_, err := runProcess(context.Background(), "sh", []string{"-c", "exit 3"}, RunnerOptions{Timeout: 30 * time.Second}, nil)
	if err == nil {
		t.Fatal("expected an exit error")
	}
	if got, want := err.Error(), "coding agent exited 3 (no stderr)"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
}

// A stderr tail still wins when the CLI writes one; only the empty case changes.
func TestRunProcessExitKeepsStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	_, err := runProcess(context.Background(), "sh", []string{"-c", "echo boom >&2; exit 2"}, RunnerOptions{Timeout: 30 * time.Second}, nil)
	if err == nil {
		t.Fatal("expected an exit error")
	}
	if got, want := err.Error(), "coding agent exited 2: boom"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
}

// The stderr half of the same message lands in the public comment too, so it is
// flattened and capped: 20 lines of up to stderrRecordLimit would push the
// comment over GitHub's limit and blockIssue posts nothing.
func TestRunProcessStderrIsFlattenedAndCapped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	script := `i=1; while [ $i -le 25 ]; do echo "line $i" >&2; i=$((i+1)); done; exit 4`
	_, err := runProcess(context.Background(), "sh", []string{"-c", script}, RunnerOptions{Timeout: 30 * time.Second}, nil)
	if err == nil {
		t.Fatal("expected an exit error")
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("err = %q, want a single line", err)
	}
	if !strings.Contains(err.Error(), "line 25") {
		t.Fatalf("err = %q, want the tail of the stderr", err)
	}
	if strings.Contains(err.Error(), "line 5 ") {
		t.Fatalf("err = %q, want only the last 20 lines", err)
	}

	_, err = runProcess(context.Background(), "sh", []string{"-c", "head -c 5000 /dev/zero | tr '\\0' x >&2; exit 5"}, RunnerOptions{Timeout: 30 * time.Second}, nil)
	if err == nil {
		t.Fatal("expected an exit error")
	}
	if got := len([]rune(err.Error())); got > agentStderrLimit+100 {
		t.Fatalf("error is %d runes, want it capped near %d", got, agentStderrLimit)
	}
	if !strings.HasSuffix(err.Error(), "…") {
		t.Fatalf("err = %q, want a truncation marker", err)
	}
}

// A CLI killed by a signal (the OOM killer, `docker stop`) must not render as
// "exited -1": that reads like a runner bug and hides the kill.
func TestRunProcessKilledBySignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh and SIGKILL")
	}
	_, err := runProcess(context.Background(), "sh", []string{"-c", "kill -9 $$"}, RunnerOptions{Timeout: 30 * time.Second}, nil)
	if err == nil {
		t.Fatal("expected an exit error")
	}
	if got, want := err.Error(), "coding agent killed by signal 9 (no stderr)"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
	var exitErr *agentExitError
	if !errors.As(err, &exitErr) || exitErr.signal != 9 {
		t.Fatalf("err = %v, want an agentExitError carrying the signal", err)
	}
}

func TestWithAgentError(t *testing.T) {
	if err := withAgentError(nil, "boom"); err != nil {
		t.Fatalf("nil error must stay nil, got %v", err)
	}

	// opencode reports an unreachable provider as an event, never on stderr.
	// This is the message of a real failed implement run: without the detail
	// the comment read "coding agent exited 1:" and nothing else.
	exitErr := &agentExitError{code: 1}
	errText := "ECONNREFUSED: Unable to connect.\nIs the computer able to access the url?"
	err := withAgentError(exitErr, errText)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "ECONNREFUSED") || !strings.Contains(err.Error(), "no stderr") {
		t.Fatalf("err = %q, want the exit text and the agent detail", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("err = %q, want one line", err)
	}
	if !errors.Is(err, exitErr) {
		t.Fatalf("err = %q, want it to wrap the exit error", err)
	}

	// No stream error: the exit error is passed through untouched.
	if got := withAgentError(exitErr, "  \n "); got != exitErr {
		t.Fatalf("err = %v, want the plain exit error", got)
	}

	// A CLI that writes the same text to stderr and the event stream must not
	// repeat it.
	same := &agentExitError{code: 1, stderr: "rate limited"}
	if got := withAgentError(same, "rate limited"); got != same {
		t.Fatalf("err = %v, want no duplication", got)
	}

	// A timeout or a stall keeps its own message: a provider error the agent
	// reported before it went silent is not the reason the stage failed.
	if got := withAgentError(errors.New("coding agent timed out after 1h0m0s"), "ECONNREFUSED"); got.Error() != "coding agent timed out after 1h0m0s" {
		t.Fatalf("err = %v, want the timeout alone", got)
	}

	// A huge JSON body in an event is flattened and capped.
	err = withAgentError(exitErr, strings.Repeat("x", 900))
	if got := len([]rune(err.Error())); got > 600 {
		t.Fatalf("error is %d runes, want it capped", got)
	}

	// Redaction runs before the cut: a token at the 500-rune boundary must not
	// lose the tail its {20,} pattern needs and leak a prefix into the comment.
	token := "ghp_" + strings.Repeat("A", 30)
	err = withAgentError(exitErr, strings.Repeat("x", 495)+token)
	if strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "AAAA") {
		t.Fatalf("err = %q, want the token redacted before truncation", err)
	}
	if !strings.Contains(err.Error(), "[REDA") {
		t.Fatalf("err = %q, want the redaction marker at the cut", err)
	}

	// A kill is the cause of the stage failing, whatever the event stream said
	// before it: the detail is not glued on.
	killed := &agentExitError{code: -1, signal: 9}
	if got := withAgentError(killed, "ECONNREFUSED"); got != killed {
		t.Fatalf("err = %v, want the kill alone", got)
	}
}

// The end-to-end shape of the failure: opencode emits its error as a JSON event
// on stdout, exits 1 and leaves stderr empty.
func TestOpencodeRunnerReportsStreamError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	bin := t.TempDir()
	script := `#!/bin/sh
cat <<'EOF'
{"type":"step_start","timestamp":1,"sessionID":"ses_test","part":{"type":"step-start"}}
{"type":"retry","timestamp":2,"sessionID":"ses_test","attempt":2,"error":{"type":"provider.transport","message":"ECONNREFUSED: Unable to connect. Is the computer able to access the url?"}}
{"type":"error","timestamp":3,"sessionID":"ses_test","error":{"type":"provider.transport","message":"ECONNREFUSED: Unable to connect. Is the computer able to access the url?"}}
EOF
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := &opencodeRunner{}
	result, err := runner.Run(context.Background(), RunnerOptions{
		Cwd:     t.TempDir(),
		Prompt:  "do the thing",
		Timeout: 30 * time.Second,
	})
	if err == nil {
		t.Fatal("expected the run to fail")
	}
	for _, want := range []string{"exited 1", "ECONNREFUSED", "Is the computer able to access the url?"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want it to mention %q", err, want)
		}
	}
	if result.SessionID != "ses_test" {
		t.Fatalf("session = %q, want ses_test: the id from the failed run is kept", result.SessionID)
	}
}

func TestNewCodingRunner(t *testing.T) {
	for _, id := range []string{"opencode", "claude", "codex", "pi", "omp"} {
		runner, err := newCodingRunner(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if runner.ID() != id {
			t.Fatalf("runner id = %q, want %q", runner.ID(), id)
		}
	}
	if _, err := newCodingRunner("vim"); err == nil {
		t.Fatal("expected unsupported runner error")
	}
}

func TestOpencodeSessionDeleteArgs(t *testing.T) {
	got := opencodeSessionDeleteArgs("ses_123")
	want := []string{"session", "delete", "ses_123"}
	if !slices.Equal(got, want) {
		t.Fatalf("opencode session delete args = %v, want %v", got, want)
	}
}

func TestCodexSessionID(t *testing.T) {
	const id = "019e6498-d0dc-7811-96a0-b849a798ac58"
	if got := codexSessionID(`{"type":"thread.started","thread_id":"` + id + `"}`); got != id {
		t.Fatalf("thread id = %q, want %q", got, id)
	}
	for _, line := range []string{
		`{"type":"item.completed","thread_id":"` + id + `"}`,
		`not json`,
		`{"type":"thread.started"}`,
	} {
		if got := codexSessionID(line); got != "" {
			t.Fatalf("codexSessionID(%q) = %q, want empty", line, got)
		}
	}
}

func TestCleanSessionRemovesOnlyTheRecordedSession(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	for _, key := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR",
		"PI_CODING_AGENT_SESSION_DIR", "PI_CONFIG_DIR", "XDG_DATA_HOME",
	} {
		t.Setenv(key, "")
	}

	const (
		id    = "11111111-1111-4111-8111-111111111111"
		other = "22222222-2222-4222-8222-222222222222"
	)
	write := func(rel string) string {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("session\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	claudeFile := write(filepath.Join(".claude", "projects", "-repo-", id+".jsonl"))
	claudeSidecar := write(filepath.Join(".claude", "projects", "-repo-", id, "tool-results", "out.txt"))
	codexFile := write(filepath.Join(".codex", "sessions", "2026", "12", "09", "rollout-2026-12-09T00-00-00-"+id+".jsonl"))
	codexIndex := filepath.Join(home, ".codex", "session_index.jsonl")
	if err := os.MkdirAll(filepath.Dir(codexIndex), 0o755); err != nil {
		t.Fatalf("mkdir codex index: %v", err)
	}
	indexBody := `{"id":"` + id + `","thread_name":"ours"}` + "\n" + `{"id":"` + other + `","thread_name":"theirs"}` + "\n"
	if err := os.WriteFile(codexIndex, []byte(indexBody), 0o644); err != nil {
		t.Fatalf("write codex index: %v", err)
	}
	piFile := write(filepath.Join(".pi", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+id+".jsonl"))
	ompFile := write(filepath.Join(".omp", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+id+".jsonl"))
	keep := []string{
		write(filepath.Join(".claude", "projects", "-repo-", other+".jsonl")),
		write(filepath.Join(".codex", "sessions", "2026", "12", "09", "rollout-2026-12-09T00-00-00-"+other+".jsonl")),
		write(filepath.Join(".pi", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+other+".jsonl")),
		write(filepath.Join(".omp", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+other+".jsonl")),
	}

	for _, runner := range []CodingRunner{&claudeRunner{}, &codexRunner{}, &piRunner{}, &ompRunner{}} {
		if err := runner.(SessionCleaner).CleanSession(context.Background(), id); err != nil {
			t.Fatalf("%s cleanup: %v", runner.ID(), err)
		}
	}
	for _, path := range []string{claudeFile, codexFile, piFile, ompFile} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists after cleanup", path)
		}
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(claudeSidecar))); !os.IsNotExist(err) {
		t.Errorf("Claude Code sidecar directory still exists after cleanup")
	}
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("unrelated session %s was removed: %v", path, err)
		}
	}
	index, err := os.ReadFile(codexIndex)
	if err != nil {
		t.Fatalf("read codex index: %v", err)
	}
	if strings.Contains(string(index), id) {
		t.Errorf("codex session index still references %s:\n%s", id, index)
	}
	if !strings.Contains(string(index), other) {
		t.Errorf("codex session index lost an unrelated row:\n%s", index)
	}
}

func TestCleanSessionIgnoresMissingStores(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	for _, key := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR",
		"PI_CODING_AGENT_SESSION_DIR", "PI_CONFIG_DIR", "XDG_DATA_HOME",
	} {
		t.Setenv(key, "")
	}
	for _, runner := range []CodingRunner{&claudeRunner{}, &codexRunner{}, &piRunner{}, &ompRunner{}} {
		if err := runner.(SessionCleaner).CleanSession(context.Background(), "missing-session"); err != nil {
			t.Fatalf("%s cleanup of a missing store: %v", runner.ID(), err)
		}
	}
}

func TestPiSessionRootsHonorSettingsSessionDir(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	agentDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agent dir: %v", err)
	}
	custom := t.TempDir()
	settings := `{"sessionDir":` + strconv.Quote(custom) + `}`
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if roots := piSessionRoots(); !slices.Contains(roots, custom) {
		t.Fatalf("PI settings sessionDir missing from roots: %v", roots)
	}
}

func TestCleanSessionsRemovesMultipleIDs(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	for _, key := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR",
		"PI_CODING_AGENT_SESSION_DIR", "PI_CONFIG_DIR", "XDG_DATA_HOME",
	} {
		t.Setenv(key, "")
	}
	const (
		first  = "11111111-1111-4111-8111-111111111111"
		second = "22222222-2222-4222-8222-222222222222"
		other  = "33333333-3333-4333-8333-333333333333"
	)
	write := func(id string) string {
		path := filepath.Join(home, ".pi", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte("session\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		return path
	}
	firstPath, secondPath, otherPath := write(first), write(second), write(other)
	if err := (&piRunner{}).CleanSessions(context.Background(), []string{first, second}); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	for _, path := range []string{firstPath, secondPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists", path)
		}
	}
	if _, err := os.Stat(otherPath); err != nil {
		t.Errorf("unrelated session was removed: %v", err)
	}
}

func TestOmpSessionRootsHonorConfigDir(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")

	cases := []struct {
		configDir string
		want      string
	}{
		{t.TempDir(), ""},
		{"~/.omp-custom", filepath.Join(home, ".omp-custom", "agent", "sessions")},
		{".omp-relative", filepath.Join(home, ".omp-relative", "agent", "sessions")},
	}
	for i, tc := range cases {
		t.Setenv("PI_CONFIG_DIR", tc.configDir)
		want := tc.want
		if i == 0 {
			want = filepath.Join(tc.configDir, "agent", "sessions")
		}
		if roots := ompSessionRoots(); !slices.Contains(roots, want) {
			t.Fatalf("PI_CONFIG_DIR=%q roots = %v, want %s", tc.configDir, roots, want)
		}
	}
}

func TestFileSessionCleanupStopsOnCancelledContext(t *testing.T) {
	home := t.TempDir()
	oldHome := sessionHomeDir
	sessionHomeDir = func() string { return home }
	t.Cleanup(func() { sessionHomeDir = oldHome })
	for _, key := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR",
		"PI_CODING_AGENT_SESSION_DIR", "PI_CONFIG_DIR", "XDG_DATA_HOME",
	} {
		t.Setenv(key, "")
	}
	const id = "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(home, ".pi", "agent", "sessions", "--repo--", "2026-12-09T00-00-00-000Z_"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("session\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (&piRunner{}).CleanSession(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("session file was removed despite a cancelled context: %v", err)
	}
}
