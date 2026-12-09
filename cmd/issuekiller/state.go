package main

import (
	"sort"
	"strconv"
	"sync"
)

type GlobalState struct {
	WebhookSecret string `json:"webhookSecret,omitempty"`
}

type IssueMeta struct {
	Number int      `json:"number"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Author string   `json:"author"`
	URL    string   `json:"url"`
	Labels []string `json:"labels"`
}

type CheckResult struct {
	Name        string `json:"name"`
	Cmd         string `json:"cmd"`
	Cwd         string `json:"cwd"`
	OK          bool   `json:"ok"`
	Code        int    `json:"code"`
	TimedOut    bool   `json:"timedOut,omitempty"`
	DurationSec int    `json:"durationSec,omitempty"`
	OutputTail  string `json:"outputTail,omitempty"`
}

type Shot struct {
	Name    string `json:"name"`
	Caption string `json:"caption"`
	URL     string `json:"url"`
	Size    int64  `json:"size,omitempty"`
}

type IssueState struct {
	Phase         string `json:"phase"`
	Plan          string `json:"plan,omitempty"`
	PlanCommentID int64  `json:"planCommentId,omitempty"`
	SessionID     string `json:"sessionId,omitempty"`
	// SessionIDs keeps every session a task created, because codex opens a new
	// thread per stage/fix round. Cleanup deletes all of them, not only the
	// latest SessionID.
	SessionIDs        []string `json:"sessionIds,omitempty"`
	LastCommentID     int64    `json:"lastCommentId,omitempty"`
	ProcessedComments []int64  `json:"processedComments,omitempty"`
	ProcessedFeedback []int64  `json:"processedFeedback,omitempty"`
	ExtraNotes        string   `json:"extraNotes,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	Worktree          string   `json:"worktree,omitempty"`
	PRNumber          int      `json:"prNumber,omitempty"`
	PRURL             string   `json:"prUrl,omitempty"`
	PRCommentID       int64    `json:"prCommentId,omitempty"`
	// MergePromptPending means the CI gate went green but posting the merge
	// invitation failed (a GitHub hiccup). Without the flag the issue would
	// stay on pr_open with no comment to approve, so the next poll reposts it.
	MergePromptPending bool `json:"mergePromptPending,omitempty"`
	// NetworkRetryStage is "plan" or "work" while the poll waits out a network
	// outage before resuming that stage; NetworkRetries counts the attempts
	// already spent and NetworkRetryAt is the earliest next one (RFC3339). The
	// row stays blocked, but the lifecycle label stays on working: no decision
	// is needed until the budget runs out.
	NetworkRetryStage string `json:"networkRetryStage,omitempty"`
	NetworkRetries    int    `json:"networkRetries,omitempty"`
	NetworkRetryAt    string `json:"networkRetryAt,omitempty"`
	// BlockNoticePending means blockIssue could not set the awaiting-approval
	// label or post the failure comment because GitHub was unreachable. The
	// poll reposts it once the API answers, so an issue never sits on
	// agent:working with nothing for the owner to answer.
	BlockNoticePending bool  `json:"blockNoticePending,omitempty"`
	ReviewID           int64 `json:"reviewId,omitempty"`
	ReviewCommentID    int64 `json:"reviewCommentId,omitempty"`
	// ReviewedSHA is the PR head an automatic review already covered, so a
	// redelivered webhook or the next poll cannot restart it.
	ReviewedSHA string `json:"reviewedSha,omitempty"`
	// ReviewPhase tracks a pull request's review separately from Phase: a
	// reviewed PR is not an issue task and must keep its empty phase, but the
	// dashboard still shows "reviewing"/"reviewed"/"reviewfailed" as its own
	// row. "reviewflagged" means the security scan stopped the flow.
	ReviewPhase string `json:"reviewPhase,omitempty"`
	// SecurityRisk is the stricter of the agent's and the deterministic scan's
	// assessment. A malicious PR is labelled and every automatic fix or merge
	// is refused until a human clears it.
	SecurityRisk    string        `json:"securityRisk,omitempty"`
	SecurityReasons []string      `json:"securityReasons,omitempty"`
	Checks          []CheckResult `json:"checks,omitempty"`
	Screenshots     []Shot        `json:"screenshots,omitempty"`
	BlockedReason   string        `json:"blockedReason,omitempty"`
	StatusCommentID int64         `json:"statusCommentId,omitempty"`
	BlockedByCI     bool          `json:"blockedByCI,omitempty"`
	Issue           *IssueMeta    `json:"issue,omitempty"`
	CreatedAt       string        `json:"createdAt,omitempty"`
	UpdatedAt       string        `json:"updatedAt,omitempty"`
	StartedAt       string        `json:"startedAt,omitempty"`
	MergedAt        string        `json:"mergedAt,omitempty"`
	CancelledAt     string        `json:"cancelledAt,omitempty"`
	IssueClosed     bool          `json:"issueClosed,omitempty"`
}

