package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for _, f := range []string{"a/in.go", "b/out.go"} {
		_ = os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestVerifyWithoutServer(t *testing.T) {
	dir := gitRepo(t)
	var out, errOut bytes.Buffer
	err := runVerify([]string{"--dir", dir, "--cmd", "echo fine", "--ref", "a/", "--policy", "warn"}, &out, &errOut)
	if err != nil || !strings.Contains(out.String(), "verify: PASSED (1/1") || !strings.Contains(out.String(), "b/out.go") {
		t.Fatalf("warn: err %v\n%s%s", err, out.String(), errOut.String())
	}
	out.Reset()
	err = runVerify([]string{"--dir", dir, "--ref", "a/", "--policy", "strict", "--json"}, &out, &errOut)
	var res struct {
		Status string
		Scope  struct {
			OutOfScope []string `json:"out_of_scope"`
		}
	}
	if !errors.Is(err, errVerifyFailed) || json.Unmarshal(out.Bytes(), &res) != nil || res.Status != "failed" || len(res.Scope.OutOfScope) != 1 {
		t.Fatalf("strict: err %v\n%s", err, out.String())
	}
	if err := runVerify(nil, &out, &errOut); err == nil {
		t.Fatal("nothing to verify should be a usage error")
	}
	if err := runVerify([]string{"--cmd", "true", "--policy", "bogus"}, &out, &errOut); err == nil {
		t.Fatal("bad policy")
	}
}

func TestVerifyTaskFromServer(t *testing.T) {
	dir := gitRepo(t)
	var reported []model.VerifyReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/team/verify-spec":
			var in model.VerifyRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Task != "VF-1" {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": model.VerifySpec{Key: "VF-1",
				VerifyCmds: []string{"echo one", "exit 4", "echo never"}, FileRefs: []string{"a/", "b/"}, FileScopePolicy: model.FileScopeStrict}})
		case "/v1/team/verify-report":
			var in model.VerifyReport
			_ = json.NewDecoder(r.Body).Decode(&in)
			reported = append(reported, in)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": model.TaskTelemetrySummary{TotalVerifyAttempts: 1}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("PTM_REMOTE_TOKEN", "tok")

	var out, errOut bytes.Buffer
	err := runVerify([]string{"vf-1", "--dir", dir, "--server", srv.URL + "/mcp"}, &out, &errOut)
	text := out.String()
	if !errors.Is(err, errVerifyFailed) || !strings.Contains(text, "VF-1 verify: FAILED (1/3") || !strings.Contains(text, "skip  echo never") ||
		!strings.Contains(text, "all 2 changed files are in file_refs") {
		t.Fatalf("err %v\n%s%s", err, text, errOut.String())
	}
	if len(reported) != 1 || reported[0].Task != "VF-1" || reported[0].Passed {
		t.Fatalf("reported %+v", reported)
	}

	// Flags override the task's commands; --no-report skips telemetry.
	out.Reset()
	if err := runVerify([]string{"--dir", dir, "--server", srv.URL, "--cmd", "true", "--no-report", "VF-1"}, &out, &errOut); err != nil {
		t.Fatalf("override: %v\n%s", err, out.String())
	}
	if len(reported) != 1 {
		t.Fatalf("--no-report still reported: %+v", reported)
	}
	if err := runVerify([]string{"VF-2", "--server", srv.URL}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "read VF-2") {
		t.Fatalf("unknown task: %v", err)
	}
}
