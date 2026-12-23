package link

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/link/runner"
	"ptm/internal/model"
	"ptm/internal/projpath"
	"ptm/internal/store"
)

// fakeRunner stands in for the T3 runner: it "launches" a thread whose id the test chose.
type fakeRunner struct {
	mu        sync.Mutex
	next      string // thread id of the next launch
	state     string // what Inspect reports; "" = running
	launched  []runner.LaunchSpec
	delivered []string
	cancelled []string
}

func (f *fakeRunner) Capabilities(context.Context) runner.Capabilities {
	return runner.Capabilities{Adapter: runner.AdapterT3, Available: true, SupportsLaunch: true, SupportsCancel: true,
		CancelMode: runner.CancelSoftHookStop, SupportsWorktree: true, LiveUI: true,
		Providers: []runner.ProviderOffering{{Provider: "claude", Models: []string{"claude-haiku-5-5"}}}}
}

func (f *fakeRunner) Launch(_ context.Context, spec runner.LaunchSpec) (runner.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launched = append(f.launched, spec)
	return runner.Handle{Adapter: runner.AdapterT3, ExternalID: f.next, SessionKey: "t3:" + f.next,
		ThreadURL: "https://t3.example/" + f.next, Branch: spec.TaskBranch,
		CancelMode: runner.CancelSoftHookStop}, nil
}

func (f *fakeRunner) Inspect(_ context.Context, h runner.Handle) (runner.RunStatus, error) {
	if f.state != "" {
		return runner.RunStatus{State: f.state}, nil
	}
	return runner.RunStatus{State: runner.StateRunning, ActiveRunID: "run-" + h.ExternalID}, nil
}

func (f *fakeRunner) Deliver(_ context.Context, h runner.Handle, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, h.ExternalID+": "+text)
	return nil
}

func (f *fakeRunner) Cancel(_ context.Context, h runner.Handle, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled = append(f.cancelled, h.ExternalID)
	return nil
}

// cmd runs one link command for the world's user on "pi" and decodes its result into out.
func (w *world) cmd(kind, task string, runID int64, payload any, out any) model.LinkCommandResult {
	w.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	res, err := w.app.RunLinkCommand(context.Background(), w.userID, "pi",
		model.LinkCommand{Kind: kind, ProjectKey: "TM", TaskKey: task, RunID: runID, Payload: raw})
	if err != nil {
		w.t.Fatalf("%s: %v", kind, err)
	}
	if out != nil && res.OK {
		if err := json.Unmarshal(res.Result, out); err != nil {
			w.t.Fatalf("%s result %s: %v", kind, res.Result, err)
		}
	}
	return res
}

