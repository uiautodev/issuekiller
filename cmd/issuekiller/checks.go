package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type CheckSpec struct {
	Name       string `json:"name"`
	Cmd        string `json:"cmd"`
	Cwd        string `json:"cwd"`
	TimeoutSec int    `json:"timeoutSec"`
}

type ChecksFile struct {
	Checks []CheckSpec `json:"checks"`
}

var safeFileName = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func detectDefaultChecks(worktree string) []CheckSpec {
	checks := make([]CheckSpec, 0, 4)
	if fileExists(filepath.Join(worktree, "go.mod")) {
		checks = append(checks,
			CheckSpec{Name: "go test", Cmd: "go test ./...", Cwd: ".", TimeoutSec: 900},
			CheckSpec{Name: "go vet", Cmd: "go vet ./...", Cwd: ".", TimeoutSec: 300},
		)
	}
	if fileExists(filepath.Join(worktree, "frontend", "package.json")) {
		checks = append(checks, CheckSpec{
			Name: "frontend install", Cmd: "npm install --no-audit --no-fund", Cwd: "frontend", TimeoutSec: 900,
		})
		checks = append(checks,
			CheckSpec{Name: "frontend check", Cmd: "npm run check", Cwd: "frontend", TimeoutSec: 600},
			CheckSpec{Name: "frontend build", Cmd: "npm run build", Cwd: "frontend", TimeoutSec: 900},
		)
	} else if path := filepath.Join(worktree, "package.json"); fileExists(path) {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if readJSONIfExists(path, &pkg) && pkg.Scripts["test"] != "" {
			checks = append(checks, CheckSpec{Name: "npm test", Cmd: "npm test", Cwd: ".", TimeoutSec: 900})
		}
	}
	return checks
}

func loadChecks(worktree, runDir string, log *Logger) []CheckSpec {
	var file ChecksFile
	if readJSONIfExists(filepath.Join(runDir, "checks.json"), &file) && len(file.Checks) > 0 {
		checks := make([]CheckSpec, 0, len(file.Checks))
		for _, check := range file.Checks {
			if strings.TrimSpace(check.Cmd) == "" {
				continue
			}
			if check.Name == "" {
				check.Name = check.Cmd
			}
			if check.Cwd == "" {
				check.Cwd = "."
			}
			if check.TimeoutSec <= 0 {
				check.TimeoutSec = 600
			}
			checks = append(checks, check)
		}
		if len(checks) > 0 {
			return checks
		}
	}
	checks := detectDefaultChecks(worktree)
	if len(checks) == 0 {
		checks = []CheckSpec{{Name: "no checks detected", Cmd: "true", Cwd: ".", TimeoutSec: 30}}
	}
	if log != nil {
		names := make([]string, 0, len(checks))
		for _, check := range checks {
			names = append(names, check.Cmd)
		}
		log.Warn("checks.json missing, using detected defaults: %s", strings.Join(names, " | "))
	}
	return checks
}

func runChecks(ctx context.Context, checks []CheckSpec, worktree, runDir string, env []string, log *Logger) ([]CheckResult, bool) {
	logDir := filepath.Join(runDir, "checks")
	_ = os.MkdirAll(logDir, 0o755)
	results := make([]CheckResult, 0, len(checks))
	allOK := true

	for _, check := range checks {
		cwd := filepath.Join(worktree, check.Cwd)
		if log != nil {
			log.Info("check start: %s (%s)", check.Name, check.Cmd)
		}
		started := time.Now()
		result, err := runShell(ctx, check.Cmd, CmdOptions{
			Cwd:          cwd,
			Env:          env,
			Timeout:      time.Duration(check.TimeoutSec) * time.Second,
			AllowFailure: true,
		})
		duration := int(time.Since(started).Seconds())
		ok := err == nil && result.Code == 0
		if !ok {
			allOK = false
		}
		_ = os.WriteFile(
			filepath.Join(logDir, safeFileName.ReplaceAllString(check.Name, "_")+".log"),
			[]byte(fmt.Sprintf("$ %s\ncwd: %s\nexit: %d\n\n%s\n%s\n", check.Cmd, check.Cwd, result.Code, result.Stdout, result.Stderr)),
			0o644,
		)
		if log != nil {
			status := "pass"
			if !ok {
				status = "FAIL"
			}
			log.Info("check %s: %s (%ds)", status, check.Name, duration)
		}
		results = append(results, CheckResult{
			Name:        check.Name,
			Cmd:         check.Cmd,
			Cwd:         check.Cwd,
			OK:          ok,
			Code:        result.Code,
			TimedOut:    result.TimedOut,
			DurationSec: duration,
			OutputTail:  tailString(result.Stdout+"\n"+result.Stderr, 60),
		})
	}
	return results, allOK
}

// checksSummary is the compact form used in comments and PR bodies: a count
// plus one short label per check, never the raw command with its run paths.
func checksSummary(lang string, results []CheckResult) string {
	if len(results) == 0 {
		return ""
	}
	failed := 0
	for _, item := range results {
		if !item.OK {
			failed++
		}
	}
	head := scaffoldText(lang, "checks.pass", len(results))
	if failed > 0 {
		head = scaffoldText(lang, "checks.fail", failed, len(results))
	}
	lines := []string{head}
	for _, item := range results {
		icon := "✅"
		if !item.OK {
			icon = "❌"
		}
		lines = append(lines, fmt.Sprintf("- %s %s", icon, checkLabel(item)))
	}
	return strings.Join(lines, "\n")
}

// checkLabel prefers the human name from checks.json and falls back to a
// shortened command when the agent did not provide one.
func checkLabel(item CheckResult) string {
	if name := strings.TrimSpace(item.Name); name != "" {
		return name
	}
	fields := strings.Fields(item.Cmd)
	if len(fields) == 0 {
		return "check"
	}
	if len(fields) >= 2 && fields[1] == "-e" {
		return "node -e"
	}
	parts := make([]string, 0, 3)
	for _, field := range fields {
		if strings.HasPrefix(field, "-") {
			continue
		}
		if strings.Contains(field, "/") {
			field = filepath.Base(field)
		}
		parts = append(parts, field)
		if len(parts) == 3 {
			break
		}
	}
	label := strings.Join(parts, " ")
	if len([]rune(label)) > 60 {
		label = string([]rune(label)[:60]) + "…"
	}
	return label
}

// checkConclusionGreen reports whether a completed check run passed.
func checkConclusionGreen(conclusion string) bool {
	switch conclusion {
	case "success", "neutral", "skipped":
		return true
	}
	return false
}

// checksAllGreen reports whether every check run finished successfully.
func checksAllGreen(runs CheckRuns) bool {
	if len(runs.CheckRuns) == 0 {
		return false
	}
	for _, run := range runs.CheckRuns {
		conclusion := ""
		if run.Conclusion != nil {
			conclusion = *run.Conclusion
		}
		if run.Status != "completed" || !checkConclusionGreen(conclusion) {
			return false
		}
	}
	return true
}
