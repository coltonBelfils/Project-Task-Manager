package t3

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/link/runner"
)

// fakeT3 writes a t3 stand-in that records each call's argv and stdin in dir/calls and
// answers from dir/<subcommand>.json (or fails with dir/<subcommand>.err on stderr, or with
// dir/<subcommand>.err-once on the first call only).
func fakeT3(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "t3")
	script := `#!/bin/sh
d="` + dir + `"
sub="$1"; case "$1" in thread|project) sub="$1-$2";; esac
{ printf 'ARGS'; for a in "$@"; do printf ' [%s]' "$a"; done; printf '\n'; } >> "$d/calls"
case " $* " in *" - "*) printf 'STDIN %s\n' "$(cat)" >> "$d/calls";; esac
if [ -f "$d/$sub.err" ]; then cat "$d/$sub.err" >&2; exit 1; fi
if [ -f "$d/$sub.err-once" ]; then cat "$d/$sub.err-once" >&2; rm "$d/$sub.err-once"; exit 1; fi
[ -f "$d/$sub.json" ] && cat "$d/$sub.json"
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func put(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func calls(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return string(b)
}

func newRunner(t *testing.T) (*Runner, string) {
	bin, dir := fakeT3(t)
	return &Runner{Bin: bin, Cancels: runner.NewCancelRegistry(filepath.Join(t.TempDir(), "cancelled.json")),
		SettingsPath: filepath.Join(dir, "settings.json"), LookPath: func(string) (string, error) { return "/bin/x", nil }}, dir
}

const showRunning = `{"thread":{"threadId":"th-1","link":"https://t3.example/t/th-1","status":"running","activeRunId":"run-9",
"latestRunId":"run-9","branch":"ptm-7","worktreePath":"/wt/ptm-7","pendingRequestCount":0,"archived":false},"messages":[],"error":null}`

func TestLaunchPassesPromptOnStdinAndBindsHandle(t *testing.T) {
	r, dir := newRunner(t)
	put(t, dir, "thread-start.json", `{"threadId":"th-1","projectId":"p-1","runId":"run-9"}`)
	put(t, dir, "thread-show.json", showRunning)

	h, err := r.Launch(context.Background(), runner.LaunchSpec{
		ProjectKey: "PTM", TaskKey: "PTM-7", Title: "Add  the\nthing", RepoPath: "/repo",
		ParentBranch: "release/1", TaskBranch: "ptm-7", Provider: "claude", Model: "claude-haiku-5-5",
		Effort: "low", Options: map[string]string{"a": "1"}, Prompt: "SECRET-PACKET do the task",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := runner.Handle{Adapter: "t3", ExternalID: "th-1", ThreadURL: "https://t3.example/t/th-1", WorktreePath: "/wt/ptm-7",
		Branch: "ptm-7", SessionKey: "t3:th-1", CancelMode: runner.CancelSoftHookStop}
	if h != want {
		t.Fatalf("handle = %+v\nwant %+v", h, want)
	}
	log := calls(t, dir)
	startLine := strings.SplitN(log, "\n", 2)[0]
	for _, frag := range []string{"[thread] [start] [/repo] [-]", "[--title] [PTM-7: Add the thing]", "[--json]",
		"[--provider] [claudeAgent] [--model] [claude-haiku-5-5]", "[--option] [a=1] [--option] [effort=low]",
		"[--worktree] [release/1] [--branch] [ptm-7]"} {
		if !strings.Contains(startLine, frag) {
			t.Errorf("start argv missing %q:\n%s", frag, startLine)
		}
	}
	if strings.Contains(startLine, "SECRET-PACKET") {
		t.Fatal("prompt leaked onto the command line")
	}
	if !strings.Contains(log, "STDIN SECRET-PACKET do the task") {
		t.Fatalf("prompt not on stdin:\n%s", log)
	}
	if !strings.Contains(log, "[thread] [show] [--messages] [1] [--json] [th-1]") {
		t.Fatalf("handle not hydrated with show:\n%s", log)
	}
}

// T3 cannot run a thread in an existing worktree (PTM-413): it would resolve the path to its
// project and run in the main checkout, so the runner refuses before calling t3.
func TestLaunchRefusesAnExistingWorktree(t *testing.T) {
	r, dir := newRunner(t)
	_, err := r.Launch(context.Background(), runner.LaunchSpec{TaskKey: "PTM-8", RepoPath: "/repo", WorktreePath: "/wt/ptm-8",
		ParentBranch: "main", TaskBranch: "ptm-8", Prompt: "continue"})
	if err == nil || !strings.Contains(err.Error(), "existing worktree") {
		t.Fatalf("err = %v", err)
	}
	if c := calls(t, dir); c != "" {
		t.Fatalf("t3 was called:\n%s", c)
	}
}

// A successor run gets a new worktree from its predecessor's branch, on a branch of its own.
func TestLaunchSuccessorStartsFromThePreviousBranch(t *testing.T) {
	r, dir := newRunner(t)
	r.BaseDir = "/t3home"
	put(t, dir, "thread-start.json", `{"threadId":"th-1","projectId":"p","runId":null}`)
	put(t, dir, "thread-show.json", strings.ReplaceAll(showRunning, "ptm-7", "ptm-7-r3"))
	h, err := r.Launch(context.Background(), runner.LaunchSpec{TaskKey: "PTM-7", RepoPath: "/repo", ParentBranch: "main",
		TaskBranch: "ptm-7-r3", StartPoint: "ptm-7", Prompt: "continue"})
	if err != nil {
		t.Fatal(err)
	}
	if h.WorktreePath != "/wt/ptm-7-r3" || h.Branch != "ptm-7-r3" {
		t.Fatalf("handle = %+v", h)
	}
	start := strings.SplitN(calls(t, dir), "\n", 2)[0]
	if !strings.Contains(start, "[start] [/repo] [-]") || !strings.Contains(start, "[--worktree] [ptm-7] [--branch] [ptm-7-r3]") ||
		strings.Contains(start, "--provider") || !strings.Contains(start, "[--base-dir] [/t3home]") {
		t.Fatalf("argv = %s", start)
	}
}

func TestLaunchArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		spec runner.LaunchSpec
		want string
	}{
		"in the repo": {runner.LaunchSpec{RepoPath: "/r", TaskKey: "K-1"},
			"thread start /r - --title K-1 --json"},
		"from the parent": {runner.LaunchSpec{RepoPath: "/r", TaskKey: "K-1", ParentBranch: "main", TaskBranch: "k-1"},
			"thread start /r - --title K-1 --json --worktree main --branch k-1"},
		"from a start point": {runner.LaunchSpec{RepoPath: "/r", TaskKey: "K-1", ParentBranch: "main", TaskBranch: "k-1-r4", StartPoint: "k-1"},
			"thread start /r - --title K-1 --json --worktree k-1 --branch k-1-r4"},
		"model and effort": {runner.LaunchSpec{RepoPath: "/r", TaskKey: "K-1", Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "low"},
			"thread start /r - --title K-1 --json --provider antigravity --model gemini-4-hydrogen --option thought_level=low"},
	} {
		if got := strings.Join(LaunchArgs(tc.spec), " "); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
}

func TestCheckWorktreeHandle(t *testing.T) {
	spec := runner.LaunchSpec{RepoPath: "/repo", ParentBranch: "main", TaskBranch: "ptm-7"}
	good := runner.Handle{WorktreePath: "/t3/worktrees/repo/ptm-7-ab12", Branch: "ptm-7"}
	if msg := CheckWorktreeHandle(spec, good, nil); msg != "" {
		t.Fatalf("good handle refused: %s", msg)
	}
	for name, tc := range map[string]struct {
		h    runner.Handle
		err  error
		want string
	}{
		"show failed":    {good, errors.New("boom"), "could not be read back"},
		"no worktree":    {runner.Handle{Branch: "ptm-7"}, nil, "no worktree"},
		"main checkout":  {runner.Handle{WorktreePath: "/repo/", Branch: "ptm-7"}, nil, "main checkout"},
		"parent branch":  {runner.Handle{WorktreePath: "/t3/wt", Branch: "main"}, nil, `"main", not the task branch`},
		"no branch":      {runner.Handle{WorktreePath: "/t3/wt"}, nil, "not the task branch"},
		"another branch": {runner.Handle{WorktreePath: "/t3/wt", Branch: "other"}, nil, "requested task branch"},
	} {
		if got := CheckWorktreeHandle(spec, tc.h, tc.err); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want it to mention %q", name, got, tc.want)
		}
	}
}

// The drill's failure (PTM-413): T3 ran the thread in the project root on the parent branch.
// The launch fails, and the thread is soft-stopped so it edits nothing.
func TestLaunchStopsAThreadOutsideItsWorktree(t *testing.T) {
	r, dir := newRunner(t)
	r.ShowRetries, r.ShowDelay = 1, time.Millisecond
	put(t, dir, "thread-start.json", `{"threadId":"th-1","projectId":"p","runId":"run-1"}`)
	put(t, dir, "thread-show.json", `{"thread":{"threadId":"th-1","status":"running","activeRunId":"run-1","branch":"main","worktreePath":null},"error":null}`)
	_, err := r.Launch(context.Background(), runner.LaunchSpec{TaskKey: "DRL-6", RepoPath: "/repo", ParentBranch: "main",
		TaskBranch: "drl-6", Prompt: "do it"})
	if err == nil || !strings.Contains(err.Error(), "no worktree") || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("err = %v", err)
	}
	if ok, _ := r.cancels().Cancelled(SessionKey("th-1")); !ok {
		t.Fatal("the thread's edits are not denied")
	}
	log := calls(t, dir)
	if n := strings.Count(log, "[thread] [show]"); n != 2 {
		t.Fatalf("show ran %d times, want a retry:\n%s", n, log)
	}
	if !strings.Contains(log, "[thread] [send] [th-1] [-]") {
		t.Fatalf("no stop message:\n%s", log)
	}
}

func TestLaunchValidationAndErrors(t *testing.T) {
	r, dir := newRunner(t)
	ctx := context.Background()
	for name, spec := range map[string]runner.LaunchSpec{
		"no path":         {Prompt: "x"},
		"no prompt":       {RepoPath: "/r", Prompt: "  "},
		"model only":      {RepoPath: "/r", Prompt: "x", Model: "m"},
		"options no pair": {RepoPath: "/r", Prompt: "x", Options: map[string]string{"effort": "low"}},
		"effort no pair":  {RepoPath: "/r", Prompt: "x", Effort: "high"},
		"branch no base":  {RepoPath: "/r", Prompt: "x", TaskBranch: "b"},
		"no task branch":  {RepoPath: "/r", Prompt: "x", ParentBranch: "main"},
		"parent as task":  {RepoPath: "/r", Prompt: "x", ParentBranch: "main", TaskBranch: "main"},
		"worktree only":   {WorktreePath: "/wt", Prompt: "x"},
	} {
		if _, err := r.Launch(ctx, spec); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if calls(t, dir) != "" {
		t.Fatal("invalid specs reached t3")
	}
	put(t, dir, "thread-start.err", "Provider instance claudeAgent is not configured. token sk-abcdefghijklmnop")
	_, err := r.Launch(ctx, runner.LaunchSpec{RepoPath: "/r", Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "sk-abc") {
		t.Fatalf("start error = %v", err)
	}
	os.Remove(filepath.Join(dir, "thread-start.err"))
	put(t, dir, "thread-start.json", `{}`)
	if _, err := r.Launch(ctx, runner.LaunchSpec{RepoPath: "/r", Prompt: "x"}); err == nil {
		t.Fatal("missing thread id accepted")
	}
	if _, err := (&Runner{}).Launch(ctx, runner.LaunchSpec{RepoPath: "/r", Prompt: "x"}); err == nil {
		t.Fatal("no binary accepted")
	}
}

func TestInspectMapsThreadStates(t *testing.T) {
	r, dir := newRunner(t)
	h := runner.Handle{Adapter: "t3", ExternalID: "th-1", SessionKey: "t3:th-1"}
	for _, c := range []struct {
		show, state, errSub string
	}{
		{showRunning, runner.StateRunning, ""},
		{`{"thread":{"status":"idle","activeRunId":null},"error":null}`, runner.StateIdle, ""},
		{`{"thread":{"status":"completed","activeRunId":null},"error":null}`, runner.StateIdle, ""},
		{`{"thread":{"status":"failed","activeRunId":null},"error":"tests failed"}`, runner.StateFailed, "tests failed"},
		{`{"thread":{"status":"failed","activeRunId":null},"error":"API Error: 429 rate_limit_error"}`, runner.StateRateLimited, "429"},
		{`{"thread":{"status":"interrupted","activeRunId":null},"error":null}`, runner.StateCancelled, ""},
		{`{"thread":{"status":"cancelled","activeRunId":null},"error":null}`, runner.StateCancelled, ""},
		{`{"thread":{"status":"idle","archived":true},"error":null}`, runner.StateMissing, ""},
		{`{"thread":{"status":"running","activeRunId":"r","pendingRequestCount":2},"error":null}`, runner.StateIdle, "waiting for 2"},
		{`{"thread":{"status":"starting","activeRunId":null},"error":null}`, runner.StateRunning, ""},
	} {
		put(t, dir, "thread-show.json", c.show)
		st, err := r.Inspect(context.Background(), h)
		if err != nil {
			t.Fatal(err)
		}
		if st.State != c.state || !strings.Contains(st.Error, c.errSub) {
			t.Errorf("%s: got %+v, want %s/%q", c.show, st, c.state, c.errSub)
		}
	}
	put(t, dir, "thread-show.err", "Thread th-1 is no longer available.")
	if st, err := r.Inspect(context.Background(), h); err != nil || st.State != runner.StateMissing {
		t.Fatalf("gone thread: %+v %v", st, err)
	}
	put(t, dir, "thread-show.err", "connection refused")
	if _, err := r.Inspect(context.Background(), h); err == nil {
		t.Fatal("service error hidden")
	}
	if _, err := r.Inspect(context.Background(), runner.Handle{}); !errors.Is(err, runner.ErrUnknownHandle) {
		t.Fatalf("empty handle: %v", err)
	}
}

func TestDeliverAndSoftHookStopCancel(t *testing.T) {
	r, dir := newRunner(t)
	ctx := context.Background()
	h := runner.Handle{Adapter: "t3", ExternalID: "th-1", SessionKey: "t3:th-1", CancelMode: runner.CancelSoftHookStop}

	if err := r.Deliver(ctx, h, "verify failed:\nFAIL TestX"); err != nil {
		t.Fatal(err)
	}
	if log := calls(t, dir); !strings.Contains(log, "[thread] [send] [th-1] [-]") || !strings.Contains(log, "STDIN verify failed:") {
		t.Fatalf("deliver:\n%s", log)
	}
	if err := r.Deliver(ctx, h, " "); err == nil {
		t.Fatal("empty deliver accepted")
	}

	if err := r.Cancel(ctx, h, ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.Cancels.Cancelled("t3:th-1"); !ok {
		t.Fatal("cancel not recorded for the hooks")
	}
	if !strings.Contains(calls(t, dir), "STDIN "+runner.CancelStopText) {
		t.Fatal("thread not told to stop")
	}
	put(t, dir, "thread-show.json", showRunning)
	if st, _ := r.Inspect(ctx, h); st.State != runner.StateCancelled || st.ActiveRunID != "run-9" {
		t.Fatalf("cancelled run = %+v", st)
	}
	if err := r.Deliver(ctx, h, "more work"); err == nil {
		t.Fatal("delivered to a cancelled run")
	}

	// The registry is written before the stop message, so a failed send still denies edits.
	h2 := runner.Handle{Adapter: "t3", ExternalID: "th-2"}
	put(t, dir, "thread-send.err", "service down")
	if err := r.Cancel(ctx, h2, ""); err == nil || !strings.Contains(err.Error(), "edits are denied") {
		t.Fatalf("cancel with failed send: %v", err)
	}
	if ok, _ := r.Cancels.Cancelled("t3:th-2"); !ok {
		t.Fatal("failed send left the session editable")
	}

	// A failover stop tells the thread why, not that the user cancelled it (PTM-427).
	os.Remove(filepath.Join(dir, "thread-send.err"))
	h3 := runner.Handle{Adapter: "t3", ExternalID: "th-3"}
	if err := r.Cancel(ctx, h3, runner.StopRateLimit); err != nil {
		t.Fatal(err)
	}
	if log := calls(t, dir); !strings.Contains(log, "STDIN "+runner.StopText(runner.StopRateLimit)) {
		t.Fatalf("failover stop message:\n%s", log)
	}
	if ok, why := r.Cancels.Cancelled("t3:th-3"); !ok || why != runner.StopRateLimit {
		t.Fatalf("failover stop recorded as %v %q", ok, why)
	}
	if ok, why := r.Cancels.Cancelled("t3:th-1"); !ok || why != runner.StopUser {
		t.Fatalf("user cancel recorded as %v %q", ok, why)
	}

	// Relaunching into a thread id clears its old cancel.
	os.Remove(filepath.Join(dir, "thread-send.err"))
	put(t, dir, "thread-start.json", `{"threadId":"th-2","runId":"r"}`)
	if _, err := r.Launch(ctx, runner.LaunchSpec{RepoPath: "/r", Prompt: "again"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.Cancels.Cancelled("t3:th-2"); ok {
		t.Fatal("relaunch kept the old cancel")
	}
}

func TestCapabilities(t *testing.T) {
	r, dir := newRunner(t)
	put(t, dir, "status.json", `{"service":{"supported":true,"installed":true,"installedVersion":"0.1.15"},"connect":{},"lan":{}}`)
	c := r.Capabilities(context.Background())
	if !c.Available || c.Version != "0.1.15" || c.Adapter != runner.AdapterT3 || c.CancelMode != runner.CancelSoftHookStop || !c.LiveUI || !c.SupportsWorktree {
		t.Fatalf("caps = %+v", c)
	}
	put(t, dir, "status.err", "no service")
	if c := r.Capabilities(context.Background()); c.Available {
		t.Fatal("broken t3 reported available")
	}
	if c := (&Runner{}).Capabilities(context.Background()); c.Available {
		t.Fatal("missing t3 reported available")
	}
}

func TestLaunchTitle(t *testing.T) {
	long := strings.Repeat("x", 200)
	for _, c := range []struct {
		spec runner.LaunchSpec
		want string
	}{
		{runner.LaunchSpec{TaskKey: "A-1", Title: "Do it"}, "A-1: Do it"},
		{runner.LaunchSpec{TaskKey: "A-1"}, "A-1"},
		{runner.LaunchSpec{}, "ptm dispatch"},
	} {
		if got := launchTitle(c.spec); got != c.want {
			t.Errorf("launchTitle(%+v) = %q, want %q", c.spec, got, c.want)
		}
	}
	if got := launchTitle(runner.LaunchSpec{Title: long}); len([]rune(got)) != 80 {
		t.Errorf("long title = %d runes", len([]rune(got)))
	}
}

func TestProviderAndEffortMapping(t *testing.T) {
	for provider, want := range map[string][2]string{
		"claude":      {"claudeAgent", "effort"},
		"antigravity": {"antigravity", "thought_level"},
		"codex":       {"codex", "reasoningEffort"},
		"myInstance":  {"myInstance", "effort"},
	} {
		if got := [2]string{InstanceID(provider), EffortOption(provider)}; got != want {
			t.Errorf("%s: got %v, want %v", provider, got, want)
		}
	}

	r, dir := newRunner(t)
	put(t, dir, "thread-start.json", `{"threadId":"th-1","projectId":"p-1","runId":"run-9"}`)
	put(t, dir, "thread-show.json", showRunning)
	if _, err := r.Launch(context.Background(), runner.LaunchSpec{RepoPath: "/repo", Prompt: "x",
		Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	start := strings.SplitN(calls(t, dir), "\n", 2)[0]
	if !strings.Contains(start, "[--provider] [antigravity] [--model] [gemini-4-hydrogen] [--option] [thought_level=xhigh]") {
		t.Fatalf("start argv: %s", start)
	}
}

func TestCapabilitiesListsT3Providers(t *testing.T) {
	r, dir := newRunner(t)
	put(t, dir, "status.json", `{"service":{"supported":true,"installed":true,"installedVersion":"0.1.15"}}`)
	put(t, dir, "settings.json", `{"providerInstances":{
		"claudeAgent":{"driver":"claudeAgent"},
		"codex":{"driver":"codex"},
		"antigravity":{"driver":"antigravity","enabled":true},
		"claudeWork":{"driver":"claudeAgent","enabled":false},
		"custom":{"driver":"somethingNew"}}}`)
	installed := map[string]bool{"claude": true, "agy": true} // codex is configured but not installed
	r.LookPath = func(name string) (string, error) {
		if installed[name] {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	got := func() string {
		var names []string
		for _, p := range r.Capabilities(context.Background()).Providers {
			if len(p.Models) != 0 {
				t.Fatalf("T3 offers any model of a provider: %+v", p)
			}
			names = append(names, p.Provider)
		}
		return strings.Join(names, ",")
	}
	if g := got(); g != "antigravity,claude,custom" {
		t.Fatalf("providers = %s", g)
	}

	// Without settings.json: T3's built-in instances whose CLI is installed.
	put(t, dir, "settings.json", "not json")
	if g := got(); g != "antigravity,claude" {
		t.Fatalf("fallback providers = %s", g)
	}

	// T3 itself unavailable: nothing to offer.
	put(t, dir, "status.err", "no service")
	if g := got(); g != "" {
		t.Fatalf("unavailable t3 offers %s", g)
	}
}

func TestLogicalProviderInvertsInstanceID(t *testing.T) {
	for _, p := range []string{"claude", "antigravity", "codex", "mine"} {
		if got := LogicalProvider(InstanceID(p)); got != p {
			t.Fatalf("%s -> %s -> %s", p, InstanceID(p), got)
		}
	}
}

func TestLaunchRegistersUnknownRepoAndRetriesOnce(t *testing.T) {
	r, dir := newRunner(t)
	put(t, dir, "thread-start.err-once", "No T3 Code project matches '/repo/.ptm-worktrees/ptm-7'")
	put(t, dir, "thread-start.json", `{"threadId":"th-1","projectId":"p-1","runId":"run-9"}`)
	put(t, dir, "thread-show.json", showRunning)

	h, err := r.Launch(context.Background(), runner.LaunchSpec{
		TaskKey: "PTM-7", RepoPath: "/repo", ParentBranch: "main", TaskBranch: "ptm-7", Prompt: "do it",
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.ExternalID != "th-1" {
		t.Fatalf("handle = %+v", h)
	}
	var argv []string
	for _, line := range strings.Split(calls(t, dir), "\n") {
		if strings.HasPrefix(line, "ARGS") {
			argv = append(argv, line)
		}
	}
	if len(argv) != 4 || !strings.Contains(argv[0], "[thread] [start]") ||
		!strings.Contains(argv[1], "[project] [add] [/repo]") || !strings.Contains(argv[2], "[thread] [start] [/repo] [-]") ||
		!strings.Contains(argv[3], "[thread] [show]") {
		t.Fatalf("calls:\n%s", strings.Join(argv, "\n"))
	}
}

func TestLaunchGivesUpAfterOneRegistration(t *testing.T) {
	r, dir := newRunner(t)
	put(t, dir, "thread-start.err", "No T3 Code project matches '/repo'")

	_, err := r.Launch(context.Background(), runner.LaunchSpec{RepoPath: "/repo", Prompt: "do it"})
	if err == nil || !strings.Contains(err.Error(), "No T3 Code project matches") {
		t.Fatalf("err = %v", err)
	}
	if n := strings.Count(calls(t, dir), "[project] [add]"); n != 1 {
		t.Fatalf("project add ran %d times:\n%s", n, calls(t, dir))
	}
	if n := strings.Count(calls(t, dir), "[thread] [start]"); n != 2 {
		t.Fatalf("thread start ran %d times", n)
	}

	r2, dir2 := newRunner(t)
	put(t, dir2, "thread-start.err", "No T3 Code project matches '/repo'")
	put(t, dir2, "project-add.err", "permission denied")
	_, err = r2.Launch(context.Background(), runner.LaunchSpec{RepoPath: "/repo", Prompt: "do it"})
	if err == nil || !strings.Contains(err.Error(), "registering /repo as a T3 project also failed") {
		t.Fatalf("err = %v", err)
	}
}

// Antigravity's quota stop: the thread error names the quota, and only the final message says
// when it resets, so the runner returns that message (PTM-425).
func TestInspectReturnsTheFinalMessageOfAQuotaStoppedThread(t *testing.T) {
	r, dir := newRunner(t)
	h := runner.Handle{Adapter: "t3", ExternalID: "th-1", SessionKey: "t3:th-1"}
	put(t, dir, "thread-show.json", `{"thread":{"status":"failed","activeRunId":null},
		"messages":[{"role":"assistant","text":"⚠ Individual quota reached. Resets in 29h16m."}],
		"error":"You have reached your Antigravity quota for this period."}`)
	st, err := r.Inspect(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != runner.StateRateLimited || !strings.Contains(st.Excerpt, "Resets in 29h16m") {
		t.Fatalf("status: %+v", st)
	}
}

// PTM-846: command workers share one Runner, so using the default cancel registry must not
// change it (the race detector caught the lazy assignment).
func TestDefaultCancelRegistryLeavesRunnerUnchanged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	r := &Runner{}
	if err := r.cancels().Mark("t3:th-9", runner.StopUser); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.cancels().Cancelled("t3:th-9"); !ok {
		t.Fatal("a mark in the default registry was lost")
	}
	if r.Cancels != nil {
		t.Fatal("cancels() wrote the shared Runner")
	}
}
