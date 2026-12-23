package store

import (
	"testing"
	"time"

	"ptm/internal/model"
)

// PTM-884: an agent's calls say it is at work, but not each one needs a write for that.
func TestAgentActiveWritesOnlyWhatIsNews(t *testing.T) {
	s, ctx := setupProject(t)
	name := join(t, s, "").Name
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) }
	set := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB().Exec(`UPDATE agents SET `+q, args...); err != nil {
			t.Fatal(err)
		}
	}
	active := func(call string) model.Agent {
		t.Helper()
		a, err := s.AgentActive(ctx, call)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := s.GetAgent(ctx, name)
		if err != nil || a.Name != name || a.LastActiveAt != stored.LastActiveAt || stored.State != model.AgentBusy {
			t.Fatalf("AgentActive = %+v, stored %+v (%v)", a, stored, err)
		}
		return a
	}
	recent, old := at(activeWriteEvery-10*time.Second), at(activeWriteEvery+time.Second)

	set(`state = 'busy', last_active_at = ?`, recent)
	for range 3 {
		if a := active(" " + name + " "); a.LastActiveAt != recent {
			t.Fatalf("a call within the window wrote %s over %s", a.LastActiveAt, recent)
		}
	}
	agentName := name
	for name, q := range map[string]string{
		"after the window":  `last_active_at = '` + old + `'`,
		"was idle":          `state = 'idle'`,
		"has a wake error":  `wake_error = 'x', wake_error_at = '` + old + `'`,
		"was rate limited":  `state = 'rate_limited', status_note = 'limit', resume_at = '` + old + `'`,
		"has a status note": `status_note = 'x'`,
		"left the team":     `left_at = '` + recent + `'`,
	} {
		set(`state = 'busy', last_active_at = ?, wake_error = '', wake_error_at = '', status_note = '', resume_at = '', left_at = NULL`, recent)
		set(q)
		if a := active(agentName); a.LastActiveAt <= recent || a.WakeError != "" || a.StatusNote != "" || a.ResumeAt != "" {
			t.Errorf("%s: not written: %+v", name, a)
		}
	}
	if _, err := s.AgentActive(ctx, "nobody"); appCode(err) != model.ErrCodeNotFound {
		t.Errorf("an unknown agent: %v", err)
	}
}
