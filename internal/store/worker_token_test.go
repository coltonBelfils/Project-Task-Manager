package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

// workerFixture is an Accounts plus the local user's project WK with leaf task WK-1, parent
// WK-2 (with child WK-3) and the Store acting as the local user.
func workerFixture(t *testing.T) (*Accounts, model.User, *Store) {
	t.Helper()
	acc, local := newAccounts(t)
	s := NewLocal(acc.db)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WK", Name: "Worker"}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []CreateTaskInput{
		{ProjectKey: "WK", Title: "leaf"},
		{ProjectKey: "WK", Title: "parent"},
		{ProjectKey: "WK", Title: "child", ParentRef: "WK-2"},
	} {
		if _, err := s.CreateTask(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	return acc, local, s
}

func TestWorkerTokenScope(t *testing.T) {
	ctx := context.Background()
	acc, local, _ := workerFixture(t)
	tok, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "wk-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Token, WorkerTokenPrefix) || len(tok.Token) != len(WorkerTokenPrefix)+64 {
		t.Fatalf("token = %q", tok.Token)
	}
	if tok.ExpiresAt == "" || tok.WorkerTask != "WK-1" || tok.WorkerAgent != "worker-wk-1" {
		t.Fatalf("token = %+v", tok.APIToken)
	}
	user, scope, err := acc.AuthenticateScoped(ctx, tok.Token)
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != local.ID || scope == nil || scope.TaskKey != "WK-1" || scope.Agent != "worker-wk-1" || scope.RunID != 0 || scope.TaskID == 0 {
		t.Fatalf("user %+v scope %+v", user, scope)
	}
	if _, err := acc.Authenticate(ctx, tok.Token); !isAppCode(err, model.ErrCodeUnauthorized) {
		t.Fatalf("Authenticate(worker token) err = %v, want UNAUTHORIZED", err)
	}

	user2, err := acc.CreateToken(ctx, local, "me", CreateTokenInput{Name: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if _, scope, err := acc.AuthenticateScoped(ctx, user2.Token); err != nil || scope != nil {
		t.Fatalf("user token: scope %+v err %v", scope, err)
	}

	named, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", Agent: "Fern", Name: "hand", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if named.WorkerAgent != "fern" || named.Name != "hand" {
		t.Fatalf("named = %+v", named.APIToken)
	}
}

func TestWorkerTokenRefusals(t *testing.T) {
	ctx := context.Background()
	acc, local, s := workerFixture(t)
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", TTL: 8 * 24 * time.Hour}); !isAppCode(err, model.ErrCodeValidation) {
		t.Fatalf("long TTL err = %v", err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", TTL: -time.Hour}); !isAppCode(err, model.ErrCodeValidation) {
		t.Fatalf("negative TTL err = %v", err)
	}
	// The team refuses the same names: "user" as an agent would read as the person.
	for _, name := range []string{"bad name!", "user", "Everyone", strings.Repeat("a", 25)} {
		if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", Agent: name}); !isAppCode(err, model.ErrCodeValidation) {
			t.Errorf("agent %q: err = %v", name, err)
		}
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-2"}); !isAppCode(err, model.ErrCodeValidation) {
		t.Fatalf("parent task err = %v", err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-99"}); !isAppCode(err, model.ErrCodeNotFound) {
		t.Fatalf("missing task err = %v", err)
	}
	if _, err := s.CompleteTask(ctx, "WK", "WK-3", "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-3"}); !isAppCode(err, model.ErrCodeValidation) {
		t.Fatalf("done task err = %v", err)
	}

	bob, err := acc.CreateUser(ctx, local, CreateUserInput{Handle: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateWorkerToken(ctx, bob, WorkerTokenInput{TaskKey: "WK-1"}); !isAppCode(err, model.ErrCodeNotFound) {
		t.Fatalf("another user's task err = %v", err)
	}
}

func TestWorkerTokenDies(t *testing.T) {
	ctx := context.Background()
	acc, local, s := workerFixture(t)
	mint := func(in WorkerTokenInput) string {
		t.Helper()
		tok, err := acc.CreateWorkerToken(ctx, local, in)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := acc.AuthenticateScoped(ctx, tok.Token); err != nil {
			t.Fatalf("fresh token: %v", err)
		}
		return tok.Token
	}
	dead := func(what, token string) {
		t.Helper()
		if _, _, err := acc.AuthenticateScoped(ctx, token); !isAppCode(err, model.ErrCodeUnauthorized) {
			t.Fatalf("%s: err = %v, want UNAUTHORIZED", what, err)
		}
	}

	revoked, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.RevokeToken(ctx, local, "me", revoked.Prefix); err != nil {
		t.Fatal(err)
	}
	dead("revoked", revoked.Token)

	expiring := mint(WorkerTokenInput{TaskKey: "WK-1", TTL: time.Hour})
	acc.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	dead("expired", expiring)
	acc.now = time.Now

	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "WK", TaskKey: "WK-1", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	runBound := mint(WorkerTokenInput{TaskKey: "WK-1", RunID: run.ID})
	if _, scope, _ := acc.AuthenticateScoped(ctx, runBound); scope == nil || scope.RunID != run.ID {
		t.Fatalf("scope = %+v", scope)
	}
	if _, err := acc.db.ExecContext(ctx, `UPDATE dispatch_runs SET state = 'succeeded' WHERE id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	dead("run ended", runBound)
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", RunID: run.ID}); !isAppCode(err, model.ErrCodeValidation) {
		t.Fatalf("mint for ended run err = %v", err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1", RunID: run.ID + 100}); !isAppCode(err, model.ErrCodeNotFound) {
		t.Fatalf("mint for missing run err = %v", err)
	}

	closing := mint(WorkerTokenInput{TaskKey: "WK-1"})
	if _, err := s.CompleteTask(ctx, "WK", "WK-1", "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	dead("task done", closing)

	deleting := mint(WorkerTokenInput{TaskKey: "WK-3"})
	if _, err := s.DeleteTask(ctx, "WK", "WK-3", false, true, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	dead("task deleted", deleting)
	var n int
	if err := acc.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE token_hash = ?`, HashToken(deleting)).Scan(&n); err != nil || n != 0 {
		t.Fatalf("token rows after delete = %d (%v)", n, err)
	}
}

func TestWorkerTokenListed(t *testing.T) {
	ctx := context.Background()
	acc, local, _ := workerFixture(t)
	if _, err := acc.CreateToken(ctx, local, "me", CreateTokenInput{Name: "cli"}); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-1"}); err != nil {
		t.Fatal(err)
	}
	list, err := acc.ListTokens(ctx, local, "me")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("tokens = %+v", list)
	}
	if list[0].WorkerTask != "WK-1" || list[0].WorkerAgent != "worker-wk-1" || !strings.HasPrefix(list[0].Prefix, WorkerTokenPrefix) {
		t.Fatalf("worker token listed as %+v", list[0])
	}
	if list[1].WorkerTask != "" || list[1].WorkerAgent != "" {
		t.Fatalf("user token listed as %+v", list[1])
	}
}

// PTM-850: a task whose subtasks were all cancelled is a leaf again.
func TestWorkerTokenForATaskWithCancelledSubtasks(t *testing.T) {
	ctx := context.Background()
	acc, local, s := workerFixture(t)
	if _, _, err := s.CancelTask(ctx, "WK", "WK-3", "no", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateWorkerToken(ctx, local, WorkerTokenInput{TaskKey: "WK-2"}); err != nil {
		t.Fatal(err)
	}
}