type RepoMeta struct {
	LastPollAt          string   `json:"lastPollAt,omitempty"`
	LastReleaseCheckAt  string   `json:"lastReleaseCheckAt,omitempty"`
	ProcessedDeliveries []string `json:"processedDeliveries,omitempty"`
	SmeeChannel         string   `json:"smeeChannel,omitempty"`
	HookID              int64    `json:"hookId,omitempty"`
	WebhookSecret       string   `json:"webhookSecret,omitempty"`
}

type RepoState struct {
	Issues map[string]*IssueState `json:"issues"`
	Meta   RepoMeta               `json:"meta"`
}

type State struct {
	Version int                   `json:"version"`
	Global  GlobalState           `json:"global"`
	Repos   map[string]*RepoState `json:"repos"`
}

type Store struct {
	mu    sync.Mutex
	state State
	file  string
}

func LoadStore() (*Store, error) {
	store := &Store{file: stateFile()}
	store.state = State{Version: 1, Repos: map[string]*RepoState{}}
	_ = readJSONIfExists(store.file, &store.state)
	if store.state.Repos == nil {
		store.state.Repos = map[string]*RepoState{}
	}
	return store, nil
}

func (s *Store) SaveLocked() error {
	return atomicWriteJSON(s.file, s.state)
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.SaveLocked()
}

func (s *Store) repoLocked(fullName string) *RepoState {
	repo := s.state.Repos[fullName]
	if repo == nil {
		repo = &RepoState{Issues: map[string]*IssueState{}}
		s.state.Repos[fullName] = repo
	}
	if repo.Issues == nil {
		repo.Issues = map[string]*IssueState{}
	}
	return repo
}

func (s *Store) Meta(fullName string) RepoMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repoLocked(fullName).Meta
}

func (s *Store) UpdateMeta(fullName string, fn func(*RepoMeta)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	fn(&repo.Meta)
	_ = s.SaveLocked()
}

// IssueNumbers lists the tracked issue numbers of a repo in ascending order.
// The periodic scans use it instead of listing every open issue on GitHub:
// listing all of them per repo on every 30 s cycle burned the token's hourly
// API quota, and a rate-limited daemon goes blind (no polls, no reactions).
func (s *Store) IssueNumbers(fullName string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.state.Repos[fullName]
	if repo == nil {
		return nil
	}
	numbers := make([]int, 0, len(repo.Issues))
	for key := range repo.Issues {
		number, err := strconv.Atoi(key)
		if err == nil {
			numbers = append(numbers, number)
		}
	}
	sort.Ints(numbers)
	return numbers
}

func (s *Store) Issue(fullName string, number int) IssueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	if issue := repo.Issues[itoa(number)]; issue != nil {
		return *issue
	}
	return IssueState{}
}

func (s *Store) UpdateIssue(fullName string, number int, fn func(*IssueState)) IssueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{Phase: "new", CreatedAt: nowISO()}
		repo.Issues[key] = issue
	}
	fn(issue)
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
	return *issue
}

// SetPRMeta stores the title and body of a pull request without putting it into
// the task phase machine; the scaffolding language is detected from it.
func (s *Store) SetPRMeta(fullName string, number int, meta *IssueMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{Phase: "", CreatedAt: nowISO()}
		repo.Issues[key] = issue
	}
	issue.Issue = meta
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
}

// SetReviewedSHA records the pull request head a review covers. Like SetPRMeta
// it keeps a pull request out of the task phase machine.
func (s *Store) SetReviewedSHA(fullName string, number int, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{Phase: "", CreatedAt: nowISO()}
		repo.Issues[key] = issue
	}
	issue.ReviewedSHA = sha
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
}

// SetReviewPhase records where a pull request's review stands without touching
// Phase, so the dashboard can list reviews as tasks while the issue phase
// machine keeps treating the PR as untracked.
func (s *Store) SetReviewPhase(fullName string, number int, phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{Phase: "", CreatedAt: nowISO()}
		repo.Issues[key] = issue
	}
	issue.ReviewPhase = phase
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
}

