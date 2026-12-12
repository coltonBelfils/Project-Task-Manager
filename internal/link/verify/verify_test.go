package verify

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"ptm/internal/link/git"
	"ptm/internal/link/runner"
)

func TestOutOfScope(t *testing.T) {
	refs := []string{
		"internal/link/",                       // directory with slash
		"internal/remote",                      // directory without slash
		"internal/mcp/core_write.go:serveDone", // symbol suffix
		"docs/AGENT_GUIDE.md#L10",              // anchor
		"./README.md",                          // leading ./
		"web/*.js",                             // glob
		"cmd/**",                               // recursive glob
		"store.Overlaps",                       // symbol only: matches nothing
		"",
	}
	paths := []string{
		"internal/link/verify/verify.go",
		"internal/remote/team.go",
		"internal/remoteX/x.go",
		"internal/mcp/core_write.go",
		"internal/mcp/tools.go",
		"docs/AGENT_GUIDE.md",
		"README.md",
		"web/app.js",
		"web/sub/app.js",
		"cmd/ptm-link/main.go",
	}
	got := OutOfScope(paths, refs)
	want := []string{"internal/remoteX/x.go", "internal/mcp/tools.go", "web/sub/app.js"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OutOfScope = %v, want %v", got, want)
	}
	if hasPathRefs([]string{"", "  "}) {
		t.Fatal("blank refs name no path")
	}
}

func TestEffectivePolicy(t *testing.T) {
	for in, want := range map[string]string{"": PolicyWarn, "warn": PolicyWarn, "STRICT": PolicyStrict, "off": PolicyOff, "bogus": PolicyWarn} {
		if got := EffectivePolicy(in); got != want {
			t.Errorf("EffectivePolicy(%q) = %q, want %q", in, got, want)
		}
	}
}

type fakeDiffer struct {
	paths []string
	err   error
}

func (f fakeDiffer) ChangedSince(context.Context, string, string) (*git.ChangedFiles, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &git.ChangedFiles{Base: "abc", Paths: f.paths}, nil
}

// fakeExec passes commands starting with "ok", fails "fail", times out "slow".
func fakeExec(calls *[]string) Exec {
	return func(_ context.Context, dir, cmd string, _ map[string]string, timeout time.Duration) Outcome {
		*calls = append(*calls, cmd)
		switch {
		case strings.HasPrefix(cmd, "ok"):
			return Outcome{DurationMs: 5, Excerpt: "ok  \tptm/x\t0.1s\nmore"}
		case strings.HasPrefix(cmd, "slow"):
			return Outcome{ExitCode: -1, TimedOut: true, DurationMs: timeout.Milliseconds(), Excerpt: "still running"}
		case strings.HasPrefix(cmd, "broken"):
			return Outcome{ExitCode: -1, Err: "exec: not found"}
		}
		return Outcome{ExitCode: 2, DurationMs: 7, Excerpt: "--- FAIL: TestX\nx_test.go:9: boom\n"}
	}
}

func TestRunPassesAndSummarizes(t *testing.T) {
	var calls []string
	r := Run(context.Background(), Spec{TaskKey: "PTM-1", Commands: []string{"ok vet", " ", "ok test"}, FileRefs: []string{"a/"}, Policy: "strict"},
		fakeExec(&calls), fakeDiffer{paths: []string{"a/x.go"}})
	if !r.Passed || r.Status != StatusPassed || len(r.Commands) != 2 || len(calls) != 2 {
		t.Fatalf("result = %+v, calls %v", r, calls)
	}
	if r.Commands[0].Summary != "ok  \tptm/x\t0.1s" || r.Commands[0].Excerpt != "" {
		t.Fatalf("passing command should keep one summary line only: %+v", r.Commands[0])
	}
	if r.Scope.Status != StatusPassed || r.Scope.Changed != 1 {
		t.Fatalf("scope = %+v", r.Scope)
	}
	text := r.Text()
	if !strings.Contains(text, "PTM-1 verify: PASSED (2/2") || strings.Contains(text, "more") {
		t.Fatalf("text:\n%s", text)
	}
}

