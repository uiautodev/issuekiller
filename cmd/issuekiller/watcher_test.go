package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldStateDir := stateDirOverride
	stateDirOverride = dir
	t.Cleanup(func() { stateDirOverride = oldStateDir })
	if err := ensureDirs(); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.UpdateIssue("me/app", 7, func(state *IssueState) {
		state.Phase = "awaiting_approval"
		state.Plan = "do it"
		state.PlanCommentID = 42
	})
	store.MarkCommentProcessed("me/app", 7, 99)

	reloaded, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	issue := reloaded.Issue("me/app", 7)
	if issue.Phase != "awaiting_approval" || issue.PlanCommentID != 42 {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	if !reloaded.IsCommentProcessed("me/app", 7, 99) {
		t.Fatal("comment should be marked processed")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal("state file missing")
	}
}

// A reviewed PR's head must survive a restart (the dedup key for automatic
// reviews) while staying out of the task phase machine.
func TestSetReviewedSHARoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldStateDir := stateDirOverride
	stateDirOverride = dir
	t.Cleanup(func() { stateDirOverride = oldStateDir })
	if err := ensureDirs(); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.SetReviewedSHA("me/app", 12, "abc123")

	reloaded, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	issue := reloaded.Issue("me/app", 12)
	if issue.ReviewedSHA != "abc123" {
		t.Fatalf("ReviewedSHA = %q, want abc123", issue.ReviewedSHA)
	}
	if issue.Phase != "" {
		t.Fatalf("a pull request tracked for review has phase %q, want none", issue.Phase)
	}
}

func TestSetReviewPhaseRoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldStateDir := stateDirOverride
	stateDirOverride = dir
	t.Cleanup(func() { stateDirOverride = oldStateDir })
	if err := ensureDirs(); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	store.SetReviewPhase("me/app", 12, "reviewing")

	reloaded, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	issue := reloaded.Issue("me/app", 12)
	if issue.ReviewPhase != "reviewing" {
		t.Fatalf("ReviewPhase = %q, want reviewing", issue.ReviewPhase)
	}
	if issue.Phase != "" {
		t.Fatalf("a reviewed pull request has phase %q, want none", issue.Phase)
	}
}

func TestRetryFetchSurvivesATransientFailure(t *testing.T) {
	calls := 0
	err := retryFetch(context.Background(), NewSilentLogger(), "fetch comment 1", 4, 0, func() error {
		calls++
		if calls < 3 {
			return errors.New("TLS handshake timeout")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryFetch = %v, want success on the third try", err)
	}
	if calls != 3 {
		t.Fatalf("attempts = %d, want 3", calls)
	}
}

func TestRetryFetchGivesUpAfterEveryAttempt(t *testing.T) {
	calls := 0
	err := retryFetch(context.Background(), NewSilentLogger(), "fetch comment 1", 3, 0, func() error {
		calls++
		return errors.New("context deadline exceeded")
	})
	if err == nil {
		t.Fatal("retryFetch must return the last error")
	}
	if calls != 3 {
		t.Fatalf("attempts = %d, want 3", calls)
	}
}

func TestRetryFetchStopsWithTheStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	if err := retryFetch(ctx, NewSilentLogger(), "fetch comment 1", 4, 0, func() error {
		calls++
		return errors.New("context canceled")
	}); err == nil {
		t.Fatal("a canceled context must not report success")
	}
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1 after the stream ended", calls)
	}
}
