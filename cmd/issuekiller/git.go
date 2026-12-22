package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type LocalRepo struct {
	Dir          string
	HTTPSURL     string
	Base         string
	WorktreeRoot string
	// proxy, identity and token rebuild the git environment per operation.
	// The bot token rotates (GH refreshes it on 401), so an environment
	// captured at startup would keep authenticating git with an expired
	// token. token is a live source: GH.currentToken in production.
	proxy    *Proxy
	identity User
	token    func() string
	// refresh rotates the token after git itself met an expired one; it is
	// GH.refreshAfterUnauthorized in production and nil in tests.
	refresh func(ctx context.Context, failed string) (string, error)
}

// gitEnvWithToken builds the git environment and returns the credential used
// in it, so a 401 refresh is keyed to the failed attempt.
func (l *LocalRepo) gitEnvWithToken() ([]string, string) {
	token := ""
	if l.token != nil {
		token = l.token()
	}
	return buildGitEnv(l.proxy, token, l.identity), token
}

func (l *LocalRepo) gitEnv() []string {
	env, _ := l.gitEnvWithToken()
	return env
}

func (l *LocalRepo) refreshToken(ctx context.Context, failed string) bool {
	if l.refresh == nil || l.token == nil {
		return false
	}
	token, err := l.refresh(ctx, failed)
	if err != nil {
		live := l.token()
		return live != "" && live != failed
	}
	return token != "" && token != failed
}

// gitAuthFailed tells an expired-token failure from any other git error. The
// token is a one-shot extraheader, so GitHub answers 401; with
// GIT_TERMINAL_PROMPT=0 git can also turn that into a username prompt.
func gitAuthFailed(result CmdResult) bool {
	text := strings.ToLower(result.Stderr)
	for _, marker := range []string{
		"returned error: 401",
		"401 unauthorized",
		"authentication failed",
		"could not read username",
		"terminal prompts disabled",
		"invalid username or password",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// gitWithAuthRetry runs one git command and retries it once with a rebuilt
// environment when the failure was an expired token. The factory captures the
// exact credential used by the failed attempt.
func gitWithAuthRetry(ctx context.Context, cwd string, env func() ([]string, string), rotate func(context.Context, string) bool, timeout time.Duration, allowFailure bool, args ...string) (CmdResult, error) {
	git, err := gitBinary()
	if err != nil {
		return CmdResult{}, err
	}
	firstEnv, failedToken := env()
	opts := CmdOptions{Cwd: cwd, Env: firstEnv, Timeout: timeout, AllowFailure: allowFailure}
	result, err := runCmd(ctx, git, args, opts)
	if result.Code == 0 || !gitAuthFailed(result) || rotate == nil || !rotate(ctx, failedToken) {
		return result, err
	}
	opts.Env, _ = env()
	return runCmd(ctx, git, args, opts)
}

func gitBinary() (string, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("git not found in PATH: %w", err)
	}
	return path, nil
}

func buildGitEnv(proxy *Proxy, token string, identity User) []string {
	overrides := map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	entries := make([][2]string, 0, 3)
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		entries = append(entries, [2]string{"http.https://github.com/.extraheader", "AUTHORIZATION: basic " + basic})
	}
	entries = append(entries, gitProxyEntries(proxy)...)
	overrides["GIT_CONFIG_COUNT"] = itoa(len(entries))
	for index, entry := range entries {
		overrides[fmt.Sprintf("GIT_CONFIG_KEY_%d", index)] = entry[0]
		overrides[fmt.Sprintf("GIT_CONFIG_VALUE_%d", index)] = entry[1]
	}
	if identity.Login != "" {
		overrides["GIT_AUTHOR_NAME"] = identity.DisplayName()
		overrides["GIT_AUTHOR_EMAIL"] = identity.NoreplyEmail()
		overrides["GIT_COMMITTER_NAME"] = identity.DisplayName()
		overrides["GIT_COMMITTER_EMAIL"] = identity.NoreplyEmail()
	}
	return mergeEnv(os.Environ(), overrides, "GH_TOKEN", "GITHUB_TOKEN")
}

