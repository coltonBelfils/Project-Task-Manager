package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"ptm/internal/db"
	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// openStream connects to the team stream and returns its lines; the channel closes when it ends.
func openStream(t *testing.T, base, tok, machine string) (<-chan model.StreamLine, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/v1/team/stream?machine="+machine, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status %d", resp.StatusCode)
	}
	ch := make(chan model.StreamLine, 100)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			var l model.StreamLine
			if json.Unmarshal(sc.Bytes(), &l) == nil {
				ch <- l
			}
		}
	}()
	return ch, cancel
}

// nextMessage returns the next message line, or nil if none comes within d.
func nextMessage(ch <-chan model.StreamLine, d time.Duration) *model.StreamLine {
	return nextStreamType(ch, "message", d)
}

func nextCommand(ch <-chan model.StreamLine, d time.Duration) *model.StreamLine {
	return nextStreamType(ch, "command", d)
}

func nextStreamType(ch <-chan model.StreamLine, typ string, d time.Duration) *model.StreamLine {
	timeout := time.After(d)
	for {
		select {
		case l, ok := <-ch:
			if !ok {
				return nil
			}
			if l.Type == typ {
				return &l
			}
		case <-timeout:
			return nil
		}
	}
}

func TestTeamStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) { c.JournalMode = db.JournalWAL })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, app.Handler()) }()
	defer stop()
	base := "http://" + ln.Addr().String()
	h := app.Handler()

	var me, other model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	api(t, h, tokA, "POST", "/v1/users", `{"handle":"other"}`, 201, &other)
	otherTok, err := store.NewAccounts(app.conn).CreateToken(context.Background(), model.User{ID: me.ID, IsAdmin: true}, "other", store.CreateTokenInput{})
	if err != nil {
		t.Fatal(err)
	}
	st, st2 := store.ForUser(app.conn, me.ID), store.ForUser(app.conn, other.ID)
	for _, s := range []*store.Store{st, st2} {
		if _, err := s.CreateProject(ctx, store.CreateProjectInput{Key: "TM", Name: "Team"}); err != nil {
			t.Fatal(err)
		}
	}
	var pi, mac model.Agent
	api(t, h, tokA, "POST", "/v1/team/join", `{"project":"TM","session_key":"s1","machine":"pi"}`, 200, &pi)
	api(t, h, tokA, "POST", "/v1/team/join", `{"project":"TM","session_key":"s2","machine":"mac"}`, 200, &mac)
	if _, err := st2.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: pi.Name, SessionKey: "s1", Machine: "pi"}); err != nil {
		t.Fatal(err)
	}

	onPi, closePi := openStream(t, base, tokA, "pi")
	onMac, _ := openStream(t, base, tokA, "mac")
	theirs, _ := openStream(t, base, otherTok.Token, "pi")
	if l := <-onPi; l.Type != "ping" {
		t.Fatalf("first line: %+v", l)
	}
	if l := <-onPi; l.Type != "agents" || len(l.Agents) != 2 {
		t.Fatalf("second line: %+v", l)
	}

	send := func(body string) {
		t.Helper()
		if _, err := st.SendTeamMessage(ctx, store.SendInput{From: mac.Name, To: pi.Name, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	send("one")
	if l := nextMessage(onPi, 3*time.Second); l == nil || l.Agent != pi.Name || l.Message.Body != "one" {
		t.Fatalf("pushed: %+v", l)
	}
	if l := nextMessage(onMac, time.Second); l != nil {
		t.Fatalf("other machine got %+v", l)
	}
	if l := nextMessage(theirs, 100*time.Millisecond); l != nil {
		t.Fatalf("other user got %+v", l)
	}

	// pi holds a task, so the end of its turn leaves it idle on the team rather than ending it.
	held, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Held"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartTask(store.WithAgent(ctx, pi.Name), "TM", held.Key, false, model.OwnerAgent, pi.Name); err != nil {
		t.Fatal(err)
	}

	// Unread messages come again after a reconnect; read ones do not.
	closePi()
	send("two")
	var ev model.Agent
	msgs, _ := st.UnreadMessages(ctx, pi.Name, 0, 10)
	body, _ := json.Marshal(model.TeamEvent{Agent: pi.Name, ReadTo: msgs[0].ID, State: model.AgentIdle})
	api(t, h, tokA, "POST", "/v1/team/event", string(body), 200, &ev)
	if ev.State != model.AgentIdle {
		t.Fatalf("event: %+v", ev)
	}
	onPi, _ = openStream(t, base, tokA, "pi")
	if l := nextMessage(onPi, 3*time.Second); l == nil || l.Message.Body != "two" {
		t.Fatalf("after reconnect: %+v", l)
	}
	var wake model.WakeReply
	api(t, h, tokA, "POST", "/v1/team/wake", `{"agent":"`+pi.Name+`","from_role":"agent"}`, 200, &wake)
	if !wake.Allowed {
		t.Fatal("wake refused")
	}

	// Open streams do not hold the lock a restore needs.
	locked := make(chan struct{})
	go func() {
		app.mu.Lock()
		app.mu.Unlock() //lint:ignore SA2001 probes that nothing holds the lock
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(3 * time.Second):
		t.Fatal("a stream holds the database lock")
	}

	// Shutdown ends the streams promptly.
	start := time.Now()
	stop()
	if err := <-served; err != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("shutdown: %v after %s", err, time.Since(start))
	}
}