func (w *world) machine() (model.MachineCapabilities, bool) {
	ms, err := w.st.ListMachineCapabilities(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	for _, m := range ms {
		if m.Machine == "pi" {
			return m, true
		}
	}
	return model.MachineCapabilities{}, false
}

func TestDispatchCommandsOverLink(t *testing.T) {
	fake := &fakeRunner{next: "th-dispatch"}
	w := newWorld(t, func(d *Daemon) { d.Runners = map[string]runner.Runner{runner.AdapterT3: fake} })
	ctx := context.Background()

	// ptm-link reports its capabilities when it connects.
	w.until("capabilities are reported", func() bool { _, ok := w.machine(); return ok })
	m, _ := w.machine()
	if !m.DispatchEnabled || m.MaxConcurrency != maxDispatchWorkers || m.OS == "" ||
		!strings.Contains(string(m.Adapters), `"adapter":"script"`) || !strings.Contains(string(m.Adapters), `"adapter":"t3"`) ||
		!strings.Contains(string(m.Providers), "claude-haiku-5-5") {
		t.Fatalf("capabilities: %+v adapters=%s providers=%s", m, m.Adapters, m.Providers)
	}

	// Once an agent works in the repository, runner.probe reports it as a checkout of TM.
	w.claude("one", "SessionStart", "")
	w.name("one")
	var probed model.MachineCapabilities
	if res := w.cmd(model.LinkCmdRunnerProbe, "", 0, struct{}{}, &probed); !res.OK {
		t.Fatalf("probe: %+v", res)
	}
	var repos []model.MachineRepo
	_ = json.Unmarshal(probed.Repos, &repos)
	if len(repos) != 1 || repos[0].ProjectKey != "TM" || repos[0].RootPath != projpath.Resolve(w.repo) {
		t.Fatalf("probe repos: %s", probed.Repos)
	}

	// script.run runs argv in the checkout, never through a shell, and reports compactly.
	var sr ScriptRunResult
	if res := w.cmd(model.LinkCmdScriptRun, "", 0, model.ScriptRunPayload{Command: []string{"sh", "-c", "pwd; echo boom; exit 3"}}, &sr); !res.OK {
		t.Fatalf("script.run: %+v", res)
	}
	if sr.OK || sr.ExitCode != 3 || !strings.Contains(sr.Excerpt, "boom") || !strings.Contains(sr.Excerpt, "repo") {
		t.Fatalf("failing script: %+v", sr)
	}
	sr = ScriptRunResult{}
	if w.cmd(model.LinkCmdScriptRun, "", 0, model.ScriptRunPayload{Dir: w.repo, Shell: "echo ok"}, &sr); !sr.OK || sr.ExitCode != 0 {
		t.Fatalf("passing script: %+v", sr)
	}
	// A destructive command needs the user's approval, even if the Pi sends it.
	if res := w.cmd(model.LinkCmdScriptRun, "", 0, model.ScriptRunPayload{Dir: w.repo, Shell: "git push --force origin main"}, nil); res.OK || res.ErrorCode != "APPROVAL_REQUIRED" {
		t.Fatalf("force push ran: %+v", res)
	}
	if res := w.cmd(model.LinkCmdScriptRun, "", 0, model.ScriptRunPayload{Dir: w.repo}, nil); res.OK || res.ErrorCode != model.ErrCodeValidation {
		t.Fatalf("script.run without a command: %+v", res)
	}

	// runner.launch for a run whose agent the Pi pre-claimed: the session is bound to that agent
	// and the run records its thread, so the thread's first hook joins as it and learns its task.
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Dispatched work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: "cedar"}); err != nil {
		t.Fatal(err)
	}
	run, err := w.st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "TM", TaskKey: tk.Key, Machine: "pi",
		Adapter: "t3", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", ParentBranch: "main", TaskBranch: "tm-1", AgentName: "cedar"})
	if err != nil {
		t.Fatal(err)
	}
	var h model.RunnerHandle
	workerTok := "ptm_w_" + strings.Repeat("ab", 32)
	res := w.cmd(model.LinkCmdRunnerLaunch, tk.Key, run.ID, model.RunnerLaunchPayload{Agent: "cedar", Title: tk.Title,
		ParentBranch: "main", TaskBranch: "tm-1", Provider: "claude", Model: "claude-haiku-5-5", Prompt: "do it",
		WorkerMCP: &model.WorkerMCP{Path: "/mcp?worker=" + tk.Key + "&agent=cedar", Token: workerTok}}, &h)
	if !res.OK || h.SessionKey != "t3:th-dispatch" {
		t.Fatalf("launch: %+v %+v", res, h)
	}
	fake.mu.Lock()
	spec := fake.launched[0]
	fake.mu.Unlock()
	if spec.RepoPath != projpath.Resolve(w.repo) || spec.TaskKey != tk.Key || spec.RunID != run.ID || spec.ProjectKey != "TM" {
		t.Fatalf("launch spec: %+v", spec)
	}
	// The worker MCP path is resolved against the server ptm-link is connected to (PTM-494),
	// and the finished command keeps no copy of the token.
	if wm := spec.WorkerMCP; wm == nil || wm.Token != workerTok || wm.URL != w.d.Client.BaseURL()+"/mcp?worker="+tk.Key+"&agent=cedar" {
		t.Fatalf("launch worker mcp: %+v", spec.WorkerMCP)
	}
	if stored, err := w.st.GetLinkCommand(ctx, res.CommandID); err != nil || strings.Contains(string(stored.Payload), workerTok) ||
		!strings.Contains(string(stored.Payload), `"token":"[redacted]"`) {
		t.Fatalf("stored runner.launch payload: %s (%v)", stored.Payload, err)
	}
	team, _ := w.st.TeamStatus(ctx, "TM")
	agents := team.Agents
	var cedar model.Agent
	for _, a := range agents {
		if a.Name == "cedar" {
			cedar = a
		}
	}
	if cedar.SessionKey != "t3:th-dispatch" || cedar.Thread != "th-dispatch" || cedar.Machine != "pi" {
		t.Fatalf("cedar not bound: %+v", cedar)
	}
	if r, _ := w.st.GetDispatchRun(ctx, run.ID); r.ThreadID != "th-dispatch" || r.ThreadURL == "" {
		t.Fatalf("run thread: %+v", r)
	}
	out := w.claude("th-dispatch", "SessionStart", "")
	if !strings.Contains(out, `You are agent \"cedar\"`) || !strings.Contains(out, "Assigned "+tk.Key+" on branch tm-1 (parent: main)") {
		t.Fatalf("dispatched intro: %s", out)
	}

	// inspect, deliver and cancel go to the adapter that launched the run.
	var status runner.RunStatus
	if w.cmd(model.LinkCmdRunnerInspect, "", 0, model.RunnerInspectPayload{Handle: h}, &status); status.State != runner.StateRunning {
		t.Fatalf("inspect: %+v", status)
	}
	if res := w.cmd(model.LinkCmdRunnerDeliver, "", 0, model.RunnerDeliverPayload{Handle: h, Text: "tests fail"}, nil); !res.OK {
		t.Fatalf("deliver: %+v", res)
	}
	var cr model.RunnerCancelResult
	if w.cmd(model.LinkCmdRunnerCancel, "", 0, model.RunnerCancelPayload{Handle: h}, &cr); !cr.Cancelled || cr.CancelMode != runner.CancelSoftHookStop {
		t.Fatalf("cancel: %+v", cr)
	}
	fake.mu.Lock()
	if len(fake.delivered) != 1 || len(fake.cancelled) != 1 {
		t.Fatalf("fake saw %v %v", fake.delivered, fake.cancelled)
	}
	fake.mu.Unlock()
	if res := w.cmd(model.LinkCmdRunnerInspect, "", 0, model.RunnerInspectPayload{Handle: model.RunnerHandle{Adapter: "nope", ExternalID: "x"}}, nil); res.OK || res.ErrorCode != "UNSUPPORTED_ADAPTER" {
		t.Fatalf("unknown adapter: %+v", res)
	}

	// Another user can never reach this machine.
	if _, err := w.app.RunLinkCommand(ctx, w.userID+1000, "pi", model.LinkCommand{Kind: model.LinkCmdScriptRun}); err == nil {
		t.Fatal("another user's command reached pi")
	}
}

