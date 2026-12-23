package store

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

// PTM-902: work that was started and then forgotten is in no ready list, so lint and ptm_next
// name it. The clock is an argument: every case looks at the same data a number of days later.
func TestAbandonedClaims(t *testing.T) {
	s, ctx := setupProject(t)
	start := func(who, title string) model.Task {
		t.Helper()
		tk := add(t, s, ctx, CreateTaskInput{Title: title})
		c := ctx
		if who != "" {
			c = WithAgent(ctx, who)
		}
		role := model.OwnerAgent
		if who == "" && title == "The user's own" {
			role = model.OwnerUser
		}
		if _, err := s.StartTask(c, "RV", tk.Key, false, role, ""); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	live, gone := join(t, s, "").Name, join(t, s, "").Name
	unnamed := start("", "Unnamed")
	left := start(gone, "Its agent left")
	start(live, "Held")
	start("", "The user's own")
	parent := start("", "Now a parent")
	child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
	if _, err := s.StartTask(WithAgent(ctx, live), "RV", child.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, ctx, parent.Key).Status; st != model.StatusInProgress {
		t.Fatalf("the parent is %s", st)
	}
	add(t, s, ctx, CreateTaskInput{Title: "Ready"})
	if err := s.LeaveTeam(ctx, gone); err != nil {
		t.Fatal(err)
	}
	quiet := func(after time.Duration) string {
		t.Helper()
		var keys []string
		if err := s.withReadTx(ctx, func(tx *Tx) error {
			tasks, err := loadLintScopeTx(ctx, tx, "RV", false)
			if err != nil {
				return err
			}
			m, err := abandonedClaimsTx(ctx, tx, tasks, time.Now().Add(after))
			for _, tk := range tasks {
				if _, ok := m[tk.ID]; ok {
					keys = append(keys, tk.Key)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return strings.Join(keys, " ")
	}
	if got := quiet(AbandonedClaimAfter - time.Hour); got != "" {
		t.Errorf("recent claims reported: %s", got)
	}
	if got, want := quiet(AbandonedClaimAfter+time.Hour), unnamed.Key+" "+left.Key; got != want {
		t.Errorf("abandoned: %q, want %q (child %s)", got, want, child.Key)
	}

	// The two reports, on data that is old: a comment on one of them shows it is not forgotten.
	old := time.Now().Add(-AbandonedClaimAfter - time.Hour).UTC().Format(time.RFC3339Nano)
	for _, q := range []string{`UPDATE tasks SET updated_at = ?`, `UPDATE activity_log SET created_at = ?`, `UPDATE task_claims SET claimed_at = ? WHERE claimed_at != ''`} {
		if _, err := s.DB().Exec(q, old); err != nil {
			t.Fatal(err)
		}
	}
	if sum, err := s.GetProject(ctx, "RV"); err != nil || sum.AbandonedClaims != 2 {
		t.Errorf("summary counts %d, want 2 (%v)", sum.AbandonedClaims, err)
	}
	if _, err := s.AddComment(ctx, "RV", unnamed.Key, "still on it", agent, ""); err != nil {
		t.Fatal(err)
	}
	issues, err := s.Lint(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	var found []model.LintIssue
	for _, is := range issues {
		if is.Code == "ABANDONED_CLAIM" {
			found = append(found, is)
		}
	}
	if len(found) != 1 || found[0].TaskKey != left.Key || !strings.Contains(found[0].Message, gone) || !strings.Contains(found[0].Message, "3 days") || !strings.Contains(found[0].Hint, `ptm_update {task: "`+left.Key+`", action: "release"}`) {
		t.Errorf("lint: %+v", found)
	}
}
