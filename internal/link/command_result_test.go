package link

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	linkgit "ptm/internal/link/git"
	"ptm/internal/model"
)

// resultServer answers each posted command result with the next of answers (an error code, or
// "" to accept it; accepted once they run out) and keeps what was posted.
func resultServer(t *testing.T, answers ...string) (*Daemon, func() ([]model.LinkCommandResult, string)) {
	t.Helper()
	var mu sync.Mutex
	var posted []model.LinkCommandResult
	var log strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in model.LinkCommandResult
		_ = json.NewDecoder(r.Body).Decode(&in)
		posted = append(posted, in)
		if n := len(posted); n <= len(answers) && answers[n-1] != "" {
			e := model.NewAppError(answers[n-1], "refused it", "")
			w.WriteHeader(model.HTTPStatusFor(e))
			_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
			return
		}
		_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
	}))
	t.Cleanup(srv.Close)
	d := &Daemon{Client: Client{Server: srv.URL}, Machine: "mac", Logf: func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&log, f+"\n", a...)
	}}
	return d, func() ([]model.LinkCommandResult, string) {
		mu.Lock()
		defer mu.Unlock()
		return posted, log.String()
	}
}

// A result the server refuses is logged and still ends its command (PTM-929).
func TestRejectedResultEndsTheCommand(t *testing.T) {
	d, got := resultServer(t, model.ErrCodeValidation)
	d.postCommandResult(context.Background(), model.LinkCommandResult{CommandID: "cmd_1", OK: true, Status: model.CommandSucceeded,
		Result: json.RawMessage(`{"status":"merged"}`), DurationMs: 7})
	posted, log := got()
	if len(posted) != 2 {
		t.Fatalf("posted %d results", len(posted))
	}
	p := posted[1]
	if p.CommandID != "cmd_1" || p.OK || p.Status != model.CommandFailed || p.ErrorCode != model.ErrCodeResultRejected || len(p.Result) != 0 ||
		!strings.Contains(p.Error, "succeeded") || !strings.Contains(p.Error, "refused it") {
		t.Fatalf("second post: %+v", p)
	}
	if !strings.Contains(log, "cmd_1") || !strings.Contains(log, "refused it") {
		t.Fatalf("log: %q", log)
	}
}

func TestResultPostRetries(t *testing.T) {
	for name, c := range map[string]struct {
		answers []string
		posts   int
	}{
		"server closing":     {[]string{model.ErrCodeGeneral}, 2},
		"unknown command":    {[]string{model.ErrCodeNotFound}, 1},
		"refused both times": {[]string{model.ErrCodeValidation, model.ErrCodeValidation}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, got := resultServer(t, c.answers...)
			d.postCommandResult(context.Background(), model.LinkCommandResult{CommandID: "cmd_1", OK: true, Status: model.CommandSucceeded})
			posted, log := got()
			if len(posted) != c.posts {
				t.Fatalf("posted %d times, want %d", len(posted), c.posts)
			}
			if c.posts == 1 && !strings.Contains(log, "cmd_1") {
				t.Fatalf("log: %q", log)
			}
		})
	}
}

func TestResultsNameAFewFiles(t *testing.T) {
	many := make([]string, 5000)
	for i := range many {
		many[i] = fmt.Sprintf("f%d", i)
	}
	full := &linkgit.MergeResult{Status: linkgit.MergeStatusMerged, Files: many}
	m := trimMerge(full)
	if len(m.Files) != maxResultFiles || m.FilesTotal != 5000 || len(full.Files) != 5000 {
		t.Fatalf("merge: %d of %d (original %d)", len(m.Files), m.FilesTotal, len(full.Files))
	}
	c := trimCommit(&linkgit.CommitResult{Files: many, Remaining: many[:3]})
	if len(c.Files) != maxResultFiles || c.FilesTotal != 5000 || len(c.Remaining) != 3 || c.RemainingTotal != 0 {
		t.Fatalf("commit: %d of %d, %d of %d", len(c.Files), c.FilesTotal, len(c.Remaining), c.RemainingTotal)
	}
	if trimMerge(nil) != nil || trimCommit(nil) != nil {
		t.Fatal("no result must stay no result")
	}
}

// A commit or merge whose hook reaches the limit for hooks (4 minutes) gets to say so, since the
// limit for the whole command is above it.
func TestGitCommandsOutlastTheHookLimit(t *testing.T) {
	for _, kind := range []string{model.LinkCmdGitBranch, model.LinkCmdGitCommit, model.LinkCmdGitMerge, model.LinkCmdGitResume} {
		if got := commandTimeout(model.LinkCommand{Kind: kind}); got < 5*time.Minute {
			t.Errorf("%s may take only %s", kind, got)
		}
	}
}