func resolveRepo(ctx context.Context, repo RepoConfig, info RepoInfo, identity User, token func() string, refresh func(ctx context.Context, failed string) (string, error), proxy *Proxy) (*LocalRepo, error) {
	httpsURL := fmt.Sprintf("https://github.com/%s.git", repo.FullName)
	cloneDir := filepath.Join(reposDir(), repo.Owner+"-"+repo.Name)
	worktreeRoot := repo.WorktreeRoot
	if worktreeRoot == "" {
		worktreeRoot = filepath.Join(treesDir(), repo.Owner+"-"+repo.Name)
	}
	local := &LocalRepo{
		Dir:          cloneDir,
		HTTPSURL:     httpsURL,
		Base:         info.DefaultBranch,
		WorktreeRoot: worktreeRoot,
		proxy:        proxy,
		identity:     identity,
		token:        token,
		refresh:      refresh,
	}
	if err := os.MkdirAll(reposDir(), 0o755); err != nil {
		return nil, err
	}

	if _, err := os.Stat(filepath.Join(cloneDir, ".git")); err != nil {
		if entries, readErr := os.ReadDir(cloneDir); readErr == nil && len(entries) > 0 {
			return nil, fmt.Errorf("managed clone path exists but is not a git repository: %s", cloneDir)
		}
		// The clone can run for 15 minutes; use the same live token and auth
		// retry as every other daemon git operation instead of a startup
		// snapshot.
		result, runErr := gitWithAuthRetry(ctx, reposDir(), local.gitEnvWithToken, local.refreshToken, 15*time.Minute, false,
			"clone", httpsURL, cloneDir)
		if runErr != nil {
			return nil, fmt.Errorf("clone %s: %w (%s)", repo.FullName, runErr, tailString(result.Stderr, 10))
		}
	} else {
		git, err := gitBinary()
		if err != nil {
			return nil, err
		}
		_, _ = runCmd(ctx, git, []string{"remote", "set-url", "origin", httpsURL}, CmdOptions{
			Cwd:          cloneDir,
			Env:          local.gitEnv(),
			Timeout:      30 * time.Second,
			AllowFailure: true,
		})
	}

	if err := os.MkdirAll(worktreeRoot, 0o755); err != nil {
		return nil, err
	}

	return local, nil
}

func gitRun(ctx context.Context, local *LocalRepo, timeout time.Duration, allowFailure bool, args ...string) (CmdResult, error) {
	return gitWithAuthRetry(ctx, local.Dir, local.gitEnvWithToken, local.refreshToken, timeout, allowFailure, args...)
}

func fetchBase(ctx context.Context, local *LocalRepo) error {
	_, err := gitRun(ctx, local, 5*time.Minute, false,
		"fetch", local.HTTPSURL, fmt.Sprintf("+%s:refs/remotes/origin/%s", local.Base, local.Base))
	return err
}

func createWorktree(ctx context.Context, local *LocalRepo, issueNumber int, key string) (string, string, error) {
	branch := fmt.Sprintf("agent/issue-%d-%s", issueNumber, key)
	dir := filepath.Join(local.WorktreeRoot, fmt.Sprintf("issue-%d-%s", issueNumber, key))
	if err := os.MkdirAll(local.WorktreeRoot, 0o755); err != nil {
		return "", "", err
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return dir, branch, nil
	}
	exists, _ := gitRun(ctx, local, 30*time.Second, true, "rev-parse", "--verify", "refs/heads/"+branch)
	if exists.Code == 0 {
		_, err := gitRun(ctx, local, 2*time.Minute, false, "worktree", "add", dir, branch)
		return dir, branch, err
	}
	_, err := gitRun(ctx, local, 2*time.Minute, false, "worktree", "add", "-b", branch, dir, "origin/"+local.Base)
	return dir, branch, err
}

func createDetachedWorktree(ctx context.Context, local *LocalRepo, suffix string) (string, error) {
	dir := filepath.Join(tmpDir(), fmt.Sprintf("plan-%s-%d", suffix, time.Now().UnixNano()))
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	_, err := gitRun(ctx, local, 2*time.Minute, false, "worktree", "add", "--detach", dir, "origin/"+local.Base)
	return dir, err
}

// fetchPullRequestHead fetches refs/pull/<n>/head into a local ref. GitHub
// exposes that ref for fork pull requests too, which the branch name cannot.
func fetchPullRequestHead(ctx context.Context, local *LocalRepo, number int) (string, error) {
	ref := fmt.Sprintf("refs/remotes/pr/%d", number)
	_, err := gitRun(ctx, local, 5*time.Minute, false,
		"fetch", local.HTTPSURL, fmt.Sprintf("+refs/pull/%d/head:%s", number, ref))
	if err != nil {
		return "", err
	}
	return ref, nil
}

// createDetachedWorktreeAt checks out an arbitrary ref for a read-only task
// such as a pull request review.
func createDetachedWorktreeAt(ctx context.Context, local *LocalRepo, suffix, ref string) (string, error) {
	dir := filepath.Join(tmpDir(), fmt.Sprintf("%s-%d", suffix, time.Now().UnixNano()))
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	_, err := gitRun(ctx, local, 2*time.Minute, false, "worktree", "add", "--detach", dir, ref)
	return dir, err
}