func TestRunStopsAtFirstFailure(t *testing.T) {
	var calls []string
	r := Run(context.Background(), Spec{Commands: []string{"ok vet", "fail test", "ok after"}}, fakeExec(&calls), nil)
	if r.Passed || r.Status != StatusFailed {
		t.Fatalf("should fail: %+v", r)
	}
	if len(calls) != 2 || r.Commands[2].Status != StatusSkipped {
		t.Fatalf("later commands should be skipped: calls %v, %+v", calls, r.Commands)
	}
	if c := r.Commands[1]; c.Status != StatusFailed || c.ExitCode != 2 || !strings.Contains(c.Excerpt, "boom") {
		t.Fatalf("failing command = %+v", c)
	}
	if r.Scope.Status != StatusSkipped {
		t.Fatalf("scope with no refs should be skipped: %+v", r.Scope)
	}
	text := r.Text()
	for _, want := range []string{"FAILED (1/3", "FAIL  fail test: failed (exit 2)", "    x_test.go:9: boom", "skip  ok after"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}

	calls = nil
	r = Run(context.Background(), Spec{Commands: []string{"fail a", "slow b", "broken c", "ok d"}, KeepGoing: true, CmdTimeout: time.Second}, fakeExec(&calls), nil)
	if len(calls) != 4 {
		t.Fatalf("keep going should run every command: %v", calls)
	}
	if r.Commands[1].Status != StatusTimedOut || r.Commands[2].Status != StatusError || r.Commands[2].Excerpt != "exec: not found" || r.Commands[3].Status != StatusPassed {
		t.Fatalf("statuses = %+v", r.Commands)
	}
}

func TestRunScopePolicies(t *testing.T) {
	differ := fakeDiffer{paths: []string{"a/x.go", "b/y.go"}}
	spec := Spec{FileRefs: []string{"a/"}}
	r := Run(context.Background(), spec, nil, differ)
	if !r.Passed || r.Scope.Status != StatusWarned || r.Scope.Policy != PolicyWarn || !reflect.DeepEqual(r.Scope.OutOfScope, []string{"b/y.go"}) {
		t.Fatalf("unset policy warns without failing: %+v", r)
	}
	if !strings.Contains(r.Text(), "scope (warn) warning: 1 of 2 changed files are outside file_refs:\n    b/y.go") {
		t.Fatalf("text:\n%s", r.Text())
	}
	spec.Policy = PolicyStrict
	if r = Run(context.Background(), spec, nil, differ); r.Passed || r.Scope.Status != StatusFailed {
		t.Fatalf("strict fails: %+v", r)
	}
	spec.Policy = PolicyOff
	if r = Run(context.Background(), spec, nil, differ); r.Status != StatusNoChecks || r.Ran() {
		t.Fatalf("policy off with no commands checks nothing: %+v", r)
	}
	if r = Run(context.Background(), Spec{FileRefs: []string{"a/"}}, nil, fakeDiffer{err: errors.New("not a git repository\nmore")}); r.Passed || r.Scope.Status != StatusError || r.Scope.Reason != "not a git repository" {
		t.Fatalf("diff error fails: %+v", r)
	}

	many := make([]string, 60)
	for i := range many {
		many[i] = "z/" + string(rune('a'+i%26)) + strings.Repeat("x", i)
	}
	r = Run(context.Background(), Spec{FileRefs: []string{"a/"}, Policy: PolicyStrict}, nil, fakeDiffer{paths: many})
	if r.Scope.OutCount != 60 || len(r.Scope.OutOfScope) != maxOutOfScope || !strings.Contains(r.Text(), "and 10 more") {
		t.Fatalf("long lists are capped: count %d listed %d", r.Scope.OutCount, len(r.Scope.OutOfScope))
	}
}

