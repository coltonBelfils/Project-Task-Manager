package remote

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// ghLinkPlayer answers wait.gh on one machine over the real team stream.
type ghLinkPlayer struct {
	app    *App
	tok    string
	answer func(model.WaitGHPayload) (out string, errCode string)

	mu   sync.Mutex
	seen []model.WaitGHPayload
}

func (p *ghLinkPlayer) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.seen)
}

func (p *ghLinkPlayer) serve(lines <-chan model.StreamLine) {
	h := p.app.Handler()
	for l := range lines {
		if l.Type != "command" || l.Command == nil || l.Command.Kind != model.LinkCmdWaitGH {
			continue
		}
		var in model.WaitGHPayload
		_ = json.Unmarshal(l.Command.Payload, &in)
		p.mu.Lock()
		p.seen = append(p.seen, in)
		p.mu.Unlock()
		out, code := p.answer(in)
		res := model.LinkCommandResult{CommandID: l.Command.ID, OK: code == ""}
		if code == "" {
			res.Result, _ = json.Marshal(model.WaitGHResult{Output: out})
		} else {
			res.ErrorCode, res.Error = code, "no gh here"
		}
		body, _ := json.Marshal(res)
		req := httptest.NewRequest("POST", "/v1/link/command-result", strings.NewReader(string(body)))
		for k, v := range auth(p.tok) {
			req.Header.Set(k, v)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
}

// PTM-455: a hosted server checks gh_pr/gh_run waits through a connected ptm-link with gh, warns
// when it cannot, and with no ptm-link connected leaves them blocked without erroring.
func TestHostedGHWaitsThroughLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	base := "http://" + ln.Addr().String()
	h := app.Handler()

	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "GW", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	newTask := func(title string) model.Task {
		t.Helper()
		tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "GW", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	status := func(key string) model.Status {
		t.Helper()
		d, err := st.GetTask(ctx, "GW", key)
		if err != nil {
			t.Fatal(err)
		}
		return d.Status
	}

	// 1. With no ptm-link connected, a gh wait made over MCP comes with a warning; a date wait does not.
	pr := newTask("Waits on a PR")
	text, isErr := mcpCall(t, h, tokA, "ptm_update", `{"project":"GW","task":"`+pr.Key+`","action":"block","wait_kind":"gh_pr","wait_target":"owner/repo#42"}`)
	if isErr || !strings.Contains(text, "only through a connected ptm-link") {
		t.Fatalf("gh wait without a link: isErr=%v %s", isErr, text)
	}
	dated := newTask("Waits on a date")
	text, isErr = mcpCall(t, h, tokA, "ptm_update", `{"project":"GW","task":"`+dated.Key+`","action":"block","wait_kind":"date","wait_target":"2999-01-01"}`)
	if isErr || strings.Contains(text, "ptm-link") {
		t.Fatalf("date wait: isErr=%v %s", isErr, text)
	}

	// 2. No ptm-link connected: nothing clears and nothing errors.
	st.SetWaitChecker(app.waitChecker(me.ID))
	cleared, err := st.EvaluateWaits(ctx, "GW", false)
	if err != nil || len(cleared) != 0 || status(pr.Key) != model.StatusBlocked {
		t.Fatalf("without a link: cleared=%+v err=%v status=%s", cleared, err, status(pr.Key))
	}
	if d, err := st.GetTask(ctx, "GW", pr.Key); err != nil || d.WaitCheck == nil || d.WaitCheck.LastError != "no ptm-link is connected to check it" {
		t.Fatalf("the task does not say why: %+v %v", d.WaitCheck, err)
	}

	// 3. Machine "a" has no gh; machine "b" answers merged. The wait clears through "b".
	noGH := &ghLinkPlayer{app: app, tok: tokA, answer: func(model.WaitGHPayload) (string, string) { return "", model.ErrCodeGHUnavailable }}
	withGH := &ghLinkPlayer{app: app, tok: tokA, answer: func(p model.WaitGHPayload) (string, string) {
		if p.Kind == model.WaitGHPR && p.Target == "owner/repo#42" {
			return `{"state":"MERGED","mergedAt":"2026-12-12T00:00:00Z"}`, ""
		}
		return `{"state":"OPEN","mergedAt":""}`, ""
	}}
	for machine, p := range map[string]*ghLinkPlayer{"a": noGH, "b": withGH} {
		lines, _ := openStream(t, base, tokA, machine)
		go p.serve(lines)
	}
	for deadline := time.Now().Add(10 * time.Second); len(app.linkedMachines(me.ID)) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("ptm-link streams did not connect")
		}
	}
	// Linked now: a new gh wait has no warning.
	other := newTask("Waits on another PR")
	text, isErr = mcpCall(t, h, tokA, "ptm_update", `{"project":"GW","task":"`+other.Key+`","action":"block","wait_kind":"gh_pr","wait_target":"7"}`)
	if isErr || strings.Contains(text, "ptm-link") {
		t.Fatalf("gh wait with a link: isErr=%v %s", isErr, text)
	}
	cleared, err = st.EvaluateWaits(ctx, "GW", false)
	if err != nil || len(cleared) != 1 || cleared[0].Key != pr.Key || status(pr.Key) != model.StatusTodo || status(other.Key) != model.StatusBlocked {
		t.Fatalf("with a link: cleared=%+v err=%v", cleared, err)
	}
	// The two waits are checked side by side, so both may ask "a" before it says it has no gh.
	askedA := noGH.asked()
	if askedA < 1 || askedA > 2 || withGH.asked() != 2 {
		t.Fatalf("machine a asked %d times (want 1 or 2: then skipped), b %d (want 2)", askedA, withGH.asked())
	}

	// 4. Answers are reused for a minute: another evaluation sends no command.
	if _, err := st.EvaluateWaits(ctx, "GW", false); err != nil {
		t.Fatal(err)
	}
	if noGH.asked() != askedA || withGH.asked() != 2 {
		t.Fatalf("cached answers were not reused: a=%d b=%d", noGH.asked(), withGH.asked())
	}
}
