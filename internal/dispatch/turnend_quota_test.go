package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// Antigravity sends no StopFailure hook: a turn that ended on its quota looks like any finished
// turn, so the thread is read before anything is verified (PTM-425).
func TestTurnEndOnAQuotaStoppedThreadFailsOver(t *testing.T) {
	e := newEnv(t)
	e.o.SettleDelay = time.Millisecond
	tk := e.task("Quota", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key,
		Target: dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	until := e.now.Add(29*time.Hour + 16*time.Minute).Truncate(time.Second).Format(time.RFC3339)
	e.link.inspect[r.ThreadID] = "rate_limited"
	e.link.inspectErr[r.ThreadID] = "You have reached your Antigravity quota for this period."
	e.link.inspectResume[r.ThreadID] = until

	got, err := e.o.TurnEnded(e.ctx, r.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	old, _ := e.st.GetDispatchRun(e.ctx, r.ID)
	if old.ErrorCode != "RATE_LIMITED" || got.ID == r.ID {
		t.Fatalf("old run %+v, next %+v", old, got)
	}
	if next := e.latest(tk.Key); next.Move != model.MoveFailover || model.QuotaPool(next.Provider, next.Model) == model.QuotaPool(r.Provider, r.Model) {
		t.Fatalf("failover: %+v", next)
	}
	if k := strings.Join(e.link.kinds(), ","); strings.Contains(k, model.LinkCmdVerifyRun) || len(e.link.delivered) != 0 {
		t.Fatalf("a quota-stopped turn was verified: %s %q", k, e.link.delivered)
	}
	health, err := e.st.ListProviderHealth(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(health) != 1 || health[0].Provider != "antigravity:gemini" || health[0].CooldownUntil != until {
		t.Fatalf("cooldown: %+v, want until %s", health, until)
	}
}

// T3 marks the run failed a moment after the Stop hook fires, so a thread still running is
// read again.
func TestTurnEndWaitsForTheThreadToSettle(t *testing.T) {
	e := newEnv(t)
	e.o.SettleDelay = time.Millisecond
	tk := e.task("Late status", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key,
		Target: dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	e.link.inspectSeq = []string{"running", "rate_limited"}
	if _, err := e.o.TurnEnded(e.ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if old, _ := e.st.GetDispatchRun(e.ctx, r.ID); old.ErrorCode != "RATE_LIMITED" {
		t.Fatalf("run: %+v", old)
	}
}

func TestTurnEndOfAFinishedThreadIsVerified(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Fine", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key,
		Target: dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	e.link.inspect[r.ThreadID] = "idle"
	got, err := e.o.TurnEnded(e.ctx, r.ID, "did it")
	if err != nil || got.State != model.RunSucceeded {
		t.Fatalf("run: %+v %v", got, err)
	}
}
