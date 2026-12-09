package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	stdoutRecordLimit = 8 << 20 // a single stdout record, not the whole stream
	stderrRecordLimit = 2 << 20
	runnerDrainGrace  = 5 * time.Second

	// agentStderrLimit is how much of the flattened stderr tail goes into the
	// exit error. blockIssue pastes that error into the issue comment with no
	// length check, and a failed PostComment is only logged, so an unbounded
	// tail would block the issue with no comment at all.
	agentStderrLimit = 2000

	// runnerStallTimeout is how long a streaming agent CLI may stay silent
	// before it is treated as wedged. A tool call can hang forever (a browser
	// click that never resolves), and the stage timeout alone would keep the
	// issue at agent:working for the whole implementTimeoutMin. claude and
	// codex do not stream: they write their result once at exit, so a long
	// generation looks exactly like a hang and they stay exempt.
	runnerStallTimeout = 15 * time.Minute

	// runnerStallMargin keeps a clamped stall deadline far enough below the
	// stage timeout that the watchdog wins the race. It polls every quarter of
	// its budget, so the margin must cover at least one poll when the timeout
	// is too short for the full minute (tests).
	runnerStallMargin = time.Minute
)

// errRunnerStalled is the watchdog kill, as opposed to the stage timeout or a
// clean exit. A caller that wants to keep an artifact the agent wrote before
// the kill has to recognise both kinds.
var errRunnerStalled = errors.New("coding agent stalled")

// effectiveStallTimeout leaves a stall budget alone while it can still fire
// before the stage timeout. Only a budget at or above the timeout is clamped:
// halving every small budget cut plan and triage silence short, and the review
// needs room for one long build or test call.
func effectiveStallTimeout(timeout, stall time.Duration) time.Duration {
	if timeout <= 0 || stall < timeout {
		return stall
	}
	margin := runnerStallMargin
	if half := timeout / 2; half < margin {
		margin = half
	}
	if margin >= timeout {
		return 0
	}
	return timeout - margin
}

// CodingAgentInfo describes a supported coding-agent CLI.
type CodingAgentInfo struct {
	ID          string
	Name        string
	Binary      string
	InstallHint string
}

var codingAgentRegistry = []CodingAgentInfo{
	{ID: "opencode", Name: "opencode", Binary: "opencode", InstallHint: "https://opencode.ai"},
	{ID: "claude", Name: "Claude Code", Binary: "claude", InstallHint: "https://docs.anthropic.com/en/docs/claude-code"},
	{ID: "codex", Name: "Codex CLI", Binary: "codex", InstallHint: "https://github.com/openai/codex"},
	{ID: "pi", Name: "Pi", Binary: "pi", InstallHint: "https://pi.dev"},
	{ID: "omp", Name: "Oh My Pi", Binary: "omp", InstallHint: "https://omp.sh"},
}

func codingAgentInfoByID(id string) (CodingAgentInfo, bool) {
	for _, info := range codingAgentRegistry {
		if strings.EqualFold(info.ID, id) {
			return info, true
		}
	}
	return CodingAgentInfo{}, false
}

type DetectedCodingAgent struct {
	Info    CodingAgentInfo
	Path    string
	Version string
}

// detectCodingAgents reports the supported CLIs that are currently on PATH.
func detectCodingAgents() []DetectedCodingAgent {
	detected := make([]DetectedCodingAgent, 0, len(codingAgentRegistry))
	for _, info := range codingAgentRegistry {
		path, err := exec.LookPath(info.Binary)
		if err != nil {
			continue
		}
		version := ""
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		result, runErr := runCmd(ctx, path, []string{"--version"}, CmdOptions{
			Timeout:      4 * time.Second,
			AllowFailure: true,
		})
		cancel()
		if runErr == nil && result.Code == 0 {
			version = strings.SplitN(strings.TrimSpace(result.Stdout), "\n", 2)[0]
		}
		detected = append(detected, DetectedCodingAgent{Info: info, Path: path, Version: strings.TrimSpace(version)})
	}
	return detected
}

type RunnerOptions struct {
	Cwd          string
	Prompt       string
	SessionID    string
	Model        string
	RunDir       string
	Env          []string
	Timeout      time.Duration
	StallTimeout time.Duration
	LogFile      string
	Log          *Logger
}

type RunnerResult struct {
	SessionID string
	Text      string
	Code      int
	TimedOut  bool
	Stderr    string
	ErrText   string
}

type CodingRunner interface {
	ID() string
	Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error)
}

// sessionCleanTimeout bounds a cleanup so a wedged CLI or a slow disk cannot
// hold up the stage that just finished.
const sessionCleanTimeout = 20 * time.Second

// SessionCleaner is the optional half of a CodingRunner that can remove a
// session from the CLI's own store. Callers only pass an id the daemon recorded
// for the task or for a one-off run, never a session the user opened by hand.
type SessionCleaner interface {
	CleanSession(ctx context.Context, sessionID string) error
}

// SessionBatchCleaner is the optional bulk form: one pass over a file store for
// every id a task produced, under one cleanup deadline. Runners that can do it
// implement both; cleanSessions falls back to CleanSession per id for fakes.
type SessionBatchCleaner interface {
	CleanSessions(ctx context.Context, sessionIDs []string) error
}

// cleanSession deletes one recorded session. It is best effort: the task has
// already reached done/cancelled (or the one-off run has finished), so a CLI
// refusing to remove its history must not move the task back to a running
// phase. Failures are logged as a WARN and the caller keeps its state change.
func cleanSession(ctx context.Context, app *AppContext, sessionID string) {
	cleanSessions(ctx, app, []string{sessionID})
}