// SetSecurityRisk records the review's risk assessment without touching Phase,
// like SetReviewPhase. An empty risk clears the record after a clean re-review.
func (s *Store) SetSecurityRisk(fullName string, number int, risk string, reasons []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{Phase: "", CreatedAt: nowISO()}
		repo.Issues[key] = issue
	}
	issue.SecurityRisk = risk
	issue.SecurityReasons = reasons
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
}

func (s *Store) IsCommentProcessed(fullName string, number int, commentID int64) bool {
	issue := s.Issue(fullName, number)
	for _, id := range issue.ProcessedComments {
		if id == commentID {
			return true
		}
	}
	return false
}

func (s *Store) IsFeedbackProcessed(fullName string, number int, id int64) bool {
	issue := s.Issue(fullName, number)
	for _, seen := range issue.ProcessedFeedback {
		if seen == id {
			return true
		}
	}
	return false
}

func (s *Store) MarkFeedbackProcessed(fullName string, number int, id int64) {
	s.UpdateIssue(fullName, number, func(issue *IssueState) {
		for _, seen := range issue.ProcessedFeedback {
			if seen == id {
				return
			}
		}
		issue.ProcessedFeedback = append(issue.ProcessedFeedback, id)
		if len(issue.ProcessedFeedback) > 500 {
			issue.ProcessedFeedback = issue.ProcessedFeedback[len(issue.ProcessedFeedback)-500:]
		}
	})
}

type StoredIssue struct {
	Repo   string
	Number int
	State  IssueState
}

// Snapshot copies every tracked issue for the web dashboard.
func (s *Store) Snapshot() []StoredIssue {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StoredIssue, 0)
	for name, repo := range s.state.Repos {
		for key, issue := range repo.Issues {
			number, err := strconv.Atoi(key)
			if err != nil {
				continue
			}
			out = append(out, StoredIssue{Repo: name, Number: number, State: *issue})
		}
	}
	return out
}

// MarkComments records the comment watermark without turning an unknown issue
// into a task (UpdateIssue would give it phase "new").
func (s *Store) MarkComments(fullName string, number int, ids []int64, last int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	key := itoa(number)
	issue := repo.Issues[key]
	if issue == nil {
		issue = &IssueState{}
		repo.Issues[key] = issue
	}
	issue.ProcessedComments = ids
	issue.LastCommentID = last
	issue.UpdatedAt = nowISO()
	_ = s.SaveLocked()
}

// IssueByPR finds the tracked issue whose open PR matches prNumber.
func (s *Store) IssueByPR(fullName string, prNumber int) (int, IssueState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo := s.repoLocked(fullName)
	for key, issue := range repo.Issues {
		if issue.PRNumber != prNumber {
			continue
		}
		number, err := strconv.Atoi(key)
		if err != nil {
			continue
		}
		return number, *issue, true
	}
	return 0, IssueState{}, false
}

func (s *Store) MarkCommentProcessed(fullName string, number int, commentID int64) {
	s.UpdateIssue(fullName, number, func(issue *IssueState) {
		for _, id := range issue.ProcessedComments {
			if id == commentID {
				issue.LastCommentID = commentID
				return
			}
		}
		issue.ProcessedComments = append(issue.ProcessedComments, commentID)
		if len(issue.ProcessedComments) > 500 {
			issue.ProcessedComments = issue.ProcessedComments[len(issue.ProcessedComments)-500:]
		}
		issue.LastCommentID = commentID
	})
}

func (s *Store) IsDeliveryProcessed(fullName, delivery string) bool {
	if delivery == "" {
		return false
	}
	meta := s.Meta(fullName)
	for _, id := range meta.ProcessedDeliveries {
		if id == delivery {
			return true
		}
	}
	return false
}

func (s *Store) MarkDeliveryProcessed(fullName, delivery string) {
	if delivery == "" {
		return
	}
	s.UpdateMeta(fullName, func(meta *RepoMeta) {
		for _, id := range meta.ProcessedDeliveries {
			if id == delivery {
				return
			}
		}
		meta.ProcessedDeliveries = append(meta.ProcessedDeliveries, delivery)
		if len(meta.ProcessedDeliveries) > 1000 {
			meta.ProcessedDeliveries = meta.ProcessedDeliveries[len(meta.ProcessedDeliveries)-1000:]
		}
	})
}

func (s *Store) GlobalSecret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Global.WebhookSecret
}

func (s *Store) SetGlobalSecret(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Global.WebhookSecret = secret
	_ = s.SaveLocked()
}