// The thread's first hook may beat the Pi's binding: the session joins under a name of its own,
// then the binding retires that name and ptm-link adopts the pre-claimed agent and its task.
func TestLaunchedSessionAdoptsPreclaimedAgentAfterJoining(t *testing.T) {
	fake := &fakeRunner{next: "th-race"}
	w := newWorld(t, func(d *Daemon) { d.Runners = map[string]runner.Runner{runner.AdapterT3: fake} })
	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Raced"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: "dune"}); err != nil {
		t.Fatal(err)
	}
	run, err := w.st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "TM", TaskKey: tk.Key, Machine: "pi",
		Adapter: "t3", TaskBranch: "tm-1", ParentBranch: "main", AgentName: "dune",
		Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}

	w.claude("th-race", "SessionStart", "")
	stray := w.name("th-race")
	if stray == "dune" {
		t.Fatal("joined as dune before the binding")
	}
	if res := w.cmd(model.LinkCmdRunnerLaunch, tk.Key, run.ID, model.RunnerLaunchPayload{Agent: "dune", RepoPath: w.repo,
		ParentBranch: "main", TaskBranch: "tm-1", Prompt: "go"}, nil); !res.OK {
		t.Fatalf("launch: %+v", res)
	}
	w.until("the session adopts dune", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:th-race"]
		return s != nil && s.name == "dune" && s.dispatch != nil
	})
	out := w.claude("th-race", "UserPromptSubmit", "")
	if !strings.Contains(out, `You are agent \"dune\"`) || !strings.Contains(out, "Assigned "+tk.Key) {
		t.Fatalf("intro after adoption: %s", out)
	}
	team, _ := w.st.TeamStatus(ctx, "TM")
	for _, a := range team.Agents {
		if a.Name == stray {
			t.Fatalf("stray agent %s is still on the team", stray)
		}
	}
}

