package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// sendAsync runs one link command on "pi" in the background.
func (w *world) sendAsync(kind string, payload any) <-chan model.LinkCommandResult {
	w.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	out := make(chan model.LinkCommandResult, 1)
	go func() {
		res, err := w.app.RunLinkCommand(context.Background(), w.userID, "pi",
			model.LinkCommand{Kind: kind, ProjectKey: "TM", Payload: raw})
		if err != nil {
			res.Error = err.Error()
		}
		out <- res
	}()
	return out
}

// offerUpdate offers d a new build and returns a channel that closes when it would restart.
func offerUpdate(t *testing.T, d *Daemon) <-chan struct{} {
	t.Helper()
	program := []byte("#!/bin/sh\n# new program\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(program) }))
	t.Cleanup(srv.Close)
	exe := filepath.Join(t.TempDir(), "ptm-link")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	u := &Updater{Exe: exe, Logf: t.Logf, Drain: d.Drain, Done: func() { close(done) }}
	u.Offer(context.Background(), Client{Server: srv.URL}, model.LinkBuild{File: "ptm-link-linux-arm64", SHA256: hashOf(program)})
	return done
}

func notYet(t *testing.T, done <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("restarted %s", why)
	case <-time.After(400 * time.Millisecond):
	}
}

func soon(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("never restarted")
	}
}

// gated is a shell command that runs until the returned func is called.
func gated(t *testing.T) (string, func()) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate")
	open := func() { _ = os.WriteFile(gate, nil, 0o600) }
	t.Cleanup(open)
	return "while [ ! -e '" + gate + "' ]; do sleep 0.02; done", open
}

func TestUpdateProceedsAtOnceWhenIdle(t *testing.T) {
	d := &Daemon{Logf: t.Logf, NoProviderProbe: true, DrainSettle: time.Hour}
	soon(t, offerUpdate(t, d))
}

func TestUpdateWaitsForScriptRun(t *testing.T) {
	ctx := context.Background()
	d := &Daemon{Logf: t.Logf, NoProviderProbe: true, DrainSettle: 50 * time.Millisecond}
	r, err := d.runnerFor(runner.AdapterScript)
	if err != nil {
		t.Fatal(err)
	}
	script, finish := gated(t)
	h, err := r.Launch(ctx, runner.LaunchSpec{RepoPath: t.TempDir(), Command: []string{script}, Options: map[string]string{"shell": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	done := offerUpdate(t, d)
	notYet(t, done, "while a script was running")
	finish()
	notYet(t, done, "before the server collected the result")
	if _, err := r.Inspect(ctx, h); err != nil {
		t.Fatal(err)
	}
	soon(t, done)
}

func TestDrainWaitsForCommandsAndRefusesLaunches(t *testing.T) {
	w := newWorld(t, func(d *Daemon) { d.DrainSettle = 50 * time.Millisecond })
	script, finish := gated(t)
	running := w.sendAsync(model.LinkCmdScriptRun, model.ScriptRunPayload{Dir: w.repo, Shell: script})
	w.until("the script is in flight", func() bool { return len(w.d.busy()) == 1 })
	done := offerUpdate(t, w.d)
	notYet(t, done, "while script.run was in flight")

	for kind, payload := range map[string]any{
		model.LinkCmdScriptRun:    model.ScriptRunPayload{Dir: w.repo, Shell: "true"},
		model.LinkCmdRunnerLaunch: model.RunnerLaunchPayload{Adapter: runner.AdapterScript, RepoPath: w.repo, Command: []string{"true"}},
	} {
		if res := <-w.sendAsync(kind, payload); res.OK || res.ErrorCode != model.ErrCodeLinkUpdating {
			t.Fatalf("%s during the drain: %+v", kind, res)
		}
	}
	finish()
	soon(t, done)
	if res := <-running; !res.OK {
		t.Fatalf("the running script: %+v", res)
	}
}

func TestDrainCancelsWhatIsLeftAfterTheCap(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, func(d *Daemon) { d.DrainCap = 500 * time.Millisecond })
	r, err := w.d.runnerFor(runner.AdapterScript)
	if err != nil {
		t.Fatal(err)
	}
	h, err := r.Launch(ctx, runner.LaunchSpec{RepoPath: w.repo, Command: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	running := w.sendAsync(model.LinkCmdScriptRun, model.ScriptRunPayload{Dir: w.repo, Shell: "sleep 60"})
	w.until("both are running", func() bool { return len(w.d.busy()) == 2 })
	soon(t, offerUpdate(t, w.d))
	if st, err := r.Inspect(ctx, h); err != nil || st.State != runner.StateCancelled {
		t.Fatalf("runner run: %+v %v", st, err)
	}
	select {
	case res := <-running:
		var sr ScriptRunResult
		if err := json.Unmarshal(res.Result, &sr); err != nil || !sr.Cancelled {
			t.Fatalf("script.run was not cancelled: %+v %v", res, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result for the cancelled script.run")
	}
}
