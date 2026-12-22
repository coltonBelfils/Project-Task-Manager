package cli

import (
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestAgentFlagNamesTheHolder(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Held", "--key", "HLD")
	conn, err := db.Open(env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewLocal(conn).JoinTeam(t.Context(), model.JoinRequest{Project: "HLD", Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	for _, args := range [][]string{
		{"done", "--resolution", "x"},
		{"resolve", "--resolution", "x"},
		{"block", "--reason", "x"},
		{"cancel"},
		{"split", "--into", "a", "--into", "b"},
		{"delete"},
	} {
		key := decodeTask(t, env.mustJSON("-p", "HLD", "add", "Task").Data).Key
		env.mustJSON("-p", "HLD", "start", key, "--agent", "blue")
		cmd := append([]string{"--json", "-p", "HLD", args[0], key}, args[1:]...)
		if code, out, _, _ := env.run(cmd...); code == model.ExitOK || out.Error == nil || out.Error.Code != model.ErrCodeConflict {
			t.Fatalf("%s without --agent: %d %+v", args[0], code, out.Error)
		}
		env.mustJSON(append(cmd, "--agent", "blue")...)
	}
}
