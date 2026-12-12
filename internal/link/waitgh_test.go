package link

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"ptm/internal/model"
)

// PTM-455: wait.gh runs only the read-only gh command it builds from a validated kind and
// target, and says GH_UNAVAILABLE when gh is missing.
func TestWaitGHCommand(t *testing.T) {
	var got [][]string
	d := &Daemon{Machine: "mac", RunGH: func(_ context.Context, args ...string) ([]byte, error) {
		got = append(got, args)
		return []byte(`{"state":"MERGED"}`), nil
	}}
	ctx := context.Background()
	run := func(kind model.WaitKind, target string) model.LinkCommandResult {
		payload, _ := json.Marshal(model.WaitGHPayload{Kind: kind, Target: target})
		return d.runCommand(ctx, model.LinkCommand{ID: "c", Kind: model.LinkCmdWaitGH, Payload: payload})
	}

	res := run(model.WaitGHPR, "owner/repo#42")
	var out model.WaitGHResult
	if !res.OK || json.Unmarshal(res.Result, &out) != nil || out.Output != `{"state":"MERGED"}` {
		t.Fatalf("gh_pr: %+v", res)
	}
	if want := []string{"pr", "view", "42", "--repo", "owner/repo", "--json", "state,mergedAt"}; len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("gh args %v, want %v", got, want)
	}
	if res := run(model.WaitGHRun, "99"); !res.OK || !slices.Equal(got[1], []string{"run", "view", "99", "--json", "status,conclusion"}) {
		t.Fatalf("gh_run: %+v %v", res, got)
	}
	for _, bad := range []struct {
		kind   model.WaitKind
		target string
	}{{model.WaitGHPR, "--web"}, {model.WaitGHRun, "o/r#--help"}, {model.WaitDate, "2026-01-01"}, {"", "1"}} {
		if res := run(bad.kind, bad.target); res.OK || res.ErrorCode != model.ErrCodeValidation {
			t.Fatalf("%s %q: %+v", bad.kind, bad.target, res)
		}
	}
	if len(got) != 2 {
		t.Fatalf("invalid waits ran gh: %v", got)
	}

	d.RunGH = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("HTTP 502") }
	if res := run(model.WaitGHPR, "1"); res.OK || res.ErrorCode == model.ErrCodeGHUnavailable {
		t.Fatalf("gh failure: %+v", res)
	}

	d.RunGH = nil
	t.Setenv("PATH", t.TempDir())
	if res := run(model.WaitGHPR, "1"); res.OK || res.ErrorCode != model.ErrCodeGHUnavailable {
		t.Fatalf("without gh: %+v", res)
	}
}
