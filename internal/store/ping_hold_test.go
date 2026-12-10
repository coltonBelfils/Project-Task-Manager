package store

import (
	"testing"
	"time"

	"ptm/internal/model"
)

func TestIsFreshPing(t *testing.T) {
	now := time.Now()
	ping := model.TeamMessage{FromRole: "ptm", Body: PingBody, CreatedAt: now.Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)}
	if !IsFreshPing(ping, now) {
		t.Fatal("a 10s-old ping is fresh")
	}
	if IsFreshPing(ping, now.Add(PingHold)) {
		t.Fatal("a ping older than PingHold is delivered normally")
	}
	other := ping
	other.FromRole, other.Body = "agent", "hi"
	if IsFreshPing(other, now) {
		t.Fatal("only ping test messages are held")
	}
}

// TakeUnread delivers messages up to a fresh ping and leaves the ping (and what follows) unread.
func TestTakeUnreadStopsAtFreshPing(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	join(t, s, "green")
	if _, err := s.SendTeamMessage(ctx, SendInput{From: "blue", To: "green", Body: "before"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PingAgent(ctx, "green"); err != nil {
		t.Fatal(err)
	}
	got, err := s.TakeUnread(ctx, "green", 10)
	if err != nil || len(got) != 1 || got[0].Body != "before" {
		t.Fatalf("want only the message before the ping, got %+v, %v", got, err)
	}
	left, err := s.UnreadMessages(ctx, "green", 0, 10)
	if err != nil || len(left) != 1 || left[0].Body != PingBody {
		t.Fatalf("the ping stays unread for push delivery, got %+v, %v", left, err)
	}
}