// createWorktreeFromRef creates a real branch at ref inside the repo's worktree
// root, for edits that will be pushed back to a pull request.
func createWorktreeFromRef(ctx context.Context, local *LocalRepo, branch, ref string) (string, error) {
	dir := filepath.Join(local.WorktreeRoot, branch)
	if err := os.MkdirAll(local.WorktreeRoot, 0o755); err != nil {
		return "", err
	}
	if _, err := gitRun(ctx, local, 2*time.Minute, false, "worktree", "add", "-b", branch, dir, ref); err != nil {
		return "", err
	}
	return dir, nil
}

func removeWorktree(ctx context.Context, local *LocalRepo, dir string, force bool) {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, dir)
	_, _ = gitRun(ctx, local, 2*time.Minute, true, args...)
	// git can refuse while a killed agent's children still hold files; make
	// sure a cancelled issue does not leave its checkout behind.
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		root := filepath.Clean(treesDir()) + string(os.PathSeparator)
		if strings.HasPrefix(filepath.Clean(dir)+string(os.PathSeparator), root) {
			_ = os.RemoveAll(dir)
		}
	}
	_, _ = gitRun(ctx, local, 1*time.Minute, true, "worktree", "prune")
}

// gitWorktree runs git inside a worktree rather than the managed clone.
func gitWorktree(ctx context.Context, dir string, env []string, timeout time.Duration, allowFailure bool, args ...string) (CmdResult, error) {
	git, err := gitBinary()
	if err != nil {
		return CmdResult{}, err
	}
	return runCmd(ctx, git, args, CmdOptions{
		Cwd:          dir,
		Env:          env,
		Timeout:      timeout,
		AllowFailure: allowFailure,
	})
}

// conflictedFiles lists the files git left with merge conflicts.
func conflictedFiles(ctx context.Context, dir string, env []string) []string {
	output := gitOutput(ctx, dir, env, time.Minute, "diff", "--name-only", "--diff-filter=U")
	if output == "" {
		return nil
	}
	lines := strings.Split(output, "\n")
	files := make([]string, 0, len(lines))
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files
}

func gitStatus(ctx context.Context, dir string, env []string) string {
	git, err := gitBinary()
	if err != nil {
		return ""
	}
	result, _ := runCmd(ctx, git, []string{"status", "--porcelain"}, CmdOptions{
		Cwd:          dir,
		Env:          env,
		Timeout:      30 * time.Second,
		AllowFailure: true,
	})
	return strings.TrimSpace(result.Stdout)
}

func commitAll(ctx context.Context, dir string, env []string, message string) error {
	if gitStatus(ctx, dir, env) == "" {
		return nil
	}
	git, err := gitBinary()
	if err != nil {
		return err
	}
	if _, err := runCmd(ctx, git, []string{"add", "-A"}, CmdOptions{Cwd: dir, Env: env, Timeout: time.Minute}); err != nil {
		return err
	}
	_, err = runCmd(ctx, git, []string{"commit", "-m", message}, CmdOptions{Cwd: dir, Env: env, Timeout: time.Minute})
	return err
}

func gitOutput(ctx context.Context, dir string, env []string, timeout time.Duration, args ...string) string {
	git, err := gitBinary()
	if err != nil {
		return ""
	}
	result, _ := runCmd(ctx, git, args, CmdOptions{
		Cwd:          dir,
		Env:          env,
		Timeout:      timeout,
		AllowFailure: true,
	})
	return strings.TrimSpace(result.Stdout)
}

func logSinceBase(ctx context.Context, dir string, local *LocalRepo) string {
	return gitOutput(ctx, dir, local.gitEnv(), time.Minute, "log", "--oneline", "origin/"+local.Base+"..HEAD")
}

func diffStat(ctx context.Context, dir string, local *LocalRepo) string {
	return gitOutput(ctx, dir, local.gitEnv(), time.Minute, "diff", "--stat", "origin/"+local.Base+"...HEAD")
}

func changedFiles(ctx context.Context, dir string, local *LocalRepo) []string {
	output := gitOutput(ctx, dir, local.gitEnv(), time.Minute, "diff", "--name-only", "origin/"+local.Base+"...HEAD")
	if output == "" {
		return nil
	}
	lines := strings.Split(output, "\n")
	files := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			files = append(files, strings.TrimSpace(line))
		}
	}
	return files
}

func pushBranch(ctx context.Context, dir string, local *LocalRepo, branch string) error {
	return pushBranchTo(ctx, dir, local.HTTPSURL, local.gitEnvWithToken, local.refreshToken, branch, branch)
}

