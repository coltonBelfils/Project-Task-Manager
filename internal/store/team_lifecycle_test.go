package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func onTeam(t *testing.T, s *Store, name string) bool {
	t.Helper()
	_, err := s.GetAgent(context.Background(), name)
	return err == nil
}

func idle(t *testing.T, s *Store, name string) model.Agent {
	t.Helper()
	a, err := s.ReportAgent(context.Background(), model.TeamEvent{Agent: name, State: model.AgentIdle})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAgentWithoutWorkEndsWithItsTurn(t *testing.T) {
	s, _ := setupProject(t)
	join(t, s, "blue")
	if a := idle(t, s, "blue"); !a.Dormant {
		t.Fatalf("reply should say the agent went dormant: %+v", a)
	}
	if onTeam(t, s, "blue") {
		t.Fatal("an idle agent with no work stays on the team")
	}
	// Its name is free again.
	if a := join(t, s, "blue"); a.Name != "blue" {
		t.Fatalf("name not freed: %+v", a)
	}
}

func TestAgentHoldingWorkStaysWhenIdle(t *testing.T) {
	s, ctx := setupProject(t)
	cases := []struct {
		name, what string
		hold       func(name string)
	}{
		{"red", "task", func(name string) {
			if err := start(s, name, add(t, s, ctx, CreateTaskInput{Title: "Work"}).Key); err != nil {
				t.Fatal(err)
			}
		}},
		{"green", "files", func(name string) {
			if _, err := s.ClaimFiles(ctx, name, []string{"a.go"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"amber", "merge turn", func(name string) {
			if _, _, err := s.MergeStart(ctx, name, "main"); err != nil {
				t.Fatal(err)
			}
		}},
		{"violet", "question", func(name string) {
			join(t, s, "asked-"+name)
			if _, err := s.SendTeamMessage(ctx, SendInput{From: name, To: "asked-" + name, Body: "?", NeedsReply: true}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		join(t, s, c.name)
		c.hold(c.name)
		if a := idle(t, s, c.name); a.Dormant || !onTeam(t, s, c.name) {
			t.Fatalf("an agent holding a %s left at the end of its turn", c.what)
		}
	}

	// Once the question is answered, the end of its next turn ends it.
	if _, err := s.SendTeamMessage(ctx, SendInput{From: "asked-violet", To: "violet", Body: "answer"}); err != nil {
		t.Fatal(err)
	}
	if a := idle(t, s, "violet"); !a.Dormant {
		t.Fatal("an answered question kept the agent")
	}
}

func TestDormantSessionComesBackAsItself(t *testing.T) {
	s, ctx := setupProject(t)
	a, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:one"})
	if err != nil {
		t.Fatal(err)
	}
	idle(t, s, a.Name)
	b, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:one"})
	if err != nil || b.Name != a.Name || b.ID != a.ID || b.State != model.AgentBusy {
		t.Fatalf("rejoin by session: %+v err=%v (was %+v)", b, err, a)
	}

	// An MCP call that names it (busy report) brings it back too.
	idle(t, s, a.Name)
	c, err := s.ReportAgent(ctx, model.TeamEvent{Agent: a.Name, State: model.AgentBusy})
	if err != nil || c.ID != a.ID {
		t.Fatalf("revive by name: %+v err=%v", c, err)
	}
	// A quiet report does not.
	idle(t, s, a.Name)
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: a.Name, Quiet: true}); err == nil {
		t.Fatal("a quiet report revived a dormant agent")
	}

	// If another agent took its name meanwhile, it comes back under a fresh one.
	join(t, s, a.Name)
	d, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:one"})
	if err != nil || d.Name == a.Name {
		t.Fatalf("rejoin with name taken: %+v err=%v", d, err)
	}
}

func TestNewAgentsAvoidJustReleasedNames(t *testing.T) {
	s, ctx := setupProject(t)
	first, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	idle(t, s, first.Name)
	next, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "k2"})
	if err != nil || next.Name == first.Name {
		t.Fatalf("new session took a name released moments ago: %+v err=%v", next, err)
	}
	if next.Name != agentNames[(int(projectID(t, s))*7+1)%len(agentNames)] {
		t.Fatalf("expected the next base name, got %q", next.Name)
	}
}

func projectID(t *testing.T, s *Store) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRow(`SELECT id FROM projects WHERE key = 'RV'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSweepEndsAgentsWithNothingToDo(t *testing.T) {
	s, ctx := setupProject(t)
	for _, n := range []string{"idle-old", "idle-new", "busy-old", "busy-new", "busy-held"} {
		join(t, s, n)
	}
	if _, err := s.db.Exec(`UPDATE agents SET state = 'idle' WHERE name LIKE 'idle-%'`); err != nil {
		t.Fatal(err)
	}
	if err := start(s, "busy-held", add(t, s, ctx, CreateTaskInput{Title: "W"}).Key); err != nil {
		t.Fatal(err)
	}
	age(t, s, "idle-old", 5*time.Minute)
	age(t, s, "busy-old", 3*time.Hour)
	age(t, s, "busy-held", 3*time.Hour)
	if err := s.SweepIdleAgents(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"idle-old": false, "idle-new": true, "busy-old": false, "busy-new": true, "busy-held": true}
	for n, stays := range want {
		if onTeam(t, s, n) != stays {
			t.Errorf("%s on team = %v, want %v", n, !stays, stays)
		}
	}
}

func TestOnlyTheUserReachesAFinishedAgent(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	join(t, s, "green")
	idle(t, s, "blue")

	_, err := s.SendTeamMessage(ctx, SendInput{From: "green", To: "blue", Body: "still there?", NeedsReply: true})
	if err == nil || !strings.Contains(err.Error(), "finished its work") {
		t.Fatalf("agent to finished agent: %v", err)
	}
	if _, err := s.SendTeamMessage(ctx, SendInput{From: "green", To: "nobody", Body: "hi"}); err == nil || strings.Contains(err.Error(), "finished") {
		t.Fatalf("agent to unknown name: %v", err)
	}

	// The user's message brings it back, idle, to be woken; the unread message is its work.
	m, err := s.SendTeamMessage(ctx, SendInput{Project: "RV", To: "blue", Body: "one more thing"})
	if err != nil || m.To != "blue" {
		t.Fatalf("user to finished agent: %+v err=%v", m, err)
	}
	a, err := s.GetAgent(ctx, "blue")
	if err != nil || a.State != model.AgentIdle {
		t.Fatalf("after the user's message: %+v err=%v", a, err)
	}
	age(t, s, "blue", 5*time.Minute)
	if err := s.SweepIdleAgents(ctx); err != nil || !onTeam(t, s, "blue") {
		t.Fatalf("swept before reading the user's message: %v", err)
	}
	if _, err := s.TakeUnread(ctx, "blue", 10); err != nil {
		t.Fatal(err)
	}
	if a := idle(t, s, "blue"); !a.Dormant {
		t.Fatal("still on the team after reading the message and ending its turn")
	}
}

func TestTeamStatusListsFinishedSessions(t *testing.T) {
	s, ctx := setupProject(t)
	a, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:one", Thread: "one"})
	if err != nil {
		t.Fatal(err)
	}
	join(t, s, "hookless") // no session or thread: it cannot come back, so it is not listed
	idle(t, s, a.Name)
	idle(t, s, "hookless")
	st, err := s.TeamStatus(ctx, "RV")
	if err != nil || len(st.Finished) != 1 || st.Finished[0].Name != a.Name || len(st.Agents) != 0 {
		t.Fatalf("finished: %+v agents: %+v err=%v", st.Finished, st.Agents, err)
	}
	if _, err := s.SendTeamMessage(ctx, SendInput{Project: "RV", To: a.Name, Body: "back"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = s.TeamStatus(ctx, "RV"); len(st.Finished) != 0 || len(st.Agents) != 1 {
		t.Fatalf("after the user's message: finished %+v agents %+v", st.Finished, st.Agents)
	}
}

func TestQuietThreadURLReportUpdatesLiveAndNeverRevivesDormant(t *testing.T) {
	s, ctx := setupProject(t)
	a, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:url"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent:      a.Name,
		SessionKey: "t3:url",
		ThreadURL:  "https://example.com/t/1",
		Quiet:      true,
	})
	if err != nil {
		t.Fatalf("quiet ThreadURL update failed: %v", err)
	}
	if got.ThreadURL != "https://example.com/t/1" {
		t.Fatalf("ThreadURL = %q, want %q", got.ThreadURL, "https://example.com/t/1")
	}
	if got.LastActiveAt != a.LastActiveAt {
		t.Fatalf("quiet ThreadURL update bumped LastActiveAt from %q to %q", a.LastActiveAt, got.LastActiveAt)
	}

	idle(t, s, a.Name)
	if onTeam(t, s, a.Name) {
		t.Fatalf("%s stayed on team after idle without work", a.Name)
	}

	if _, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent:      a.Name,
		SessionKey: "t3:url",
		ThreadURL:  "https://example.com/t/2",
		Quiet:      true,
	}); err == nil {
		t.Fatal("expected error reporting ThreadURL for dormant agent, got nil")
	}
	if onTeam(t, s, a.Name) {
		t.Fatalf("quiet ThreadURL report revived dormant agent %s", a.Name)
	}
}

// A session without hooks never reports the end of its turn, so it ends soon after its work
// does (PTM-510), not 2 hours later.
func TestSweepEndsHooklessAgentsOnceTheirWorkIsDone(t *testing.T) {
	s, ctx := setupProject(t)
	for _, n := range []string{"finished", "fresh", "holding", "files", "limited"} {
		join(t, s, n)
	}
	hooked, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", SessionKey: "t3:one", Thread: "one"})
	if err != nil {
		t.Fatal(err)
	}
	done := add(t, s, ctx, CreateTaskInput{Title: "Done"}).Key
	if err := start(s, "finished", done); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(WithAgent(ctx, "finished"), "", done, "x", false, false, false, agent, "finished"); err != nil {
		t.Fatal(err)
	}
	if err := start(s, "holding", add(t, s, ctx, CreateTaskInput{Title: "Open"}).Key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimFiles(ctx, "files", []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET state = 'rate_limited' WHERE name = 'limited'`); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"finished", "holding", "files", "limited", hooked.Name} {
		age(t, s, n, 5*time.Minute)
	}
	age(t, s, "fresh", 30*time.Second)
	if err := s.SweepIdleAgents(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"finished": false, "fresh": true, "holding": true, "files": true, "limited": true, hooked.Name: true}
	for n, stays := range want {
		if onTeam(t, s, n) != stays {
			t.Errorf("%s on team = %v, want %v", n, !stays, stays)
		}
	}
}
