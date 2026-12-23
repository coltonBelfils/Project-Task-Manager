package link

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/link/runner"
)

func TestClassifyFailureAndParseHook(t *testing.T) {
	now := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		provider        string
		raw             string
		wantEvent       string
		wantRateLimited bool
		wantNoteHas     []string
		wantNoteNo      []string
		wantResumeAt    string
	}{
		{
			name:            "claude_stop_failure_clock_tz",
			provider:        "claude",
			raw:             `{"hook_event_name":"StopFailure","session_id":"s1","cwd":"/","error":"rate_limit","error_details":"You hit your limit · resets 5pm (America/New_York). bearer ptm_secret1234567890abcdef user@example.com","last_assistant_message":"my secret prompt"}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"rate_limit", "resets at 22:00 UTC"},
			wantNoteNo:      []string{"ptm_secret", "user@example.com", "secret prompt"},
			wantResumeAt:    "2026-12-09T22:00:00Z",
		},
		{
			name:            "claude_stop_failure_object_relative",
			provider:        "claude",
			raw:             `{"hook_event_name":"StopFailure","session_id":"s2","cwd":"/","error":"server_error","error_details":{"type":"rate_limit_error","message":"Too many requests. Try again in 2h 30m sk-secretkey1234567"}}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"rate_limit_error", "resets at 23:30 UTC"},
			wantNoteNo:      []string{"sk-secretkey", "Too many requests"},
			wantResumeAt:    "2026-12-09T23:30:00Z",
		},
		{
			name:            "claude_billing_error",
			provider:        "claude",
			raw:             `{"hook_event_name":"StopFailure","session_id":"s3","cwd":"/","error":"billing_error","error_details":"Insufficient credits AIzaSyDummySecret1234567890"}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"billing_error"},
			wantNoteNo:      []string{"AIza", "Insufficient"},
		},
		{
			name:            "claude_overloaded",
			provider:        "claude",
			raw:             `{"hook_event_name":"StopFailure","session_id":"s4","cwd":"/","error":"overloaded","error_message":"API overloaded, wait 20s"}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"overloaded", "resets at 21:00 UTC"},
			wantResumeAt:    "2026-12-09T21:00:20Z",
		},
		{
			name:            "claude_auth_error_not_rate_limited",
			provider:        "claude",
			raw:             `{"hook_event_name":"StopFailure","session_id":"s5","cwd":"/","error":"authentication_failed","error_details":"invalid key sk-abc123456789"}`,
			wantEvent:       evFail,
			wantRateLimited: false,
			wantNoteHas:     []string{"provider error: authentication_failed"},
			wantNoteNo:      []string{"sk-abc"},
		},
		{
			name:            "antigravity_max_token_budget",
			provider:        "antigravity",
			raw:             `{"hookEventName":"Stop","conversationId":"a1","terminationReason":"MAX_TOKEN_BUDGET_EXCEEDED"}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"max_token_budget_exceeded"},
		},
		{
			name:            "antigravity_error_quota_prose",
			provider:        "antigravity",
			raw:             `{"hookEventName":"Stop","conversationId":"a2","terminationReason":"ERROR","error":"429 Too Many Requests: quota exceeded, retry after 45 minutes"}`,
			wantEvent:       evFail,
			wantRateLimited: true,
			wantNoteHas:     []string{"quota_exceeded", "resets at 21:45 UTC"},
			wantNoteNo:      []string{"429", "Too Many"},
			wantResumeAt:    "2026-12-09T21:45:00Z",
		},
		{
			name:            "antigravity_generic_error_not_rate_limited",
			provider:        "antigravity",
			raw:             `{"hookEventName":"Stop","conversationId":"a3","terminationReason":"ERROR","error":"upstream disconnect with sk-secret999999"}`,
			wantEvent:       evFail,
			wantRateLimited: false,
			wantNoteHas:     []string{"provider_error"},
			wantNoteNo:      []string{"sk-secret", "upstream disconnect"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, ev, ok := parseHookAt(tc.provider, "TM", []byte(tc.raw), now)
			if !ok || req.Event != tc.wantEvent {
				t.Fatalf("parseHookAt = (event=%q, ok=%v), want event=%q ok=true", req.Event, ok, tc.wantEvent)
			}
			if req.RateLimited != tc.wantRateLimited {
				t.Fatalf("RateLimited = %v, want %v (note=%q)", req.RateLimited, tc.wantRateLimited, req.StatusNote)
			}
			for _, sub := range tc.wantNoteHas {
				if !strings.Contains(req.StatusNote, sub) {
					t.Errorf("StatusNote %q missing %q", req.StatusNote, sub)
				}
			}
			for _, bad := range tc.wantNoteNo {
				if strings.Contains(req.StatusNote, bad) {
					t.Errorf("StatusNote %q leaked forbidden text %q", req.StatusNote, bad)
				}
			}
			if req.ResumeAt != tc.wantResumeAt {
				t.Errorf("ResumeAt = %q, want %q", req.ResumeAt, tc.wantResumeAt)
			}
			if got, _ := json.Marshal(formatReply(tc.provider, ev, Reply{})); tc.provider == "claude" && string(got) != "{}" {
				t.Errorf("claude StopFailure reply = %s, want {}", got)
			} else if tc.provider == "antigravity" && string(got) != `{"decision":""}` {
				t.Errorf("antigravity Stop reply = %s, want {\"decision\":\"\"}", got)
			}
		})
	}
}

func TestParseResumeAtStrategies(t *testing.T) {
	now := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		input  string
		wantOK bool
		want   string
	}{
		{"rfc3339", "Quota exhausted until 2026-12-10T01:15:00Z", true, "2026-12-10T01:15:00Z"},
		{"rfc3339_offset", "Resets at 2026-12-09T20:00:00-05:00", true, "2026-12-10T01:00:00Z"},
		{"rel_compact_hours_mins", "Individual quota reached. Resets in 29h16m.", true, "2026-12-11T02:16:00Z"},
		{"rel_compact_mins_secs", "Resets in 36m30s.", true, "2026-12-09T21:36:30Z"},
		{"rel_seconds", "Try again in 20s", true, "2026-12-09T21:00:20Z"},
		{"rel_hours_mins", "Rate limit resets in 2h 30m", true, "2026-12-09T23:30:00Z"},
		{"rel_retry_after", "Retry after 45 minutes", true, "2026-12-09T21:45:00Z"},
		{"clock_1400_utc", "Resets at 14:00 UTC (tomorrow)", true, "2026-12-10T14:00:00Z"},
		{"clock_330pm_est", "Try again at 3:30 PM EST", true, "2026-12-10T20:30:00Z"},
		{"clock_rollover_next_day", "Resets at 20:00 UTC", true, "2026-12-10T20:00:00Z"},
		{"clock_date_dec_10", "Resets Dec 10 at 5pm (UTC)", true, "2026-12-10T17:00:00Z"},
		{"reject_bare_number", "Resets after 5 attempts", false, ""},
		{"reject_past", "Failed at 2026-12-09T19:00:00Z", false, ""},
		{"reject_over_14d", "Resets in 30 days", false, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseResumeAt(tc.input, now)
			if ok != tc.wantOK {
				t.Fatalf("parseResumeAt(%q) ok=%v (t=%v), want %v", tc.input, ok, got, tc.wantOK)
			}
			if ok && got.UTC().Format(time.RFC3339) != tc.want {
				t.Fatalf("parseResumeAt(%q) = %s, want %s", tc.input, got.UTC().Format(time.RFC3339), tc.want)
			}
		})
	}
}

// Hooks and T3's thread errors are read by the same rule (PTM-861).
func TestSaysRateLimited(t *testing.T) {
	for text, want := range map[string]bool{
		"HTTP 429":                          true,
		"Rate-limit exceeded":               true,
		"You hit your limit, resets 5pm":    true,
		"model is overloaded (529)":         true,
		"RESOURCE_EXHAUSTED: quota":         true,
		"Your credit balance is too low":    true,
		"token budget used up":              true,
		"line 14290: syntax error":          false,
		"the test failed: unlimited values": false,
		"":                                  false,
	} {
		if got := runner.SaysRateLimited(text); got != want {
			t.Errorf("SaysRateLimited(%q) = %v", text, got)
		}
	}
}