func TestNoDispatchRefusesDispatchedWork(t *testing.T) {
	fake := &fakeRunner{next: "th-off"}
	w := newWorld(t, func(d *Daemon) {
		d.NoDispatch = true
		d.Runners = map[string]runner.Runner{runner.AdapterT3: fake}
	})
	w.until("capabilities are reported", func() bool { _, ok := w.machine(); return ok })
	if m, _ := w.machine(); m.DispatchEnabled {
		t.Fatalf("opted-out machine reported dispatch_enabled: %+v", m)
	}
	// The Pi refuses before queueing; ptm-link refuses too, should a command get through.
	raw, _ := json.Marshal(model.ScriptRunPayload{Dir: w.repo, Shell: "true"})
	if _, err := w.app.RunLinkCommand(context.Background(), w.userID, "pi", model.LinkCommand{Kind: model.LinkCmdScriptRun, Payload: raw}); err == nil ||
		!strings.Contains(err.Error(), "does not accept dispatched work") {
		t.Fatalf("server let script.run through: %v", err)
	}
	if _, err := w.d.executeDispatch(context.Background(), model.LinkCommand{Kind: model.LinkCmdRunnerProbe}); err == nil ||
		!strings.Contains(err.Error(), "does not accept dispatched work") {
		t.Fatalf("daemon ran runner.probe: %v", err)
	}
	for _, kind := range []string{model.LinkCmdRunnerLaunch, model.LinkCmdRunnerDeliver} {
		if _, err := w.app.RunLinkCommand(context.Background(), w.userID, "pi", model.LinkCommand{Kind: kind}); err == nil ||
			!strings.Contains(err.Error(), "does not accept dispatched work") {
			t.Fatalf("server let %s through: %v", kind, err)
		}
		if _, err := w.d.executeDispatch(context.Background(), model.LinkCommand{Kind: kind}); err == nil ||
			!strings.Contains(err.Error(), "does not accept dispatched work") {
			t.Fatalf("daemon ran %s: %v", kind, err)
		}
	}
	// A run started before the user opted out can still be looked at and stopped (PTM-968).
	h := model.RunnerHandle{Adapter: runner.AdapterT3, ExternalID: "th-old"}
	if res := w.cmd(model.LinkCmdRunnerInspect, "", 0, model.RunnerInspectPayload{Handle: h}, nil); !res.OK {
		t.Fatalf("runner.inspect: %+v", res)
	}
	if res := w.cmd(model.LinkCmdRunnerCancel, "", 0, model.RunnerCancelPayload{Handle: h, Reason: "stop"}, nil); !res.OK || len(fake.cancelled) != 1 {
		t.Fatalf("runner.cancel: %+v, cancelled %v", res, fake.cancelled)
	}
	// Messaging and git commands still work.
	var st struct {
		Branch string `json:"branch"`
	}
	if res := w.cmd(model.LinkCmdGitStatus, "", 0, model.GitStatusPayload{Dir: w.repo}, &st); res.ErrorCode == ErrCodeDispatchDisabled {
		t.Fatalf("git.status refused: %+v", res)
	}
}

