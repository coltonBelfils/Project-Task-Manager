package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ptm/internal/db"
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
	timeout := time.After(d)
	for {
		select {
		case l, ok := <-ch:
			if !ok {
				return nil
			}
			if l.Type == "message" {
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
	go func() { app.mu.Lock(); app.mu.Unlock(); close(locked) }()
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
	u, err := app.authenticate(req)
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
	api(t, h, tokA, "POST", "/v1/team/merge-done", `{"agent":"`+a1.Name+`","branch":"release/v1","commit":"deadbeef","task":"`+tk1.Key+`","files":["a.go"]}`, 200, nil)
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