func TestRunOverallTimeout(t *testing.T) {
	var seen []time.Duration
	exec := func(ctx context.Context, _, _ string, _ map[string]string, timeout time.Duration) Outcome {
		seen = append(seen, timeout)
		<-ctx.Done()
		return Outcome{ExitCode: -1, TimedOut: true}
	}
	r := Run(context.Background(), Spec{Commands: []string{"a", "b"}, Timeout: 50 * time.Millisecond, CmdTimeout: time.Hour, KeepGoing: true}, exec, nil)
	if len(seen) != 1 || seen[0] > 50*time.Millisecond {
		t.Fatalf("each command's timeout is capped by the run's: %v", seen)
	}
	if r.Commands[1].Status != StatusTimedOut || r.Passed {
		t.Fatalf("commands after the deadline time out without running: %+v", r.Commands)
	}
}

func TestShellExecWithRealCommands(t *testing.T) {
	dir := t.TempDir()
	r := Run(context.Background(), Spec{Dir: dir, KeepGoing: true, CmdTimeout: 300 * time.Millisecond, Env: map[string]string{"PTM_V": "hi"}, Commands: []string{
		`echo noise; echo "last $PTM_V"`,
		`echo before; echo boom >&2; exit 3`,
		`sleep 5`,
	}}, ShellExec, nil)
	c := r.Commands
	if c[0].Status != StatusPassed || c[0].Summary != "last hi" {
		t.Fatalf("passing: %+v", c[0])
	}
	if c[1].Status != StatusFailed || c[1].ExitCode != 3 || !strings.Contains(c[1].Excerpt, "boom") {
		t.Fatalf("failing: %+v", c[1])
	}
	if c[2].Status != StatusTimedOut || c[2].DurationMs > 4000 {
		t.Fatalf("timeout: %+v", c[2])
	}

	// The run's deadline reads as a timeout, not a cancellation.
	r = Run(context.Background(), Spec{Dir: dir, Timeout: 200 * time.Millisecond, Commands: []string{"sleep 5"}}, ShellExec, nil)
	if r.Commands[0].Status != StatusTimedOut {
		t.Fatalf("deadline: %+v", r.Commands[0])
	}
}

// ShellExec runs model-written code: the daemon's secrets must not reach it, while a Go
// module's tests still build and pass with the real toolchain and caches.
func TestShellExecScrubsSecretsButGoTestWorks(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	t.Setenv("PTM_TOKEN", "ptm-secret-token-value")
	t.Setenv("MISTRAL_API_KEY", "mistral-secret-key-value")
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module sample\n\ngo 1.21\n",
		"sample.go":      "package sample\n\nfunc Add(a, b int) int { return a + b }\n",
		"sample_test.go": "package sample\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	unconfined(t) // this checks CleanEnv's real-cache pinning; the sandbox has its own cache
	o := ShellExec(context.Background(), dir, `env | grep -E 'ptm-secret|mistral-secret|^PTM_|_API_KEY=' && exit 1; go test ./... && go env GOCACHE`, nil, 5*time.Minute)
	if o.ExitCode != 0 {
		t.Fatalf("scrubbed go test failed: %+v", o)
	}
	if real, _ := os.UserCacheDir(); os.Getenv("GOCACHE") == "" && real != "" && !strings.Contains(o.Excerpt, real) {
		t.Errorf("GOCACHE not pinned to the real cache %s: %q", real, o.Excerpt)
	}
}

// unconfined makes ShellExec behave as on a computer without a working sandbox.
func unconfined(t *testing.T) {
	t.Helper()
	old := sandboxFor
	sandboxFor = func() *runner.Sandbox { return nil }
	t.Cleanup(func() { sandboxFor = old })
}

