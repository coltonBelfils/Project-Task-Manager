package remote

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// What a task says about a command whose caller had stopped waiting (PTM-918).
func TestLateResultText(t *testing.T) {
	merge := func(status, more string) string {
		return `{"status":"` + status + `","branch":"tm-1","parent_branch":"main","short_sha":"abc1234"` + more + `}`
	}
	for _, c := range []struct {
		kind, result, failure string
		want                  []string
	}{
		{model.LinkCmdGitMerge, merge("merged", `,"pushed":true`), "", []string{"tm-1 is merged", "main at abc1234", "(pushed)"}},
		{model.LinkCmdGitLand, merge("merged", `,"cleanup_warning":"left over"`), "", []string{"not pushed", "left over"}},
		{model.LinkCmdGitMerge, merge("pr_opened", `,"pr_url":"https://x/1"`), "", []string{"https://x/1", "git_merge again"}},
		{model.LinkCmdGitResume, merge("conflict", ""), "", []string{"conflict", "git_resume"}},
		{model.LinkCmdGitMerge, merge("verify_failed", `,"verify":{"summary":"go test failed"}`), "", []string{"not merged", "go test failed"}},
		{model.LinkCmdGitMerge, merge("queued", ""), "", []string{"not merged", "turn"}},
		{model.LinkCmdGitLand, merge("nothing_to_land", ""), "", []string{"nothing_to_land"}},
		{model.LinkCmdGitCommit, `{"short_sha":"abc1234","branch":"tm-1"}`, "", []string{"committed abc1234 on tm-1"}},
		{model.LinkCmdGitBranch, `{"worktree_path":"/w/tm-1","branch":"tm-1"}`, "", []string{"/w/tm-1", "tm-1"}},
		{model.LinkCmdGitMerge, "", "push refused", []string{"failed: push refused"}},
	} {
		got := lateResultText(model.LinkCommand{Kind: c.kind, Machine: "pi"},
			model.LinkCommandResult{OK: c.failure == "", Error: c.failure, Result: json.RawMessage(c.result)})
		for _, w := range append(c.want, c.kind+" on pi") {
			if !strings.Contains(got, w) {
				t.Errorf("%s %s: %q lacks %q", c.kind, c.result, got, w)
			}
		}
	}
}

// A ptm-link that connects again is told what to stop, once; a merge whose caller only went
// away is not among it.
func TestStreamNamesStoppedCommands(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	ctx := context.Background()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	add := func(id, machine, kind, status string) {
		t.Helper()
		if _, err := st.EnqueueLinkCommand(ctx, model.LinkCommand{ID: id, Machine: machine, Kind: kind}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClaimLinkCommands(ctx, machine, time.Hour, 10); err != nil {
			t.Fatal(err)
		}
		if status != "" {
			if _, err := st.CompleteLinkCommand(ctx, id, status, nil, "", 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("late-merge", "pi", model.LinkCmdGitMerge, model.CommandTimedOut)
	add("left-merge", "pi", model.LinkCmdGitMerge, model.CommandCancelled)
	add("left-check", "pi", model.LinkCmdVerifyRun, model.CommandCancelled)
	add("done", "pi", model.LinkCmdVerifyRun, model.CommandSucceeded)
	add("running", "pi", model.LinkCmdVerifyRun, "")
	add("elsewhere", "mac", model.LinkCmdVerifyRun, model.CommandTimedOut)
	if _, err := st.EnqueueLinkCommand(ctx, model.LinkCommand{ID: "never-sent", Machine: "mac", Kind: model.LinkCmdVerifyRun}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteLinkCommand(ctx, "never-sent", model.CommandTimedOut, nil, "", 0); err != nil {
		t.Fatal(err)
	}

	stream := func() *teamStream {
		return &teamStream{app: app, user: me.ID, machine: "pi", sent: map[int64]int64{}, stops: -1, stopped: map[string]bool{}, head: -1, pingAt: time.Now()}
	}
	stops := func(s *teamStream) []string {
		t.Helper()
		lines, err := s.collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, l := range lines {
			if l.Type == "command_stop" {
				ids = append(ids, l.Command.ID)
			}
		}
		return ids
	}
	s := stream()
	if got := stops(s); !slices.Equal(got, []string{"late-merge", "left-check"}) {
		t.Fatalf("on connect: %v", got)
	}
	add("another", "pi", model.LinkCmdScriptRun, model.CommandTimedOut)
	app.stopLinkCommands(me.ID, "pi")
	if got := stops(s); !slices.Equal(got, []string{"another"}) {
		t.Fatalf("after another: %v", got)
	}
	if got := stops(stream()); len(got) != 3 {
		t.Fatalf("a new connection: %v", got)
	}
	if got, err := st.StoppedLinkCommands(ctx, "mac", time.Now().Add(-time.Hour)); err != nil || !slices.Equal(got, []string{"elsewhere"}) {
		t.Fatalf("mac: %v %v", got, err)
	}
	if got, err := st.StoppedLinkCommands(ctx, "pi", time.Now().Add(time.Second)); err != nil || len(got) != 0 {
		t.Fatalf("outside the window: %v %v", got, err)
	}
}

// Every connected ptm-link has a step a few times a second. With nothing new it must leave the
// database's write lock alone, and a command that is queued goes out with the next step.
func TestAnIdleStreamStepWritesNothing(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	ctx := t.Context()
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	s := &teamStream{app: app, user: me.ID, machine: "pi", sent: map[int64]int64{}, stops: -1, stopped: map[string]bool{}, head: -1, pingAt: time.Now()}
	if _, err := s.collect(ctx); err != nil {
		t.Fatal(err)
	}
	v := st.WriteVersion()
	for range 3 {
		if _, err := s.collect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := st.WriteVersion(); got != v {
		t.Fatalf("3 idle steps opened %d write transactions", got-v)
	}
	c, err := st.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "pi", Kind: model.LinkCmdRunnerProbe})
	if err != nil {
		t.Fatal(err)
	}
	lines, err := s.collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(lines, func(l model.StreamLine) bool { return l.Type == "command" && l.Command.ID == c.ID }) {
		t.Fatalf("the queued command did not go out: %+v", lines)
	}
}
