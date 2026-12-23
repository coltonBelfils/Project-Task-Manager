package remote

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// A merge of many files makes a result far over 64 KiB. It must reach the caller: the merge
// has landed, and a refused result looks like a timeout (PTM-929).
func TestLargeCommandResultReachesTheCaller(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	defer app.linkOpen(me.ID, "mac", nil, false)()
	files := make([]string, 5000)
	for i := range files {
		files[i] = fmt.Sprintf("vendor/example.com/some/long/module/path/file_%04d.go", i)
	}
	raw, _ := json.Marshal(map[string]any{"status": "merged", "files": files})

	st := store.ForUser(app.conn, me.ID)
	type answer struct {
		res model.LinkCommandResult
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := app.RunLinkCommand(t.Context(), me.ID, "mac", model.LinkCommand{Kind: model.LinkCmdGitMerge, TimeoutSec: 20})
		got <- answer{res, err}
	}()
	var cmds []model.LinkCommand
	for len(cmds) == 0 {
		var err error
		if cmds, err = st.ClaimLinkCommands(t.Context(), "mac", 0, 1); err != nil {
			t.Fatal(err)
		}
	}
	link := &linkPlayer{app: app, tok: tokA}
	if code := link.post(h, model.LinkCommandResult{CommandID: cmds[0].ID, OK: true, Result: raw}); code != 200 {
		t.Fatalf("the server answered %d", code)
	}
	a := <-got
	var m struct{ Files []string }
	if a.err != nil || !a.res.OK || json.Unmarshal(a.res.Result, &m) != nil || len(m.Files) != len(files) {
		t.Fatalf("caller got ok=%v with %d files: %v", a.res.OK, len(m.Files), a.err)
	}
	if c, err := st.GetLinkCommand(t.Context(), cmds[0].ID); err != nil || c.Status != model.CommandSucceeded {
		t.Fatalf("stored command: %s %v", c.Status, err)
	}
}

// Only what ptm-link sends may be large; there is still a limit.
func TestRequestBodyLimits(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	big := func(n int) string { return strings.Repeat("a", n) }
	api(t, h, tokA, "POST", "/v1/team/event", `{"agent":"nobody","last_message":"`+big(100<<10)+`"}`, 404, nil)
	api(t, h, tokA, "POST", "/v1/link/command-result", `{"command_id":"cmd_x","error":"`+big(model.MaxLinkResultBytes+2<<20)+`"}`, 400, nil)
	api(t, h, tokA, "POST", "/v1/users", `{"handle":"`+big(100<<10)+`"}`, 400, nil)
}