// sandboxed makes ShellExec use this machine's sandbox with a Go build cache in a temporary
// directory, and returns that cache. It skips the test without a working bubblewrap.
func sandboxed(t *testing.T) string {
	t.Helper()
	sb := runner.DetectSandbox()
	if sb == nil {
		t.Skip("no working bubblewrap sandbox on this machine")
	}
	c := *sb
	c.GoCache = filepath.Join(t.TempDir(), "go-build")
	old := sandboxFor
	sandboxFor = func() *runner.Sandbox { return &c }
	t.Cleanup(func() { sandboxFor = old })
	return c.GoCache
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Verify commands run code a model wrote: with bubblewrap they cannot read files outside the
// checkout, reach the network or write the user's Go build cache, while go test still passes.
func TestShellExecRunsInSandbox(t *testing.T) {
	cache := sandboxed(t)
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("s3cret-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(cmd string) Outcome {
		t.Helper()
		return ShellExec(context.Background(), dir, cmd, nil, 5*time.Minute)
	}

	if o := run("cat " + outside); o.ExitCode == 0 || strings.Contains(o.Excerpt, "s3cret") || o.Confinement != ConfinementSandbox {
		t.Errorf("read outside the checkout: %+v", o)
	}
	if o := run("touch " + filepath.Join(filepath.Dir(outside), "planted")); o.ExitCode == 0 {
		t.Errorf("write outside the checkout: %+v", o)
	}
	if runtime.GOOS == "linux" {
		// Only the loopback interface exists: no route anywhere.
		if o := run(`awk -F: 'NR>2 {gsub(/ /, "", $1); if ($1 != "lo") {print "iface " $1; bad=1}} END {exit bad}' /proc/net/dev`); o.ExitCode != 0 {
			t.Errorf("network interface visible: %+v", o)
		}
	}
	if _, err := exec.LookPath("curl"); err == nil {
		if o := run("curl -sS -m 5 http://1.1.1.1/ >/dev/null"); o.ExitCode == 0 {
			t.Errorf("network reachable: %+v", o)
		}
	}

	writeFiles(t, dir, map[string]string{
		"go.mod":         "module sample\n\ngo 1.21\n",
		"sample.go":      "package sample\n\nfunc Add(a, b int) int { return a + b }\n",
		"sample_test.go": "package sample\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	})
	o := run("go test ./... && go env GOCACHE")
	if o.ExitCode != 0 || o.Confinement != ConfinementSandbox {
		t.Fatalf("sandboxed go test failed: %+v", o)
	}
	if o.Excerpt != cache {
		t.Errorf("GOCACHE = %q, want the sandbox's own %q", o.Excerpt, cache)
	}
	// A relative checkout path (as a verify.run payload may carry) works too.
	t.Chdir(filepath.Dir(dir))
	if o := ShellExec(context.Background(), filepath.Base(dir), "test -f go.mod && touch made", nil, time.Minute); o.ExitCode != 0 {
		t.Errorf("relative dir: %+v", o)
	}
	if _, err := os.Stat(filepath.Join(dir, "made")); err != nil {
		t.Errorf("relative dir write: %v", err)
	}

	// A command that needs the network fails at once and says why, and the report explains.
	need := t.TempDir()
	writeFiles(t, need, map[string]string{
		"go.mod":  "module needy\n\ngo 1.21\n\nrequire example.invalid/nope v1.0.0\n",
		"main.go": "package needy\n\nimport _ \"example.invalid/nope\"\n",
	})
	r := Run(context.Background(), Spec{Dir: need, Commands: []string{"go mod download"}}, ShellExec, nil)
	if r.Passed || r.Commands[0].Confinement != ConfinementSandbox || !strings.Contains(r.Commands[0].Excerpt, "GOPROXY=off") {
		t.Fatalf("network-needing download: %+v", r.Commands)
	}
	if text := r.Text(); !strings.Contains(text, "note: verify commands run sandboxed: no network") || strings.Contains(text, "unconfined") {
		t.Errorf("text:\n%s", text)
	}
}

// Without a sandbox, verify commands still run, and the report flags it.
func TestShellExecFlagsUnconfinedRun(t *testing.T) {
	unconfined(t)
	r := Run(context.Background(), Spec{Dir: t.TempDir(), Commands: []string{"echo fine"}}, ShellExec, nil)
	if !r.Passed || r.Commands[0].Confinement != ConfinementNone {
		t.Fatalf("unconfined run: %+v", r)
	}
	if text := r.Text(); !strings.Contains(text, "warning: no working sandbox on this computer: verify commands ran unconfined") {
		t.Errorf("text:\n%s", text)
	}
	// Results from an Exec that says nothing about confinement get neither line.
	r = Run(context.Background(), Spec{Commands: []string{"fail x"}}, fakeExec(new([]string)), nil)
	if text := r.Text(); strings.Contains(text, "sandbox") {
		t.Errorf("fake exec text:\n%s", text)
	}
}