// runnerFor is replaced in tests so a triage or stage can run without starting
// a real coding-agent CLI.
var runnerFor = newCodingRunner

func newCodingRunner(id string) (CodingRunner, error) {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "", "opencode":
		return &opencodeRunner{}, nil
	case "claude":
		return &claudeRunner{}, nil
	case "codex":
		return &codexRunner{}, nil
	case "pi":
		return &piRunner{}, nil
	case "omp":
		return &ompRunner{}, nil
	default:
		return nil, fmt.Errorf("unsupported codingAgent %q (supported: %s)", id, supportedCodingAgentList())
	}
}

type processResult struct {
	Stdout   string
	Stderr   string
	Code     int
	TimedOut bool
}

// stallWatchdog tracks when the agent last printed a line and cancels the run
// when that was too long ago.
type stallWatchdog struct {
	timeout time.Duration
	last    atomic.Int64 // UnixNano of the newest line on either stream
	hit     atomic.Bool
}

func newStallWatchdog(timeout time.Duration) *stallWatchdog {
	w := &stallWatchdog{timeout: timeout}
	w.beat()
	return w
}

// beat records output. stderr counts as liveness too: a CLI that is about to
// die often says so there before it goes quiet.
func (w *stallWatchdog) beat() { w.last.Store(time.Now().UnixNano()) }

// stalled reports whether the watchdog fired.
func (w *stallWatchdog) stalled() bool { return w.hit.Load() }

// watch polls until done is closed and cancels the run once no output arrived
// for timeout. Polling at a quarter of the threshold keeps the kill within a
// few minutes of the deadline without a timer per line.
func (w *stallWatchdog) watch(cancel context.CancelFunc, done <-chan struct{}) {
	poll := min(max(w.timeout/4, time.Millisecond), 15*time.Second)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if time.Since(time.Unix(0, w.last.Load())) < w.timeout {
				continue
			}
			w.hit.Store(true)
			cancel()
			return
		}
	}
}

// runProcess runs one coding-agent CLI. stdout is scanned line by line so a
// runner can parse its event stream, and both streams are appended to LogFile.
func runProcess(ctx context.Context, binary string, args []string, opts RunnerOptions, onStdout func(string)) (processResult, error) {
	started := time.Now()
	opts.StallTimeout = effectiveStallTimeout(opts.Timeout, opts.StallTimeout)
	if opts.Log != nil {
		opts.Log.Debug("runner start: %s cwd=%s timeout=%s stall=%s", binary, opts.Cwd, opts.Timeout, opts.StallTimeout)
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
	} else if opts.StallTimeout > 0 {
		runCtx, cancel = context.WithCancel(ctx)
	}
	if cancel != nil {
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Dir = opts.Cwd
	cmd.Env = opts.Env
	cmd.Stdin = nil // /dev/null: non-interactive CLIs must not wait for input
	cmd.SysProcAttr = childSysProcAttr()

	// The daemon owns these pipes: cmd.Wait closes pipes it created itself,
	// which races a reader that is still draining a multi-megabyte record and
	// silently drops the tail of the stream.
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return processResult{}, err
	}
	defer stdoutRead.Close()
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		stdoutWrite.Close()
		return processResult{}, err
	}
	defer stderrRead.Close()
	cmd.Stdout = stdoutWrite
	cmd.Stderr = stderrWrite
	if err := cmd.Start(); err != nil {
		stdoutWrite.Close()
		stderrWrite.Close()
		return processResult{}, err
	}
	// The child holds the write ends now; ours would keep the readers from
	// seeing EOF.
	stdoutWrite.Close()
	stderrWrite.Close()

	var watchdog *stallWatchdog
	if opts.StallTimeout > 0 {
		watchdog = newStallWatchdog(opts.StallTimeout)
		watchdogDone := make(chan struct{})
		defer close(watchdogDone)
		go watchdog.watch(cancel, watchdogDone)
	}

	var logFile *os.File
	if opts.LogFile != "" {
		_ = os.MkdirAll(filepath.Dir(opts.LogFile), 0o755)
		logFile, _ = os.OpenFile(opts.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if logFile != nil {
			defer logFile.Close()
		}
	}
	writeLog := func(line string) {
		if logFile != nil {
			_, _ = io.WriteString(logFile, line+"\n")
		}
	}

	var stdoutBuf, stderrBuf limitedBuffer
	stdoutBuf.limit = stdoutRecordLimit
	stderrBuf.limit = stderrRecordLimit

	// scanLines drains over-long records instead of stopping, so a child that
	// writes one huge line cannot block on a full pipe once the reader quits.
	var stdoutScanErr, stderrScanErr error
	done := make(chan struct{}, 2)
	go func() {
		warned := false
		stdoutScanErr = scanLines(stdoutRead, stdoutRecordLimit, func(line string, truncated bool) {
			if watchdog != nil {
				watchdog.beat()
			}
			if truncated && !warned {
				warned = true
				if opts.Log != nil {
					opts.Log.Warn("stdout record exceeds %d MB; its tail is dropped from the runner log and the event stream", stdoutRecordLimit>>20)
				}
			}
			stdoutBuf.Write([]byte(line + "\n"))
			writeLog(line)
			if onStdout != nil {
				onStdout(line)
			}
		})
		done <- struct{}{}
	}()
	go func() {
		warned := false
		stderrScanErr = scanLines(stderrRead, stderrRecordLimit, func(line string, truncated bool) {
			if watchdog != nil {
				watchdog.beat()
			}
			if truncated && !warned {
				warned = true
				if opts.Log != nil {
					opts.Log.Warn("stderr record exceeds %d MB; its tail is dropped from the runner log", stderrRecordLimit>>20)
				}
			}
			stderrBuf.Write([]byte(line + "\n"))
			writeLog("[stderr] " + line)
		})
		done <- struct{}{}
	}()

	waitErr := cmd.Wait()
	timedOut := runCtx.Err() == context.DeadlineExceeded
	// A watchdog that fires while the CLI is already exiting cleanly is a race,
	// not a hang: only a kill makes Wait fail.
	stalled := watchdog != nil && watchdog.stalled() && waitErr != nil
	if (timedOut || stalled) && cmd.Process != nil {
		// Kill descendants before draining: one of them may be the only
		// holder of the write end.
		killChildTree(cmd.Process.Pid)
	}
	if stalled && opts.Log != nil {
		opts.Log.Warn("coding agent produced no output for %s; killed the process tree", opts.StallTimeout)
	}
	// A CLI can leave a grandchild holding stdout (a detached shell command),
	// so EOF is not guaranteed once the CLI exits. Give the readers a grace
	// period, then close the pipes to unblock them instead of hanging the stage.
	drained := make(chan struct{})
	go func() {
		<-done
		<-done
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(runnerDrainGrace):
		if opts.Log != nil {
			opts.Log.Warn("coding agent output still open %s after exit; closing the pipes", runnerDrainGrace)
		}
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		<-drained
	}

	result := processResult{Stdout: stdoutBuf.String(), Stderr: stderrBuf.String(), TimedOut: timedOut}
	if cmd.ProcessState != nil {
		result.Code = cmd.ProcessState.ExitCode()
	}
	if opts.Log != nil {
		opts.Log.Debug("runner exit: code=%d timedOut=%v duration=%s", result.Code, result.TimedOut, time.Since(started).Round(time.Millisecond))
	}
	if result.TimedOut {
		return result, fmt.Errorf("coding agent timed out after %s", opts.Timeout)
	}
	if stalled {
		return result, fmt.Errorf("%w: no output for %s, killed the process tree", errRunnerStalled, opts.StallTimeout)
	}
	if waitErr != nil {
		// The 20-line tail is kept for its content, then flattened and capped:
		// blockIssue pastes the error into a public comment with no length
		// check, and 20 records of stderrRecordLimit each would exceed GitHub's
		// 65536-character limit, leaving the issue blocked with no comment.
		return result, &agentExitError{
			code:   result.Code,
			signal: exitSignal(cmd.ProcessState),
			stderr: oneLine(sanitize(tailString(result.Stderr, 20)), agentStderrLimit),
		}
	}
	if err := firstPlaybackError(stdoutScanErr, stderrScanErr); err != nil {
		return result, fmt.Errorf("read coding agent output: %w", err)
	}
	return result, nil
}