// syncWorktreeBranch fast-forwards a worktree to its branch head before it
// starts editing. Two daemon paths (an issue revision and a PR review fix) push
// the same branch, so a worktree created earlier can be behind and its push
// would be rejected as a non-fast-forward. Nothing else rewrites these branches,
// so a fast-forward is enough and a diverged history is reported instead of
// force-pushed. The fetch goes through gitWithAuthRetry so it follows the live
// token like every other daemon git operation.
func syncWorktreeBranch(ctx context.Context, dir, remoteURL string, env func() ([]string, string), rotate func(context.Context, string) bool, branch string) error {
	remoteRef := "refs/remotes/origin/" + branch
	result, err := gitWithAuthRetry(ctx, dir, env, rotate, 5*time.Minute, true,
		"fetch", remoteURL, fmt.Sprintf("+refs/heads/%s:%s", branch, remoteRef))
	if err != nil {
		return err
	}
	// No remote branch yet (or the fetch failed): the caller's push reports the
	// real problem, and a first revision has nothing to fast-forward to.
	if result.Code != 0 {
		return nil
	}
	currentEnv, _ := env()
	if gitOutput(ctx, dir, currentEnv, time.Minute, "rev-parse", "--verify", remoteRef) == "" {
		return nil
	}
	merge, err := gitWorktree(ctx, dir, currentEnv, 2*time.Minute, true, "merge", "--ff-only", remoteRef)
	if err != nil {
		return err
	}
	if merge.Code != 0 {
		return fmt.Errorf("branch %s moved and cannot be fast-forwarded: %s",
			branch, strings.TrimSpace(merge.Stderr))
	}
	return nil
}

// pushBranchTo pushes a local branch to an explicit remote ref. The remote may
// be another repository: a pull request head that lives in a fork the author
// opened for maintainers, where local and remote branch names differ. When the
// remote branch moved ahead (a non-fast-forward rejection), the remote head is
// merged into the local branch and the push retried; a conflicting merge is
// aborted and reported so the worktree is left clean.
func pushBranchTo(ctx context.Context, dir, remoteURL string, env func() ([]string, string), rotate func(context.Context, string) bool, localBranch, remoteBranch string) error {
	const maxMergeAttempts = 2
	refspec := localBranch + ":" + remoteBranch
	for attempt := 0; ; attempt++ {
		result, err := gitWithAuthRetry(ctx, dir, env, rotate, 10*time.Minute, false, "push", remoteURL, refspec)
		if err == nil {
			return nil
		}
		if !pushRejectedBehindRemote(result) || attempt >= maxMergeAttempts {
			return err
		}
		if mergeErr := mergeRemoteBranchForPush(ctx, dir, remoteURL, env, rotate, remoteBranch); mergeErr != nil {
			return fmt.Errorf("%w; auto-merge %s before retrying push: %v", err, remoteBranch, mergeErr)
		}
	}
}

// pushRejectedBehindRemote reports whether git refused a push because the
// remote branch has commits the local branch does not. Protected-branch and
// hook rejections carry "[remote rejected]" and must not trigger a merge.
func pushRejectedBehindRemote(result CmdResult) bool {
	if !strings.Contains(result.Stderr, "[rejected]") {
		return false
	}
	return strings.Contains(result.Stderr, "(fetch first)") || strings.Contains(result.Stderr, "(non-fast-forward)")
}

// mergeRemoteBranchForPush fetches remoteBranch from remoteURL and merges it
// into the worktree's current branch. A merge that conflicts is aborted so the
// caller's worktree stays clean and the conflict is surfaced as an error.
func mergeRemoteBranchForPush(ctx context.Context, dir, remoteURL string, env func() ([]string, string), rotate func(context.Context, string) bool, remoteBranch string) error {
	result, err := gitWithAuthRetry(ctx, dir, env, rotate, 5*time.Minute, true, "fetch", remoteURL, "+refs/heads/"+remoteBranch)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", remoteBranch, err)
	}
	if result.Code != 0 {
		return fmt.Errorf("fetch %s: git exited %d: %s", remoteBranch, result.Code, tailString(result.Stderr, 10))
	}
	currentEnv, _ := env()
	merge, err := gitWorktree(ctx, dir, currentEnv, 2*time.Minute, true,
		"merge", "--no-edit", "-m", fmt.Sprintf("Merge remote-tracking branch '%s'", remoteBranch), "FETCH_HEAD")
	if err != nil {
		return fmt.Errorf("merge %s: %w", remoteBranch, err)
	}
	if merge.Code != 0 {
		_, _ = gitWorktree(ctx, dir, currentEnv, time.Minute, true, "merge", "--abort")
		return fmt.Errorf("merge %s: %s", remoteBranch, tailString(firstNonEmpty(merge.Stderr, merge.Stdout), 10))
	}
	return nil
}

func deleteLocalBranch(ctx context.Context, local *LocalRepo, branch string) {
	_, _ = gitRun(ctx, local, time.Minute, true, "branch", "-D", branch)
}

func headSHA(ctx context.Context, dir string, env []string) string {
	return gitOutput(ctx, dir, env, time.Minute, "rev-parse", "HEAD")
}
