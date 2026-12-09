package main

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// A network outage is not a failed task: the plan or implementation never ran,
// and the proxy coming back is enough to continue. The poll reschedules those
// two first-pass stages with a bounded backoff instead of parking the issue
// until the owner notices that agent:working has been lying for hours.
const (
	networkRetryAttempts = 5
	networkRetryBase     = time.Minute
	networkRetryCap      = 15 * time.Minute
)

// networkRetryDelay returns the wait before the attempt that follows the given
// one: 1, 2, 4, 8, 15 minutes, capped so a long outage does not push the next
// try out by hours.
func networkRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := networkRetryBase << (attempt - 1)
	if delay <= 0 || delay > networkRetryCap {
		return networkRetryCap
	}
	return delay
}

// networkFailureMarkers catch the outages the coding agents report as text
// instead of a typed error: opencode ends the run with an ETIMEDOUT event, the
// CLIs put proxy/DNS failures on stderr. The list stays narrow on purpose — a
// timeout of the stage itself ("coding agent timed out") must stay a real
// failure, not something an automatic retry can fix.
var networkFailureMarkers = []string{
	"etimedout",
	"econnrefused",
	"econnreset",
	"enetunreach",
	"ehostunreach",
	"unable to connect",
	"connection refused",
	"connection reset",
	"connection timed out",
	"connect: operation timed out",
	"host is down",
	"network is unreachable",
	"no route to host",
	"no such host",
	"temporary failure in name resolution",
	"i/o timeout",
	"tls handshake timeout",
	"proxyconnect",
	"dial tcp",
	"dial socks5",
	"could not resolve host",
	"could not resolve proxy",
	"failed to connect",
	"connection closed by",
}

// isNetworkFailure reports whether err is a connectivity problem rather than a
// failure of the work itself. Cancellation is never retried, and neither is a
// stage timeout: the agent was reachable, it just took too long.
func isNetworkFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	// net.Error also matches context.DeadlineExceeded (and os deadline
	// errors), so a job deadline wrapped by a future call site would look like
	// an outage. A real HTTP timeout is a *url.Error and was already accepted
	// above.
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	for _, target := range []error{
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.EPIPE,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	text := strings.ToLower(err.Error())
	for _, marker := range networkFailureMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// networkRetryStage maps a failure to the stage the poll may resume. Only the
// long first-pass stages qualify: their input is fully described by the issue
// and the approved plan, and both start idempotently (the plan worktree is
// detached, the issue worktree is reused). A revise failure carries feedback
// that lives only in the trigger, and a merge failure has a PR whose checks
// retryBlockedCI already watches, so neither is reconstructed here. Steps that
// run after the agent already changed the worktree are excluded as well: a
// "push:" or "create PR:" outage would otherwise spend the attempt budget on
// full implementation runs that start a fresh session and can add a second
// round of changes.
func networkRetryStage(st IssueState, err error) string {
	if !isNetworkFailure(err) || !networkRetryableStep(err) {
		return ""
	}
	switch st.Phase {
	case "planning":
		return "plan"
	case "implementing":
		if st.PRNumber == 0 {
			return "work"
		}
	}
	return ""
}

// networkRetryableStep reports whether the failed step may be replayed from the
// top without repeating work that already landed. The agent, fetch and list
// steps only read or rebuild their own state; commit, push, PR creation, the
// self-review repair and posting the plan happen after the work.
func networkRetryableStep(err error) bool {
	text := strings.ToLower(err.Error())
	for _, step := range []string{
		"post plan:",
		"self-review repair:",
		"commit:",
		"push:",
		"create pr:",
	} {
		if strings.Contains(text, step) {
			return false
		}
	}
	return true
}

// networkRetryDue reports whether the backoff has elapsed. A missing or
// unreadable timestamp retries now: the alternative is a row that never moves.
func networkRetryDue(st IssueState, now time.Time) bool {
	if st.NetworkRetryAt == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339, st.NetworkRetryAt)
	if err != nil {
		return true
	}
	return !now.Before(at)
}

// clearNetworkRetry drops the retry bookkeeping once the stage leaves the
// blocked retry state or succeeds. Without it, a retry job that parks on failed
// checks or an unreproducible bug (or a successful retry whose PR the CI settle
// blocks) leaves the stage armed, so the next scan reruns the work up to the
// budget and posts a misleading "network did not come back" notice.
func clearNetworkRetry(state *IssueState) {
	state.NetworkRetryStage = ""
	state.NetworkRetries = 0
	state.NetworkRetryAt = ""
	state.BlockNoticePending = false
}