// firstPlaybackError reports the first real read failure. A reader unblocked by
// closing its pipe after the drain grace reports os.ErrClosed, and a writer that
// closes a pipe reports io.ErrClosedPipe; neither is a failed stage.
func firstPlaybackError(errs ...error) error {
	for _, err := range errs {
		if err == nil || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
			continue
		}
		return err
	}
	return nil
}

// agentExitError is the CLI exiting on its own with a non-zero code. Timeouts
// and stalls are errors of their own: a provider failure the agent reported
// before it hung must not be glued onto them, it would read as the cause.
type agentExitError struct {
	code   int
	signal int // >0 when the CLI was killed by a signal instead of exiting
	stderr string
}

func (e *agentExitError) Error() string {
	head := fmt.Sprintf("coding agent exited %d", e.code)
	if e.signal != 0 {
		// ExitCode is -1 for a signal death (the OOM killer, `docker stop`),
		// and "exited -1" is exactly the "looks like a runner bug" symptom this
		// error exists to remove.
		head = fmt.Sprintf("coding agent killed by signal %d", e.signal)
	}
	if e.stderr == "" {
		return head + " (no stderr)"
	}
	return head + ": " + e.stderr
}

// exitSignal reports the signal that killed the process, or 0 when the CLI
// exited on its own. os.ProcessState.ExitCode is -1 for a signal death on unix;
// Windows has no equivalent, so Signaled is checked before the code is
// replaced and its own exit codes are left alone.
func exitSignal(state *os.ProcessState) int {
	if state == nil || state.ExitCode() >= 0 {
		return 0
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return 0
	}
	return int(status.Signal())
}

