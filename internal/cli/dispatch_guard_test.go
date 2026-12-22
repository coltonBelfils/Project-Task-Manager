package cli

import (
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

// PTM-848: the CLI had no check, so it could change a task under a live run.
func TestTaskCommandsRefuseADispatchedTask(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Runs", "--key", "RUN")
	key := decodeTask(t, env.mustJSON("-p", "RUN", "add", "Task").Data).Key
	conn, err := db.Open(env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := store.NewLocal(conn)
	run, err := st.CreateDispatchRun(t.Context(), model.NewDispatchRun{ProjectKey: "RUN", TaskKey: key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	cmds := [][]string{
		{"done", "--resolution", "x"},
		{"resolve", "--resolution", "x"},
		{"block", "--reason", "x"},
		{"unblock"},
		{"cancel"},
		{"reopen"},
		{"release"},
		{"delete"},
	}
	for _, args := range cmds {
		for _, actor := range []string{"agent", "user"} {
			cmd := append([]string{"--json", "-p", "RUN", "--actor", actor, args[0], key}, args[1:]...)
			if code, out, _, _ := env.run(cmd...); code == model.ExitOK || out.Error == nil || out.Error.Code != model.ErrCodeConflict {
				t.Fatalf("%s as %s: %d %+v", args[0], actor, code, out.Error)
			}
		}
	}
	failed := model.RunFailed
	if _, err := st.UpdateDispatchRun(t.Context(), run.ID, model.DispatchRunPatch{State: &failed}); err != nil {
		t.Fatal(err)
	}
	env.mustJSON("-p", "RUN", "done", key, "--resolution", "x")
}
