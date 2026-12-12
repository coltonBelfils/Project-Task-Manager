package link

import (
	"testing"
	"time"

	"ptm/internal/link/runner"
)

// A runner that reports a rate limit without a reset time gets one from its text (PTM-425).
func TestWithResumeAt(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	quota := runner.RunStatus{State: runner.StateRateLimited, Error: "You have reached your Antigravity quota for this period.",
		Excerpt: "⚠ Individual quota reached. Resets in 29h16m."}
	if got := withResumeAt(quota, now).ResumeAt; got != "2026-12-12T17:16:00Z" {
		t.Fatalf("resume_at %q", got)
	}
	quota.ResumeAt = "2026-12-11T13:00:00Z"
	if got := withResumeAt(quota, now).ResumeAt; got != "2026-12-11T13:00:00Z" {
		t.Fatalf("the runner's own resume_at was replaced: %q", got)
	}
	ran := runner.RunStatus{State: runner.StateIdle, Excerpt: "the cache resets in 2h"}
	if got := withResumeAt(ran, now).ResumeAt; got != "" {
		t.Fatalf("resume_at on a run that is not rate limited: %q", got)
	}
}
