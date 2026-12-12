package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunScriptExitCodes(t *testing.T) {
	dir := t.TempDir()
	ok := RunScript(context.Background(), ScriptSpec{Dir: dir, Argv: []string{"sh", "-c", "echo building; echo all good"}})
	if !ok.OK() || ok.ExitCode != 0 {
		t.Fatalf("want ok, got %+v", ok)
	}
	if ok.Excerpt != "ok: all good" {
		t.Fatalf("success excerpt = %q", ok.Excerpt)
	}

	bad := RunScript(context.Background(), ScriptSpec{Dir: dir, Shell: "echo boom >&2; exit 3"})
	if bad.OK() || bad.ExitCode != 3 || bad.TimedOut || bad.Err != "" {
		t.Fatalf("want exit 3, got %+v", bad)
	}
	if !strings.Contains(bad.Excerpt, "boom") {
		t.Fatalf("failure excerpt misses stderr: %q", bad.Excerpt)
	}

	missing := RunScript(context.Background(), ScriptSpec{Dir: dir, Argv: []string{filepath.Join(dir, "nope")}})
	if missing.OK() || missing.ExitCode != -1 || missing.Err == "" {
		t.Fatalf("want start error, got %+v", missing)
	}

	empty := RunScript(context.Background(), ScriptSpec{Dir: dir})
	if empty.OK() || empty.Err == "" {
		t.Fatalf("want no-command error, got %+v", empty)
	}
}

func TestRunScriptArgvIsNotShellInterpreted(t *testing.T) {
	res := RunScript(context.Background(), ScriptSpec{Dir: t.TempDir(), Argv: []string{"echo", "$HOME;", "`id`"}})
	if !res.OK() || strings.TrimSpace(res.Output) != "$HOME; `id`" {
		t.Fatalf("argv was interpreted: %+v", res)
	}
}

func TestRunScriptEnvAndDir(t *testing.T) {
	dir := t.TempDir()
	res := RunScript(context.Background(), ScriptSpec{Dir: dir, Shell: `printf '%s %s' "$PTM_DISPATCH_RUN_ID" "$(pwd -P)"`, Env: map[string]string{"PTM_DISPATCH_RUN_ID": "42"}})
	real, _ := filepath.EvalSymlinks(dir)
	if res.Output != "42 "+real {
		t.Fatalf("output = %q", res.Output)
	}
}

// pidAlive reports whether pid still exists (and is not a zombie we can ignore).
func pidAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true // no /proc (darwin): trust kill(0)
	}
	f := strings.Fields(string(b))
	return len(f) < 3 || f[2] != "Z"
}

func TestRunScriptTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The grandchild ignores SIGTERM, so only the group SIGKILL after KillGrace stops it.
	script := `sh -c 'trap "" TERM; echo $$ > ` + pidFile + `; while :; do sleep 0.05; done' & wait`
	start := time.Now()
	res := RunScript(context.Background(), ScriptSpec{Dir: dir, Shell: script, Timeout: 300 * time.Millisecond})
	if !res.TimedOut || res.OK() {
		t.Fatalf("want timeout, got %+v", res)
	}
	if el := time.Since(start); el > KillGrace+4*time.Second {
		t.Fatalf("timeout took %s", el)
	}
	if !strings.Contains(res.Excerpt, "timed out") {
		t.Fatalf("excerpt = %q", res.Excerpt)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived the group kill", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunScriptKillsStrayBackgroundChildren(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "bg.pid")
	res := RunScript(context.Background(), ScriptSpec{Dir: dir, Shell: `sleep 30 >/dev/null 2>&1 & echo $! > ` + pidFile + `; echo done`})
	if !res.OK() {
		t.Fatalf("want ok, got %+v", res)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("background child %d outlived the run", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunScriptContextCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res := RunScript(ctx, ScriptSpec{Dir: t.TempDir(), Shell: "sleep 30"})
	if !res.Cancelled || res.OK() || res.TimedOut {
		t.Fatalf("want cancelled, got %+v", res)
	}
}

func TestRunScriptRedactsSecrets(t *testing.T) {
	secrets := []string{
		"ptm_0123456789abcdef0123",
		"sk-" + "ant-api03-ABCDEFGHIJKLMNOP",
		"AIzaSyA1234567890abcdefghij",
		"ghp_abcdefghijklmnopqrstuvwxyz0123",
	}
	shell := "echo 'Authorization: Bearer abc.def.ghi-jkl'; echo GITHUB_TOKEN=supersecretvalue; "
	for _, s := range secrets {
		shell += "echo key " + s + "; "
	}
	shell += "exit 1"
	res := RunScript(context.Background(), ScriptSpec{Dir: t.TempDir(), Shell: shell})
	for _, s := range append(secrets, "abc.def.ghi-jkl", "supersecretvalue") {
		if strings.Contains(res.Excerpt, s) || strings.Contains(res.Output, s) {
			t.Fatalf("secret %q leaked: %q", s, res.Excerpt)
		}
	}
	if !strings.Contains(res.Excerpt, "GITHUB_TOKEN=[redacted]") || !strings.Contains(res.Excerpt, "[redacted]") {
		t.Fatalf("excerpt = %q", res.Excerpt)
	}
}

func TestRunScriptBoundedOutput(t *testing.T) {
	res := RunScript(context.Background(), ScriptSpec{
		Dir:          t.TempDir(),
		Shell:        `i=0; while [ $i -lt 5000 ]; do echo "line $i of noisy output"; i=$((i+1)); done; echo FINAL; exit 2`,
		TailBytes:    8 << 10,
		ExcerptBytes: 512,
	})
	if len(res.Output) > 8<<10 {
		t.Fatalf("output %d bytes > tail bound", len(res.Output))
	}
	if len(res.Excerpt) > 512+len("\n[ptm: ]") {
		t.Fatalf("excerpt %d bytes > bound", len(res.Excerpt))
	}
	if !strings.HasPrefix(res.Excerpt, "…[truncated]\n") || !strings.HasSuffix(res.Excerpt, "FINAL") {
		t.Fatalf("excerpt shape wrong: %q", res.Excerpt)
	}
	if strings.HasPrefix(strings.TrimPrefix(res.Excerpt, "…[truncated]\n"), "ine ") {
		t.Fatalf("excerpt starts mid-line: %q", res.Excerpt[:40])
	}
}

func TestTailExcerpt(t *testing.T) {
	if got := TailExcerpt("short\n", 100); got != "short" {
		t.Fatalf("got %q", got)
	}
	s := strings.Repeat("é", 100) // 200 bytes
	got := TailExcerpt(s, 21)
	if len(got) > 21 || !strings.HasSuffix(got, "é") {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
	for _, r := range strings.TrimPrefix(got, "…[truncated]\n") {
		if r == '�' {
			t.Fatalf("split rune in %q", got)
		}
	}
	if got := TailExcerpt("abcdefgh", 4); got != "efgh" {
		t.Fatalf("tiny max: %q", got)
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 10}
	b.Write([]byte("abc\n"))
	b.Write([]byte("defgh\n"))
	b.Write([]byte("ij\n"))
	if got := b.String(); got != "ij\n" && got != "defgh\nij\n" {
		t.Fatalf("got %q", got)
	}
	if len(b.buf) > 10 {
		t.Fatalf("buffer grew to %d", len(b.buf))
	}
}

func TestScriptRunnerLifecycle(t *testing.T) {
	r := NewScriptRunner()
	ctx := context.Background()
	caps := r.Capabilities(ctx)
	if caps.Adapter != AdapterScript || !caps.Available || !caps.SupportsCancel || caps.CancelMode != CancelHardKill {
		t.Fatalf("caps = %+v", caps)
	}
	dir := t.TempDir()

	h, err := r.Launch(ctx, LaunchSpec{RunID: 7, RepoPath: dir, Command: []string{"sh", "-c", "echo hi; exit 4"}})
	if err != nil {
		t.Fatal(err)
	}
	if h.Adapter != AdapterScript || !strings.HasPrefix(h.ExternalID, "script-7-") || h.CancelMode != CancelHardKill {
		t.Fatalf("handle = %+v", h)
	}
	st, err := r.Wait(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateFailed || st.ExitCode == nil || *st.ExitCode != 4 || !st.Terminal() || !strings.Contains(st.Excerpt, "hi") {
		t.Fatalf("status = %+v", st)
	}
	if err := r.Deliver(ctx, h, "fix it"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("deliver err = %v", err)
	}

	h2, err := r.Launch(ctx, LaunchSpec{WorktreePath: dir, Command: []string{"make -v >/dev/null 2>&1 || true; echo passed"}, Options: map[string]string{"shell": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Wait(ctx, h2); st.State != StateSucceeded || st.Excerpt != "ok: passed" {
		t.Fatalf("status = %+v", st)
	}

	h3, err := r.Launch(ctx, LaunchSpec{RepoPath: dir, Command: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Inspect(ctx, h3); st.State != StateRunning {
		t.Fatalf("status = %+v", st)
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := r.Cancel(cctx, h3, ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Inspect(ctx, h3); st.State != StateCancelled {
		t.Fatalf("status = %+v", st)
	}

	h4, err := r.Launch(ctx, LaunchSpec{RepoPath: dir, Command: []string{"sleep", "30"}, TimeoutSec: 1})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Wait(ctx, h4); st.State != StateTimedOut {
		t.Fatalf("status = %+v", st)
	}

	if st, _ := r.Inspect(ctx, Handle{Adapter: AdapterScript, ExternalID: "script-gone"}); st.State != StateMissing {
		t.Fatalf("unknown handle state = %+v", st)
	}
	if err := r.Cancel(ctx, Handle{ExternalID: "script-gone"}, ""); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("cancel unknown = %v", err)
	}
}

func TestScriptRunnerLaunchValidation(t *testing.T) {
	r := NewScriptRunner()
	ctx := context.Background()
	dir := t.TempDir()
	cases := []LaunchSpec{
		{RepoPath: dir},
		{Command: []string{"true"}},
		{RepoPath: filepath.Join(dir, "missing"), Command: []string{"true"}},
		{RepoPath: dir, Command: []string{"a", "b"}, Options: map[string]string{"shell": "true"}},
	}
	for i, spec := range cases {
		if _, err := r.Launch(ctx, spec); err == nil {
			t.Fatalf("case %d: want error", i)
		}
	}
}

func TestScriptRunnerPrunesOldRuns(t *testing.T) {
	r := NewScriptRunner()
	now := time.Now()
	r.now = func() time.Time { return now }
	h, err := r.Launch(context.Background(), LaunchSpec{RepoPath: t.TempDir(), Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	r.Wait(context.Background(), h)
	now = now.Add(2 * finishedRetention)
	if _, err := r.Launch(context.Background(), LaunchSpec{RepoPath: t.TempDir(), Command: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Inspect(context.Background(), h); st.State != StateMissing {
		t.Fatalf("old run not pruned: %+v", st)
	}
}