func TestTeamStreamEndsWithTheToken(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	req, _ := http.NewRequest("GET", "/v1/team/stream?machine=pi", nil)
	req.Header.Set("Authorization", "Bearer "+tokA)
	u, _, err := app.authenticate(req)
	if err != nil {
		t.Fatal(err)
	}
	s := &teamStream{app: app, req: req, user: u.ID, machine: "pi", send: func(model.StreamLine) error { return nil }, sent: map[int64]int64{}}
	if err := s.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.conn.Exec(`UPDATE api_tokens SET revoked_at = '2026-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	s.pingAt = time.Time{}
	if err := s.step(context.Background()); err == nil {
		t.Fatal("the stream outlived its token")
	}
}

func TestTeamVerifySpecAndReport(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	ctx := context.Background()
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "VF", Name: "Verify"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "VF", Title: "Check it", FileRefs: []string{"a/"},
		VerifyCmds: []string{"make test"}, FileScopePolicy: model.FileScopeStrict})
	if err != nil {
		t.Fatal(err)
	}

	var spec model.VerifySpec
	api(t, h, tokA, "POST", "/v1/team/verify-spec", `{"task":"`+tk.Key+`"}`, 200, &spec)
	if spec.Key != tk.Key || spec.Title != "Check it" || len(spec.VerifyCmds) != 1 || spec.VerifyCmds[0] != "make test" ||
		spec.FileScopePolicy != model.FileScopeStrict || len(spec.FileRefs) != 1 {
		t.Fatalf("spec = %+v", spec)
	}

	// A parent task's spec (its landing gate, PTM-533) runs its own and every descendant's
	// verify_cmds once each, with no diff-scope check.
	epic, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "VF", Title: "Epic", Kind: model.KindEpic, VerifyCmds: []string{"make vet"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []store.CreateTaskInput{
		{ProjectKey: "VF", ParentRef: epic.Key, Title: "One", VerifyCmds: []string{"make test", "go test ./a"}, FileRefs: []string{"a/"}, FileScopePolicy: model.FileScopeStrict},
		{ProjectKey: "VF", ParentRef: epic.Key, Title: "Two", VerifyCmds: []string{"make test"}},
	} {
		if _, err := st.CreateTask(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	var pspec model.VerifySpec
	api(t, h, tokA, "POST", "/v1/team/verify-spec", `{"task":"`+epic.Key+`"}`, 200, &pspec)
	if strings.Join(pspec.VerifyCmds, "|") != "make vet|make test|go test ./a" || pspec.FileScopePolicy != model.FileScopeOff || len(pspec.FileRefs) != 0 {
		t.Fatalf("parent spec = %+v", pspec)
	}

	var sum model.TaskTelemetrySummary
	api(t, h, tokA, "POST", "/v1/team/verify-report", `{"task":"`+tk.Key+`","passed":true}`, 200, &sum)
	if sum.TotalVerifyAttempts != 1 || sum.VerifyPassed == nil || !*sum.VerifyPassed {
		t.Fatalf("summary = %+v", sum)
	}

	// Another user cannot see or report on the task.
	other := newUser(t, h, "other")
	if env := api(t, h, other, "POST", "/v1/team/verify-spec", `{"task":"`+tk.Key+`"}`, 404, nil); env.OK {
		t.Fatal("other user read the spec")
	}
	api(t, h, other, "POST", "/v1/team/verify-report", `{"task":"`+tk.Key+`","passed":false}`, 404, nil)
}

// TestTeamVerifyReportRecheck: a dispatched run's verify.run passes, then ptm-link's merge-time
// re-verify reports a recheck; the attempt keeps verify_attempts = 1 and calibration counts it
// first-pass (PTM-439).
func TestTeamVerifyReportRecheck(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	ctx := context.Background()
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "VR", Name: "Recheck"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "VR", Title: "Pass first time", VerifyCmds: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartTask(ctx, "VR", tk.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	api(t, h, tokA, "POST", "/v1/team/verify-report", `{"task":"`+tk.Key+`","passed":true}`, 200, nil)
	var sum model.TaskTelemetrySummary
	api(t, h, tokA, "POST", "/v1/team/verify-report", `{"task":"`+tk.Key+`","passed":true,"recheck":true}`, 200, &sum)
	if sum.TotalVerifyAttempts != 1 || sum.VerifyPassed == nil || !*sum.VerifyPassed {
		t.Fatalf("after recheck: %+v", sum)
	}
	if _, err := st.CompleteTask(ctx, "VR", tk.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	attempts, err := st.ListTaskAttempts(ctx, "VR", tk.Key)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts = %+v err=%v", attempts, err)
	}
	if a := attempts[0]; a.VerifyAttempts != 1 {
		t.Fatalf("verify_attempts = %d, want 1", a.VerifyAttempts)
	}
	if firstPass, failed, counted := dispatch.AttemptOutcome(attempts[0]); !firstPass || failed || !counted {
		t.Fatalf("AttemptOutcome = %v %v %v, want first-pass", firstPass, failed, counted)
	}

	// A failed recheck is a real failure and counts.
	api(t, h, tokA, "POST", "/v1/team/verify-report", `{"task":"`+tk.Key+`","passed":false,"recheck":true}`, 200, &sum)
	if sum.TotalVerifyAttempts != 2 || sum.VerifyPassed == nil || *sum.VerifyPassed {
		t.Fatalf("after failed recheck: %+v", sum)
	}
}

func TestTeamMergeTurnAndTaskResolutions(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	ctx := context.Background()
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "MG", Name: "Merge"}); err != nil {
		t.Fatal(err)
	}

	var a1, a2 model.Agent
	api(t, h, tokA, "POST", "/v1/team/join", `{"project":"MG","session_key":"s1","machine":"mac"}`, 200, &a1)
	api(t, h, tokA, "POST", "/v1/team/join", `{"project":"MG","session_key":"s2","machine":"mac"}`, 200, &a2)

	// Empty agent validation.
	api(t, h, tokA, "POST", "/v1/team/merge-start", `{"branch":"release/v1"}`, 400, nil)
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a1.Name+`"}`, 400, nil)
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a1.Name+`","commit":"abc","gave_up":true}`, 400, nil)

	// Non-main branch merge queue: a1 gets turn, a2 queues behind a1.
	var r1, r2 model.MergeStartReply
	api(t, h, tokA, "POST", "/v1/team/merge-start", `{"agent":"`+a1.Name+`","branch":"release/v1"}`, 200, &r1)
	if !r1.YourTurn || r1.Branch != "release/v1" || len(r1.Ahead) != 0 {
		t.Fatalf("first merge-start = %+v", r1)
	}
	api(t, h, tokA, "POST", "/v1/team/merge-start", `{"agent":"`+a2.Name+`","branch":"release/v1"}`, 200, &r2)
	if r2.YourTurn || r2.Branch != "release/v1" || len(r2.Ahead) != 1 || r2.Ahead[0] != a1.Name {
		t.Fatalf("second merge-start = %+v", r2)
	}

	// Default branch normalizes to main.
	var def model.MergeStartReply
	api(t, h, tokA, "POST", "/v1/team/merge-start", `{"agent":"`+a2.Name+`"}`, 200, &def)
	if !def.YourTurn || def.Branch != "main" {
		t.Fatalf("default merge-start = %+v", def)
	}
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a2.Name+`","gave_up":true}`, 200, nil)

	// Completing a1's turn on release/v1 passes turn to a2.
	tk1, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "MG", Title: "Land feature"})
	if err != nil {
		t.Fatal(err)
	}
	// a2's give-ups above announced no merge.
	if msgs, err := st.UnreadMessages(ctx, a1.Name, 0, 20); err != nil || slices.ContainsFunc(msgs, func(m model.TeamMessage) bool { return strings.Contains(m.Body, " merged") }) {
		t.Fatalf("a merge given up must send no notice: %+v %v", msgs, err)
	}
	// This is the call ptm-link makes when git_merge / git_resume reaches "merged".
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a1.Name+`","branch":"release/v1","commit":"deadbeef","task":"`+tk1.Key+`","files":["a.go"]}`, 200, nil)
	msgs, err := st.UnreadMessages(ctx, a2.Name, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(msgs, func(m model.TeamMessage) bool { return strings.Contains(m.Body, " merged") })
	if i < 0 {
		t.Fatalf("a2 should hear about a1's merge: %+v", msgs)
	}
	for _, want := range []string{a1.Name, tk1.Key, "into release/v1", "deadbeef", "a.go"} {
		if !strings.Contains(msgs[i].Body, want) {
			t.Fatalf("merge notice lacks %q: %q", want, msgs[i].Body)
		}
	}
	if msgs[i].To != "" || msgs[i].NeedsReply || msgs[i].Wakes() {
		t.Fatalf("the merge notice must be a broadcast that wakes nobody: %+v", msgs[i])
	}
	if own, _ := st.UnreadMessages(ctx, a1.Name, 0, 20); slices.ContainsFunc(own, func(m model.TeamMessage) bool { return m.ID == msgs[i].ID }) {
		t.Fatalf("a1 must not be sent its own merge notice: %+v", own)
	}
	api(t, h, tokA, "POST", "/v1/team/merge-start", `{"agent":"`+a2.Name+`","branch":"release/v1"}`, 200, &r2)
	if !r2.YourTurn {
		t.Fatalf("expected a2 turn after a1 merge-done: %+v", r2)
	}
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a2.Name+`","branch":"release/v1","gave_up":true}`, 200, nil)

	// Task resolutions: deduplicates, ignores unknown keys, and truncates long resolutions to 600 runes.
	longRes := strings.Repeat("é", 700)
	if _, err := st.CompleteTask(ctx, "MG", tk1.Key, longRes, false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	tk2, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "MG", Title: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteTask(ctx, "MG", tk2.Key, "Fixed cache race", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	var resReply model.TaskResolutionsReply
	api(t, h, tokA, "POST", "/v1/team/task-resolutions", `{"tasks":["`+tk1.Key+`","`+strings.ToLower(tk1.Key)+`","MG-9999","`+tk2.Key+`"]}`, 200, &resReply)
	if len(resReply.Tasks) != 2 {
		t.Fatalf("task-resolutions count = %d, want 2: %+v", len(resReply.Tasks), resReply.Tasks)
	}
	if resReply.Tasks[0].Key != tk1.Key || utf8.RuneCountInString(resReply.Tasks[0].Resolution) != maxTaskResolutionRunes || !strings.HasSuffix(resReply.Tasks[0].Resolution, "…") {
		t.Fatalf("unexpected first resolution: %+v (runes=%d)", resReply.Tasks[0], utf8.RuneCountInString(resReply.Tasks[0].Resolution))
	}
	if resReply.Tasks[1].Key != tk2.Key || resReply.Tasks[1].Resolution != "Fixed cache race" {
		t.Fatalf("unexpected second resolution: %+v", resReply.Tasks[1])
	}

	// User isolation: another user cannot merge-start/merge-done a1 or read MG task resolutions.
	other := newUser(t, h, "other")
	api(t, h, other, "POST", "/v1/team/merge-start", `{"agent":"`+a1.Name+`"}`, 404, nil)
	api(t, h, other, "POST", "/v1/team/merge-done", `{"agent":"`+a1.Name+`","gave_up":true}`, 404, nil)
	var otherRes model.TaskResolutionsReply
	api(t, h, other, "POST", "/v1/team/task-resolutions", `{"tasks":["`+tk1.Key+`","`+tk2.Key+`"]}`, 200, &otherRes)
	if len(otherRes.Tasks) != 0 {
		t.Fatalf("other user saw tasks: %+v", otherRes.Tasks)
	}
}

func TestTeamStreamLinkCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) { c.JournalMode = db.JournalWAL })
	app.linkCmdRedeliverAfter = 120 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, app.Handler()) }()
	defer stop()
	base := "http://" + ln.Addr().String()
	h := app.Handler()

	var me, other model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	api(t, h, tokA, "POST", "/v1/users", `{"handle":"other"}`, 201, &other)
	otherTok, err := store.NewAccounts(app.conn).CreateToken(ctx, model.User{ID: me.ID, IsAdmin: true}, "other", store.CreateTokenInput{})
	if err != nil {
		t.Fatal(err)
	}
	st := store.ForUser(app.conn, me.ID)
	stOther := store.ForUser(app.conn, other.ID)

	// 1. Offline error when machine is not connected.
	_, err = app.RunLinkCommand(ctx, me.ID, "pi", model.LinkCommand{
		Kind:    model.LinkCmdGitStatus,
		Payload: json.RawMessage(`{"dir":"/repo"}`),
	})
	var appErr *model.AppError
	if !errors.As(err, &appErr) || appErr.Code != model.ErrCodeConflict {
		t.Fatalf("expected CONFLICT when offline, got %v", err)
	}

	// Connect pi + mac for me, and pi for other user.
	onPi, closePi := openStream(t, base, tokA, "pi")
	onMac, _ := openStream(t, base, tokA, "mac")
	theirs, _ := openStream(t, base, otherTok.Token, "pi")
	deadline := time.Now().Add(3 * time.Second)
	for (!app.machineLinked(me.ID, "pi") || !app.machineLinked(me.ID, "mac") || !app.machineLinked(other.ID, "pi")) && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !app.machineLinked(me.ID, "pi") || !app.machineLinked(me.ID, "mac") || !app.machineLinked(other.ID, "pi") {
		t.Fatal("streams did not register in time")
	}

	// 2. Round-trip to the right machine + cross-user isolation.
	type cmdOut struct {
		res model.LinkCommandResult
		err error
	}
	done := make(chan cmdOut, 1)
	go func() {
		r, err := app.RunLinkCommand(ctx, me.ID, "pi", model.LinkCommand{
			Kind:       model.LinkCmdGitStatus,
			ProjectKey: "PTM",
			TaskKey:    "PTM-272",
			Payload:    json.RawMessage(`{"dir":"/repo"}`),
		})
		done <- cmdOut{r, err}
	}()

	cmdLine := nextCommand(onPi, 3*time.Second)
	if cmdLine == nil || cmdLine.Command == nil || cmdLine.Command.Kind != model.LinkCmdGitStatus {
		t.Fatalf("pi did not receive command: %+v", cmdLine)
	}
	if macLine := nextCommand(onMac, 120*time.Millisecond); macLine != nil {
		t.Fatalf("mac unexpectedly received pi's command: %+v", macLine)
	}
	if theirLine := nextCommand(theirs, 120*time.Millisecond); theirLine != nil {
		t.Fatalf("other user unexpectedly received me's command: %+v", theirLine)
	}

	// Other user cannot complete my command (gets 404).
	api(t, h, otherTok.Token, "POST", "/v1/link/command-result",
		`{"command_id":"`+cmdLine.Command.ID+`","ok":true,"result":{"branch":"main"}}`, 404, nil)

	// My ptm-link posts the real result -> RunLinkCommand unblocks and SQLite stores succeeded.
	api(t, h, tokA, "POST", "/v1/link/command-result",
		`{"command_id":"`+cmdLine.Command.ID+`","ok":true,"result":{"branch":"ptm-272"},"duration_ms":42}`, 200, nil)
	out := <-done
	if out.err != nil || !out.res.OK || !strings.Contains(string(out.res.Result), "ptm-272") {
		t.Fatalf("RunLinkCommand result = %+v err=%v", out.res, out.err)
	}
	stored, err := st.GetLinkCommand(ctx, cmdLine.Command.ID)
	if err != nil || stored.Status != model.CommandSucceeded || stored.DurationMS != 42 {
		t.Fatalf("stored command = %+v err=%v", stored, err)
	}

	// 3. Other user cannot dispatch to me's mac (only me has mac).
	if _, err := app.RunLinkCommand(ctx, other.ID, "mac", model.LinkCommand{Kind: model.LinkCmdGitStatus}); !errors.As(err, &appErr) || appErr.Code != model.ErrCodeConflict {
		t.Fatalf("expected CONFLICT for other user targeting me's mac, got %v", err)
	}

	// 4. Queued-before-connect SQLite EnqueueLinkCommand delivers on stream connect (cross-process path).
	queued, err := stOther.EnqueueLinkCommand(ctx, model.LinkCommand{
		Machine: "queued-box",
		Kind:    model.LinkCmdGitCommit,
		Payload: json.RawMessage(`{"message":"hello"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	onQueued, _ := openStream(t, base, otherTok.Token, "queued-box")
	if got := nextCommand(onQueued, 3*time.Second); got == nil || got.Command == nil || got.Command.ID != queued.ID {
		t.Fatalf("pre-queued command did not arrive on stream connect: %+v", got)
	}

	// 5. Timeout marks the command timed_out in SQLite.
	onTimeout, closeTimeout := openStream(t, base, tokA, "pi-timeout")
	defer closeTimeout()
	for !app.machineLinked(me.ID, "pi-timeout") && time.Now().Before(time.Now().Add(3*time.Second)) {
		time.Sleep(15 * time.Millisecond)
	}
	_, err = app.RunLinkCommand(ctx, me.ID, "pi-timeout", model.LinkCommand{
		ID:         "cmd_timeout_test",
		Kind:       model.LinkCmdGitMerge,
		TimeoutSec: 1,
		Payload:    json.RawMessage(`{}`),
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	_ = nextCommand(onTimeout, time.Second)
	timedOutCmd, err := st.GetLinkCommand(ctx, "cmd_timeout_test")
	if err != nil || timedOutCmd.Status != model.CommandTimedOut {
		t.Fatalf("expected timed_out stored status, got %+v err=%v", timedOutCmd, err)
	}

	// 6. Stale dispatched command redelivers on reconnect after redeliverAfter.
	redeliverDone := make(chan cmdOut, 1)
	go func() {
		r, err := app.RunLinkCommand(ctx, me.ID, "pi", model.LinkCommand{
			ID:         "cmd_redeliver_test",
			Kind:       model.LinkCmdGitStatus,
			TimeoutSec: 5,
			Payload:    json.RawMessage(`{"dir":"/repo"}`),
		})
		redeliverDone <- cmdOut{r, err}
	}()
	firstDelivery := nextCommand(onPi, 3*time.Second)
	if firstDelivery == nil || firstDelivery.Command == nil || firstDelivery.Command.ID != "cmd_redeliver_test" {
		t.Fatalf("missing initial delivery: %+v", firstDelivery)
	}
	closePi()
	time.Sleep(160 * time.Millisecond) // past 120ms redeliverAfter
	onPi, _ = openStream(t, base, tokA, "pi")
	secondDelivery := nextCommand(onPi, 3*time.Second)
	if secondDelivery == nil || secondDelivery.Command == nil || secondDelivery.Command.ID != "cmd_redeliver_test" {
		t.Fatalf("missing redelivery after reconnect: %+v", secondDelivery)
	}
	api(t, h, tokA, "POST", "/v1/link/command-result",
		`{"command_id":"cmd_redeliver_test","ok":true,"result":{"branch":"main"}}`, 200, nil)
	rdOut := <-redeliverDone
	if rdOut.err != nil || !rdOut.res.OK {
		t.Fatalf("redelivered command failed: %+v err=%v", rdOut.res, rdOut.err)
	}
}

func TestTeamStreamSurvivesAgentLeaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) { c.JournalMode = db.JournalWAL })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	base := "http://" + ln.Addr().String()

	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "TM", Name: "Team"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Contended"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a1", "a2", "a3", "a4"} {
		if _, err := st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: name, Machine: "mac"}); err != nil {
			t.Fatal(err)
		}
	}

	lines, closeStream := openStream(t, base, tokA, "mac")
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for range lines {
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); !app.machineLinked(me.ID, "mac"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("ptm-link did not connect")
		}
	}

	for i := range 60 {
		tmp, err := st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Machine: "mac"})
		if err != nil {
			t.Fatalf("iter %d join: %v", i, err)
		}
		if _, err := st.StartTask(store.WithAgent(ctx, tmp.Name), "TM", tk.Key, false, model.OwnerAgent, tmp.Name); err != nil {
			t.Fatalf("iter %d start: %v", i, err)
		}
		if _, err := st.ReleaseTask(store.WithAgent(ctx, tmp.Name), "TM", tk.Key, "done", model.OwnerAgent, tmp.Name); err != nil {
			t.Fatalf("iter %d release: %v", i, err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			app.wakeLinkStreams(me.ID, "mac")
		}()
		go func() {
			defer wg.Done()
			if err := st.LeaveTeam(ctx, tmp.Name); err != nil {
				t.Errorf("iter %d leave: %v", i, err)
			}
		}()
		wg.Wait()
		select {
		case <-closed:
			t.Fatalf("iter %d: team stream closed unexpectedly", i)
		default:
		}
		if !app.machineLinked(me.ID, "mac") {
			t.Fatalf("iter %d: machineLinked became false", i)
		}
	}

	closeStream()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not close after closeStream")
	}
}