// TestVerdictOfASessionKnownBeforeItsFirstHook: PTM-525. ptm-link often learns a launched
// session from the server's agent list before the session's first hook (it also relearns every
// session that way after a restart). Such a session never joins, so the list must say which run
// it works for, or its final message, a reviewer's verdict, is dropped at the turn's end.
func TestVerdictOfASessionKnownBeforeItsFirstHook(t *testing.T) {
	const verdict = `{"verdict":"request_changes","reasons":"races","changes":"1. Lock it."}`
	reply, err := json.Marshal("I reviewed the diff.\n" + verdict)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"antigravity", "claude"} { // a stopped thread may go on with Claude
		t.Run(provider, func(t *testing.T) {
			fake := &fakeRunner{next: "th-review", state: runner.StateIdle}
			w := newWorld(t, func(d *Daemon) { d.Runners = map[string]runner.Runner{runner.AdapterT3: fake} })
			ctx := context.Background()
			tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Reviewed"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: "dune"}); err != nil {
				t.Fatal(err)
			}
			worker, err := w.st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "TM", TaskKey: tk.Key, Machine: "pi",
				Adapter: "t3", TaskBranch: "tm-1", ParentBranch: "main", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
			if err != nil {
				t.Fatal(err)
			}
			run, err := w.st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "TM", TaskKey: tk.Key, Machine: "pi", ParentRunID: &worker.ID,
				Adapter: "t3", TaskBranch: "tm-1", ParentBranch: "main", AgentName: "dune", Role: model.RoleConsult,
				Purpose: model.PurposeReview, Provider: "antigravity", Model: "gemini-4-neon", Effort: "low"})
			if err != nil {
				t.Fatal(err)
			}
			if res := w.cmd(model.LinkCmdRunnerLaunch, tk.Key, run.ID, model.RunnerLaunchPayload{Agent: "dune", RepoPath: w.repo,
				ParentBranch: "main", TaskBranch: "tm-1", Prompt: "review"}, nil); !res.OK {
				t.Fatalf("launch: %+v", res)
			}
			running := model.RunRunning
			if _, err := w.st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &running}); err != nil {
				t.Fatal(err)
			}
			if got := w.name("th-review"); got != "dune" { // from the list: no hook has run yet
				t.Fatalf("listed as %q", got)
			}

			if provider == "antigravity" {
				path := agyTranscript(t, agyUser, agyCall, agyResult, `{"source":"MODEL","type":"PLANNER_RESPONSE","content":`+string(reply)+`}`)
				w.agy("th-review", "PreInvocation", "")
				w.agy("th-review", "Stop", `,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+path+`"`)
			} else {
				w.claude("th-review", "UserPromptSubmit", "")
				w.claude("th-review", "Stop", `,"last_assistant_message":`+string(reply))
			}
			var ended model.DispatchRun
			w.until("the review ends", func() bool {
				ended, _ = w.st.GetDispatchRun(ctx, run.ID)
				return ended.Summary != "" || model.RunStateTerminal(ended.State)
			})
			if v, ok := dispatch.ParseVerdict(ended.Summary); !ok || v.Verdict != dispatch.VerdictRequestChanges {
				t.Fatalf("the verdict was lost: %q", ended.Summary)
			}
		})
	}
}

// Long verifications on a machine never hold up stopping, messaging or looking at a run (PTM-919).
func TestControlCommandsDoNotWaitForVerifications(t *testing.T) {
	fake := &fakeRunner{}
	w := newWorld(t, func(d *Daemon) { d.Runners = map[string]runner.Runner{runner.AdapterT3: fake} })
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	var wg sync.WaitGroup
	for i := range maxLinkCommandWorkers {
		raw, _ := json.Marshal(model.VerifyRunPayload{Dir: dir, NoReport: true,
			Commands: []string{fmt.Sprintf("touch started-%d; until [ -e release ]; do sleep 0.05; done", i)}})
		wg.Go(func() {
			_, _ = w.app.RunLinkCommand(context.Background(), w.userID, "pi", model.LinkCommand{Kind: model.LinkCmdVerifyRun, ProjectKey: "TM", Payload: raw})
		})
	}
	defer wg.Wait()
	defer func() { _ = os.WriteFile(release, nil, 0o600) }()
	w.until("every verification runs", func() bool {
		m, _ := filepath.Glob(filepath.Join(dir, "started-*"))
		return len(m) == maxLinkCommandWorkers
	})

	h := model.RunnerHandle{Adapter: runner.AdapterT3, ExternalID: "th"}
	for kind, payload := range map[string]any{
		model.LinkCmdRunnerCancel:  model.RunnerCancelPayload{Handle: h},
		model.LinkCmdRunnerDeliver: model.RunnerDeliverPayload{Handle: h, Text: "hi"},
		model.LinkCmdRunnerInspect: model.RunnerInspectPayload{Handle: h},
	} {
		raw, _ := json.Marshal(payload)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{Kind: kind, ProjectKey: "TM", Payload: raw})
		cancel()
		if err != nil || !res.OK {
			t.Errorf("%s while verifications run: %+v %v", kind, res, err)
		}
	}
}