// withAgentError adds the failure the CLI reported on its JSON event stream to
// the runner's exit error. opencode, claude, pi and omp deliver a dead model
// provider, a rejected key or a 429 as an event on stdout and leave stderr
// empty, so the raw exit error read "coding agent exited 1:" with nothing after
// the colon and the issue comment could not tell an outage from a bad prompt.
func withAgentError(err error, errText string) error {
	if err == nil {
		return nil
	}
	var exitErr *agentExitError
	if !errors.As(err, &exitErr) {
		return err
	}
	if exitErr.signal != 0 {
		// A kill is the cause; an event error from before it would point the
		// operator at the provider.
		return err
	}
	// Redact before the cut: a 500-rune boundary inside a token leaves a prefix
	// too short for sanitize's {20,} patterns to match, and the text lands in a
	// public comment.
	detail := oneLine(sanitize(errText), 500)
	if detail == "" || strings.Contains(err.Error(), detail) {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

// scanLines calls fn for every newline-delimited record of r. Unlike
// bufio.Scanner it does not abandon the stream on a record longer than max:
// the record is cut at max, the remainder is drained to the next newline and
// the flag says so. pi/omp end a run with agent_end, one JSON line holding
// every message of the run, so a long stage regularly exceeds any sane cap;
// stopping there would leave the child blocked on a full stdout pipe until the
// stage timeout kills it, with no diagnostic.
func scanLines(r io.Reader, max int, fn func(line string, truncated bool)) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	line := make([]byte, 0, 4096)
	truncated := false
	for {
		chunk, err := reader.ReadSlice('\n')
		complete := err == nil
		if complete {
			chunk = chunk[:len(chunk)-1] // the newline is the separator
		}
		if len(chunk) > 0 {
			room := max - len(line)
			switch {
			case room >= len(chunk):
				line = append(line, chunk...)
			case !truncated:
				if room > 0 {
					line = append(line, chunk[:room]...)
				}
				truncated = true
			}
		}
		switch {
		case complete:
			fn(string(line), truncated)
			line = line[:0]
			truncated = false
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default: // EOF or a read failure: hand over the trailing record first
			if len(line) > 0 || truncated {
				fn(string(line), truncated)
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func runnerBinary(info CodingAgentInfo) (string, error) {
	path, err := exec.LookPath(info.Binary)
	if err != nil {
		return "", fmt.Errorf("%s is not installed or not on PATH; install it from %s", info.Binary, info.InstallHint)
	}
	return path, nil
}

func newUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("gwik-%d", time.Now().UnixNano())
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

// ---------------------------------------------------------------------------
// opencode
// ---------------------------------------------------------------------------

type opencodeRunner struct{}

func (r *opencodeRunner) ID() string { return "opencode" }

func opencodeArgs(opts RunnerOptions) []string {
	args := []string{"run"}
	if opts.SessionID != "" {
		args = append(args, "--session", opts.SessionID)
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	args = append(args, "--format", "json", "--auto", opts.Prompt)
	return args
}

// opencodeSessionDeleteArgs is the CLI's native session removal; opencode also
// deletes the session's child sessions.
func opencodeSessionDeleteArgs(sessionID string) []string {
	return []string{"session", "delete", sessionID}
}

func (r *opencodeRunner) Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error) {
	info, _ := codingAgentInfoByID("opencode")
	binary, err := runnerBinary(info)
	if err != nil {
		return RunnerResult{}, err
	}

	result := RunnerResult{SessionID: opts.SessionID}
	var texts []string
	var eventErr string
	if opts.Log != nil {
		opts.Log.Debug("opencode run: session=%s model=%s cwd=%s", firstNonEmpty(opts.SessionID, "(new)"), firstNonEmpty(opts.Model, "(default)"), opts.Cwd)
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = runnerStallTimeout // opencode streams events; silence means a stuck tool call
	}

	proc, runErr := runProcess(ctx, binary, opencodeArgs(opts), opts, func(line string) {
		var event opencodeEvent
		if json.Unmarshal([]byte(line), &event) != nil {
			return
		}
		if event.SessionID != "" {
			result.SessionID = event.SessionID
		}
		if event.Type == "text" && event.Part.Text != "" {
			texts = append(texts, event.Part.Text)
		}
		if event.Type == "error" && event.Error.Message != "" {
			eventErr = event.Error.Message
		}
	})
	// Join with a blank line: text parts are separated messages, not one stream,
	// so "I'll explore..." followed by "## 问题分析" must not become one line.
	result.Text = strings.TrimSpace(strings.Join(texts, "\n\n"))
	result.Stderr = tailString(proc.Stderr, 50)
	result.Code = proc.Code
	result.TimedOut = proc.TimedOut
	result.ErrText = eventErr
	if runErr != nil {
		return result, withAgentError(runErr, result.ErrText)
	}
	if result.Text == "" && eventErr != "" {
		return result, fmt.Errorf("opencode failed: %s", eventErr)
	}
	return result, nil
}

type opencodeEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      struct {
		Text string `json:"text"`
	} `json:"part"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// ---------------------------------------------------------------------------
// Claude Code
// ---------------------------------------------------------------------------

type claudeRunner struct{}

func (r *claudeRunner) ID() string { return "claude" }

func claudeArgs(opts RunnerOptions, sessionID string) []string {
	args := []string{
		"-p", opts.Prompt,
		"--output-format", "json",
		"--permission-mode", "bypassPermissions",
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.RunDir != "" {
		args = append(args, "--add-dir", opts.RunDir)
	}
	if opts.SessionID != "" {
		args = append(args, "--resume", opts.SessionID)
	} else if sessionID != "" {
		args = append(args, "--session-id", sessionID)
	}
	return args
}

type claudeResult struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
}

func (r *claudeRunner) Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error) {
	info, _ := codingAgentInfoByID("claude")
	binary, err := runnerBinary(info)
	if err != nil {
		return RunnerResult{}, err
	}
	sessionID := ""
	if opts.SessionID == "" {
		sessionID = newUUID()
	}
	if opts.Log != nil {
		opts.Log.Debug("claude run: session=%s model=%s cwd=%s runDir=%s", firstNonEmpty(opts.SessionID, sessionID), firstNonEmpty(opts.Model, "(default)"), opts.Cwd, opts.RunDir)
	}
	// claude writes one JSON record at exit, so silence is a long generation,
	// not a hang: a caller-supplied stall budget (the review) must not arm it.
	opts.StallTimeout = 0
	proc, runErr := runProcess(ctx, binary, claudeArgs(opts, sessionID), opts, nil)

	result := RunnerResult{
		SessionID: firstNonEmpty(opts.SessionID, sessionID),
		Code:      proc.Code,
		TimedOut:  proc.TimedOut,
		Stderr:    tailString(proc.Stderr, 50),
	}
	var parsed claudeResult
	if json.Unmarshal([]byte(proc.Stdout), &parsed) == nil {
		if parsed.SessionID != "" {
			result.SessionID = parsed.SessionID
		}
		result.Text = strings.TrimSpace(parsed.Result)
		if parsed.IsError {
			result.ErrText = parsed.Result
		}
	} else {
		result.Text = strings.TrimSpace(proc.Stdout)
	}
	if runErr != nil {
		return result, withAgentError(runErr, result.ErrText)
	}
	if result.Text == "" && result.ErrText != "" {
		return result, fmt.Errorf("claude failed: %s", result.ErrText)
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Codex
// ---------------------------------------------------------------------------

type codexRunner struct{}

func (r *codexRunner) ID() string { return "codex" }

// codexEvent is one record of `codex exec --json`. thread.started carries the
// only id the rollout file is stored under, so it is the id cleanup needs.
type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
}

// codexSessionID extracts the thread id from the first `thread.started` event
// of `codex exec --json`; every other record (and non-JSON noise) is ignored.
func codexSessionID(line string) string {
	var event codexEvent
	if json.Unmarshal([]byte(line), &event) != nil || event.Type != "thread.started" {
		return ""
	}
	return event.ThreadID
}

func codexArgs(opts RunnerOptions, lastMessageFile string) []string {
	args := []string{
		"exec", opts.Prompt,
		"--cd", opts.Cwd,
		"--full-auto",
		"--color", "never",
		// --json is how the runner learns the thread id it must clean up later;
		// the answer itself still comes from --output-last-message.
		"--json",
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.RunDir != "" {
		args = append(args, "--add-dir", opts.RunDir)
	}
	if lastMessageFile != "" {
		args = append(args, "--output-last-message", lastMessageFile)
	}
	return args
}

func (r *codexRunner) Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error) {
	info, _ := codingAgentInfoByID("codex")
	binary, err := runnerBinary(info)
	if err != nil {
		return RunnerResult{}, err
	}
	lastFile := ""
	if opts.RunDir != "" {
		lastFile = filepath.Join(opts.RunDir, fmt.Sprintf("codex-last-%d.txt", time.Now().UnixNano()))
	}
	if opts.Log != nil {
		opts.Log.Debug("codex run: model=%s cwd=%s runDir=%s", firstNonEmpty(opts.Model, "(default)"), opts.Cwd, opts.RunDir)
	}
	// codex writes its result once at exit, so silence is a long generation,
	// not a hang: a caller-supplied stall budget (the review) must not arm it.
	opts.StallTimeout = 0
	result := RunnerResult{}
	proc, runErr := runProcess(ctx, binary, codexArgs(opts, lastFile), opts, func(line string) {
		if result.SessionID == "" {
			result.SessionID = codexSessionID(line)
		}
	})
	result.Code = proc.Code
	result.TimedOut = proc.TimedOut
	result.Stderr = tailString(proc.Stderr, 50)
	if lastFile != "" {
		if data, readErr := os.ReadFile(lastFile); readErr == nil {
			result.Text = strings.TrimSpace(string(data))
		}
	}
	if result.Text == "" {
		result.Text = strings.TrimSpace(proc.Stdout)
	}
	if runErr != nil {
		return result, runErr
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Pi and Oh My Pi (omp)
//
// Both CLIs share the same --mode json event stream: pi documents it at
// pi.dev (docs/json.md) and omp, a Pi fork, emits the same records. The
// stream is JSONL: a session header first, then agent/turn/message events,
// ending with agent_end (and agent_settled for pi; omp stops after
// agent_end). One parser serves both runners.
//
// Two CLI quirks matter here, both verified against pi 1.5.2 / omp 18.20.3:
//   - Pi waits on stdin in print mode when stdin is an open pipe, so the
//     daemon must keep stdin at /dev/null (runProcess already does).
//   - Pi's --resume opens the interactive session picker even with -p
//     --mode json, emitting terminal escapes instead of JSON. Resume is
//     therefore done with --session-id (same flag as a fresh run): pi
//     continues the session whose id is passed. omp has no --session-id
//     flag, so a fresh run takes its id from the session header and a
//     later stage continues it with --resume, which does work in
//     print mode.
// ---------------------------------------------------------------------------

// piJSONEvent is one record of the pi/omp --mode json stream. Only the
// fields the daemon needs are decoded; anything else is ignored.
type piJSONEvent struct {
	Type       string `json:"type"`
	ID         string `json:"id"` // session header
	FinalError string `json:"finalError"`
	Success    *bool  `json:"success"` // auto_retry_end
	Message    struct {
		Role         string    `json:"role"`
		StopReason   string    `json:"stopReason"`
		ErrorMessage string    `json:"errorMessage"`
		Content      piContent `json:"content"`
	} `json:"message"`
}

// piContent decodes the two shapes pi emits for message content: an array of
// parts for assistant and tool messages, and a bare string for user messages
// (docs/json.md records the string form). Decoding straight into a slice made
// json.Unmarshal reject the whole record, so one string-content message would
// silently drop the rest of that line's fields — including an assistant's
// stopReason or errorMessage. Unknown shapes decode to no parts, never an
// error, for the same reason.
type piContent struct {
	parts []piContentPart
}

type piContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (c *piContent) UnmarshalJSON(data []byte) error {
	var parts []piContentPart
	if err := json.Unmarshal(data, &parts); err == nil {
		c.parts = parts
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		c.parts = []piContentPart{{Type: "text", Text: text}}
		return nil
	}
	c.parts = nil
	return nil
}

// piJSONAccumulator folds a pi/omp JSONL stream into a session id, the
// assistant's text and the terminal error, if any.
type piJSONAccumulator struct {
	sessionID string
	texts     []string
	errText   string
	records   int // decoded JSON events, excluding non-JSON noise
}

// text joins the collected assistant texts the way the runners report
// them: text parts are separate messages, not one stream.
func (a *piJSONAccumulator) text() string {
	return strings.TrimSpace(strings.Join(a.texts, "\n\n"))
}

func (a *piJSONAccumulator) feed(line string) {
	var event piJSONEvent
	if json.Unmarshal([]byte(line), &event) != nil {
		return // non-JSON lines (e.g. terminal escapes) are skipped
	}
	a.records++
	switch event.Type {
	case "session":
		if event.ID != "" {
			a.sessionID = event.ID
		}
	case "message_end":
		if event.Message.Role != "assistant" {
			return
		}
		added := false
		for _, block := range event.Message.Content.parts {
			if block.Type == "text" && block.Text != "" {
				a.texts = append(a.texts, block.Text)
				added = true
			}
		}
		switch event.Message.StopReason {
		case "stop":
			if added {
				// A later good answer supersedes transient retry errors.
				a.errText = ""
			}
		case "error":
			if event.Message.ErrorMessage != "" {
				a.errText = event.Message.ErrorMessage
			}
		}
	case "auto_retry_end":
		if event.Success != nil && !*event.Success && event.FinalError != "" {
			a.errText = event.FinalError
		}
	}
}

type piRunner struct{}

func (r *piRunner) ID() string { return "pi" }

func piArgs(opts RunnerOptions, sessionID string) []string {
	args := []string{"-p", "--mode", "json"}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	args = append(args, "--session-id", sessionID, opts.Prompt)
	return args
}

func (r *piRunner) Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error) {
	info, _ := codingAgentInfoByID("pi")
	binary, err := runnerBinary(info)
	if err != nil {
		return RunnerResult{}, err
	}
	sessionID := opts.SessionID
	if sessionID == "" {
		sessionID = newUUID()
	}
	if opts.Log != nil {
		opts.Log.Debug("pi run: session=%s model=%s cwd=%s", sessionID, firstNonEmpty(opts.Model, "(default)"), opts.Cwd)
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = runnerStallTimeout // pi streams JSON events; silence means a stuck tool call
	}
	acc := &piJSONAccumulator{sessionID: sessionID}
	proc, runErr := runProcess(ctx, binary, piArgs(opts, sessionID), opts, acc.feed)
	result := RunnerResult{
		SessionID: acc.sessionID,
		Text:      acc.text(),
		Code:      proc.Code,
		TimedOut:  proc.TimedOut,
		Stderr:    tailString(proc.Stderr, 50),
		ErrText:   acc.errText,
	}
	if runErr != nil {
		return result, withAgentError(runErr, result.ErrText)
	}
	if err := piStreamError("pi", acc, result); err != nil {
		return result, err
	}
	return result, nil
}

type ompRunner struct{}

func (r *ompRunner) ID() string { return "omp" }

func ompArgs(opts RunnerOptions) []string {
	args := []string{"-p", "--mode", "json"}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.SessionID != "" {
		args = append(args, "--resume", opts.SessionID)
	}
	args = append(args, opts.Prompt)
	return args
}

func (r *ompRunner) Run(ctx context.Context, opts RunnerOptions) (RunnerResult, error) {
	info, _ := codingAgentInfoByID("omp")
	binary, err := runnerBinary(info)
	if err != nil {
		return RunnerResult{}, err
	}
	if opts.Log != nil {
		opts.Log.Debug("omp run: session=%s model=%s cwd=%s", firstNonEmpty(opts.SessionID, "(new)"), firstNonEmpty(opts.Model, "(default)"), opts.Cwd)
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = runnerStallTimeout // omp streams JSON events; silence means a stuck tool call
	}
	acc := &piJSONAccumulator{sessionID: opts.SessionID}
	proc, runErr := runProcess(ctx, binary, ompArgs(opts), opts, acc.feed)
	result := RunnerResult{
		SessionID: acc.sessionID,
		Text:      acc.text(),
		Code:      proc.Code,
		TimedOut:  proc.TimedOut,
		Stderr:    tailString(proc.Stderr, 50),
		ErrText:   acc.errText,
	}
	if runErr != nil {
		return result, withAgentError(runErr, result.ErrText)
	}
	if err := piStreamError("omp", acc, result); err != nil {
		return result, err
	}
	return result, nil
}

// piStreamError turns the terminal state of a pi/omp stream into the error the
// runner returns. A stream with no parsable record at all is a failed stage
// even when the CLI exited 0: omp --resume can resolve to the interactive
// session picker, which prints terminal escapes instead of JSON, and a
// truncated stream looks the same. Text is deliberately not required — a terse
// agent may write files and say little — so only "nothing decoded" fails.
func piStreamError(name string, acc *piJSONAccumulator, result RunnerResult) error {
	if acc.records == 0 {
		msg := fmt.Sprintf("%s exited %d without a parsable JSON event; check that the installed %s supports -p --mode json", name, result.Code, name)
		if tail := tailString(result.Stderr, 5); tail != "" {
			msg += ": " + tail
		}
		return errors.New(msg)
	}
	if result.Text == "" && result.ErrText != "" {
		return fmt.Errorf("%s failed: %s", name, result.ErrText)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Session cleanup
//
// Only opencode ships a delete command. The other CLIs keep one JSONL file per
// session and offer no way to remove it, so the recorded id is matched against
// that file (and, for Claude Code, its tool-results directory). A session id is
// a UUID or an opencode `ses_...` id; matching one by name cannot hit a
// different session, and only the id the daemon stored is ever passed here.
// ---------------------------------------------------------------------------

// sessionHomeDir is a test seam: the stores live under the real home directory,
// which a test must never read or delete.
var sessionHomeDir = homeDir

func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

func globDirs(pattern string) []string {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	return matches
}

// removeSessionPaths walks one store root and removes files whose base name
// matches, plus a sidecar directory named after any of the sessions (Claude Code
// keeps tool results there). A missing root means the CLI never wrote a session
// and is not an error. The walk stops when ctx expires, so a huge store cannot
// hold a finished stage past its cleanup budget.
func removeSessionPaths(ctx context.Context, root string, ids map[string]bool, match func(string, map[string]bool) bool) (int, error) {
	root = strings.TrimSpace(root)
	if root == "" || len(ids) == 0 {
		return 0, nil
	}
	removed := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if info.IsDir() {
			if path != root && ids[info.Name()] {
				if err := os.RemoveAll(path); err != nil {
					return err
				}
				removed++
				return filepath.SkipDir
			}
			return nil
		}
		if !match(info.Name(), ids) {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		removed++
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return removed, err
	}
	return removed, nil
}

func removeSessionFromRoots(ctx context.Context, roots, sessionIDs []string, match func(string, map[string]bool) bool) error {
	ids := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var errs []error
	for _, root := range uniquePaths(roots) {
		if _, err := removeSessionPaths(ctx, root, ids, match); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", root, err))
		}
	}
	return errors.Join(errs...)
}

func jsonlSessionID(name string, ids map[string]bool) string {
	if !strings.HasSuffix(name, ".jsonl") {
		return ""
	}
	stem := strings.TrimSuffix(name, ".jsonl")
	if ids[stem] {
		return stem
	}
	return ""
}

func timestampedSessionID(name string, ids map[string]bool) string {
	if id := jsonlSessionID(name, ids); id != "" {
		return id
	}
	if !strings.HasSuffix(name, ".jsonl") {
		return ""
	}
	stem := strings.TrimSuffix(name, ".jsonl")
	for id := range ids {
		if strings.HasSuffix(stem, "_"+id) {
			return id
		}
	}
	return ""
}

func codexSessionIDFromFile(name string, ids map[string]bool) string {
	if id := jsonlSessionID(name, ids); id != "" {
		return id
	}
	if !strings.HasSuffix(name, ".jsonl") {
		return ""
	}
	stem := strings.TrimSuffix(name, ".jsonl")
	for id := range ids {
		if strings.HasSuffix(stem, "-"+id) {
			return id
		}
	}
	return ""
}

func (r *opencodeRunner) CleanSessions(ctx context.Context, sessionIDs []string) error {
	info, _ := codingAgentInfoByID("opencode")
	binary, err := runnerBinary(info)
	if err != nil {
		return err
	}
	var errs []error
	for _, sessionID := range sessionIDs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		result, runErr := runCmd(ctx, binary, opencodeSessionDeleteArgs(sessionID), CmdOptions{
			Timeout:      sessionCleanTimeout,
			AllowFailure: true,
		})
		switch {
		case runErr != nil:
			errs = append(errs, runErr)
		case result.TimedOut:
			errs = append(errs, fmt.Errorf("opencode session delete timed out after %s", sessionCleanTimeout))
		case result.Code != 0:
			errs = append(errs, fmt.Errorf("opencode session delete exited %d: %s", result.Code, oneLine(result.Stderr, 300)))
		}
	}
	return errors.Join(errs...)
}

func (r *opencodeRunner) CleanSession(ctx context.Context, sessionID string) error {
	return r.CleanSessions(ctx, []string{sessionID})
}

func claudeSessionRoots() []string {
	base := filepath.Join(sessionHomeDir(), ".claude")
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		base = expandHome(dir)
	}
	return []string{filepath.Join(base, "projects")}
}

func (r *claudeRunner) CleanSessions(ctx context.Context, sessionIDs []string) error {
	return removeSessionFromRoots(ctx, claudeSessionRoots(), sessionIDs, func(name string, ids map[string]bool) bool {
		return jsonlSessionID(name, ids) != ""
	})
}

func (r *claudeRunner) CleanSession(ctx context.Context, sessionID string) error {
	return r.CleanSessions(ctx, []string{sessionID})
}

func codexHome() string {
	base := filepath.Join(sessionHomeDir(), ".codex")
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" {
		base = expandHome(dir)
	}
	return base
}

func codexSessionRoots() []string {
	base := codexHome()
	return []string{filepath.Join(base, "sessions"), filepath.Join(base, "archived_sessions")}
}

// codexIndexMu serializes our own read-modify-write of session_index.jsonl so
// two cleanup jobs cannot drop each other's unrelated rows.
var codexIndexMu sync.Mutex

// removeCodexSessionIndex drops the session's row from session_index.jsonl.
// `codex resume` reads that index (alongside its state DB), so removing only the
// rollout file would leave a row whose transcript no longer exists. Another
// codex process may append while we rewrite; the file is re-read just before the
// rename and the whole pass retries instead of dropping that new row.
func removeCodexSessionIndex(ctx context.Context, home string, ids map[string]bool) error {
	path := filepath.Join(home, "session_index.jsonl")
	const attempts = 3
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		kept, changed := filterCodexIndex(data, ids)
		if !changed {
			return nil
		}
		mode := os.FileMode(0o644)
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".session_index-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(kept); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return err
		}
		if err := os.Chmod(tmpName, mode); err != nil {
			os.Remove(tmpName)
			return err
		}
		if err := ctx.Err(); err != nil {
			os.Remove(tmpName)
			return err
		}
		current, err := os.ReadFile(path)
		if err != nil {
			os.Remove(tmpName)
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !bytes.Equal(current, data) {
			os.Remove(tmpName)
			continue
		}
		if err := os.Rename(tmpName, path); err != nil {
			// Windows does not always replace an existing file. Keep the index
			// usable even when the atomic swap is unavailable.
			os.Remove(tmpName)
			if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
				return err
			}
			return os.WriteFile(path, kept, mode)
		}
		return nil
	}
	return fmt.Errorf("session index changed while cleaning; left it for the next run")
}

// filterCodexIndex removes the rows for ids and keeps every other line,
// including its trailing newline layout.
func filterCodexIndex(data []byte, ids map[string]bool) ([]byte, bool) {
	lines := strings.Split(string(data), "\n")
	kept := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var entry struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(trimmed), &entry) == nil && ids[entry.ID] {
				changed = true
				continue
			}
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n")), changed
}

func (r *codexRunner) CleanSessions(ctx context.Context, sessionIDs []string) error {
	removeErr := removeSessionFromRoots(ctx, codexSessionRoots(), sessionIDs, func(name string, ids map[string]bool) bool {
		return codexSessionIDFromFile(name, ids) != ""
	})
	ids := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	codexIndexMu.Lock()
	indexErr := removeCodexSessionIndex(ctx, codexHome(), ids)
	codexIndexMu.Unlock()
	return errors.Join(removeErr, indexErr)
}

func (r *codexRunner) CleanSession(ctx context.Context, sessionID string) error {
	return r.CleanSessions(ctx, []string{sessionID})
}

func piSettingsSessionDir(agentDir string) string {
	data, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		return ""
	}
	var settings struct {
		SessionDir string `json:"sessionDir"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return ""
	}
	dir := strings.TrimSpace(settings.SessionDir)
	if dir == "" {
		return ""
	}
	dir = expandHome(dir)
	if !filepath.IsAbs(dir) {
		// pi resolves a relative sessionDir against the run cwd (the issue
		// worktree), which a cleanup by id does not carry; skip instead of
		// guessing another directory.
		return ""
	}
	return dir
}

func piSessionRoots() []string {
	agentDir := filepath.Join(sessionHomeDir(), ".pi", "agent")
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); dir != "" {
		agentDir = expandHome(dir)
	}
	roots := []string{
		filepath.Join(sessionHomeDir(), ".pi", "agent", "sessions"),
		filepath.Join(agentDir, "sessions"),
	}
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); dir != "" {
		roots = append(roots, expandHome(dir))
	}
	if dir := piSettingsSessionDir(agentDir); dir != "" {
		roots = append(roots, dir)
	}
	return roots
}

func (r *piRunner) CleanSessions(ctx context.Context, sessionIDs []string) error {
	return removeSessionFromRoots(ctx, piSessionRoots(), sessionIDs, func(name string, ids map[string]bool) bool {
		return timestampedSessionID(name, ids) != ""
	})
}

func (r *piRunner) CleanSession(ctx context.Context, sessionID string) error {
	return r.CleanSessions(ctx, []string{sessionID})
}

func ompConfigRoot() string {
	dir := strings.TrimSpace(os.Getenv("PI_CONFIG_DIR"))
	if dir == "" {
		dir = ".omp"
	}
	dir = expandHome(dir)
	if filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(sessionHomeDir(), dir)
}

func ompSessionRoots() []string {
	configRoot := ompConfigRoot()
	roots := []string{
		filepath.Join(configRoot, "agent", "sessions"),
		filepath.Join(sessionHomeDir(), ".omp", "agent", "sessions"),
	}
	roots = append(roots, globDirs(filepath.Join(configRoot, "profiles", "*", "agent", "sessions"))...)
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); dir != "" {
		roots = append(roots, filepath.Join(expandHome(dir), "sessions"))
	}
	if dir := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); dir != "" {
		xdgRoot := filepath.Join(expandHome(dir), "omp")
		roots = append(roots, filepath.Join(xdgRoot, "sessions"))
		roots = append(roots, globDirs(filepath.Join(xdgRoot, "profiles", "*", "sessions"))...)
	}
	return roots
}

func (r *ompRunner) CleanSessions(ctx context.Context, sessionIDs []string) error {
	return removeSessionFromRoots(ctx, ompSessionRoots(), sessionIDs, func(name string, ids map[string]bool) bool {
		return timestampedSessionID(name, ids) != ""
	})
}

func (r *ompRunner) CleanSession(ctx context.Context, sessionID string) error {
	return r.CleanSessions(ctx, []string{sessionID})
}
