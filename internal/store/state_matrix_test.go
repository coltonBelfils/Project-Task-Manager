package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

// matrixFixture holds the keys of tasks in every state, across three projects: MA, MB and the
// archived MX.
type matrixFixture struct {
	Epic, SubParent, ReadyLeaf, DoneLeaf                 string
	InProgress, BlockedExternal, Cancelled               string
	UserDecision, UserDone, UserStale                    string
	DepOnUser, BlockedParent, InheritedDep               string
	CompositeWithUser, StaleLeaf, StaleParent, StaleProp string
	DiamondTop                                           string
}

// seedMatrix fills s with tasks of every kind, status, owner, priority and difficulty, nested,
// tagged, stale, and waiting on each other within and across projects.
func seedMatrix(t *testing.T, s *Store) matrixFixture {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"MA", "MB", "MX"} {
		_, err := s.CreateProject(ctx, CreateProjectInput{Key: k, Name: "Matrix " + k})
		check(err)
	}
	prio := func(p model.Priority) *model.Priority { return &p }
	mk := func(in CreateTaskInput) string {
		t.Helper()
		if in.ProjectKey == "" {
			in.ProjectKey = "MA"
		}
		return add(t, s, ctx, in).Key
	}
	done := func(k string) {
		t.Helper()
		_, err := s.CompleteTask(ctx, "", k, "ok", true, false, false, model.OwnerAgent, "seed")
		check(err)
	}
	flag := func(k string, includeDone bool) {
		t.Helper()
		_, err := s.FlagNeedsUpdate(ctx, "", k, "changed", includeDone, false, model.OwnerAgent, "seed")
		check(err)
	}

	var f matrixFixture
	f.Epic = mk(CreateTaskInput{Title: "Epic", Kind: model.KindEpic, Priority: prio(0), Tags: []string{"core"}})
	f.SubParent = mk(CreateTaskInput{Title: "Engine", ParentRef: f.Epic, Priority: prio(1), Tags: []string{"backend"}})
	f.ReadyLeaf = mk(CreateTaskInput{Title: "Lexer", ParentRef: f.SubParent, Priority: prio(0), Difficulty: model.DifficultyHard, Tags: []string{"backend", "cli"}})
	f.DoneLeaf = mk(CreateTaskInput{Title: "Manifest", ParentRef: f.SubParent, Priority: prio(3), Difficulty: model.DifficultyTrivial, Tags: []string{"backend"}})
	done(f.DoneLeaf)

	f.InProgress = mk(CreateTaskInput{Title: "Pool", Priority: prio(1), Difficulty: model.DifficultyMedium, Tags: []string{"backend"}})
	_, err := s.StartTask(ctx, "", f.InProgress, false, model.OwnerAgent, "seed")
	check(err)
	f.BlockedExternal = mk(CreateTaskInput{Title: "Vendor SDK", Difficulty: model.DifficultyEasy})
	_, err = s.BlockTask(ctx, "", f.BlockedExternal, "waiting", model.OwnerAgent, "seed")
	check(err)

	f.UserDecision = mk(CreateTaskInput{Title: "Choose TLS", OwnerRole: model.OwnerUser, Kind: model.KindDecision, Priority: prio(0), Description: "1) a 2) b"})
	mk(CreateTaskInput{Title: "Release date?", OwnerRole: model.OwnerUser, Kind: model.KindQuestion})
	f.UserDone = mk(CreateTaskInput{Title: "Approve audit", OwnerRole: model.OwnerUser, Priority: prio(1)})
	done(f.UserDone)
	f.UserStale = mk(CreateTaskInput{Title: "Review contract", OwnerRole: model.OwnerUser, Priority: prio(1)})
	flag(f.UserStale, false)

	f.DepOnUser = mk(CreateTaskInput{Title: "TLS listener", DependsOn: []string{f.UserDecision}, Priority: prio(1), Difficulty: model.DifficultyMedium, Tags: []string{"backend"}})
	f.Cancelled = mk(CreateTaskInput{Title: "XML", Kind: model.KindChore})
	mk(CreateTaskInput{Title: "XML validator", DependsOn: []string{f.Cancelled}, Priority: prio(3)})
	_, _, err = s.CancelTask(ctx, "", f.Cancelled, "gone", false, model.OwnerAgent, "seed")
	check(err)
	f.BlockedParent = mk(CreateTaskInput{Title: "TLS subsystems", DependsOn: []string{f.UserDecision}, Priority: prio(1)})
	f.InheritedDep = mk(CreateTaskInput{Title: "ALPN", ParentRef: f.BlockedParent, Priority: prio(1), Difficulty: model.DifficultyEasy})

	f.CompositeWithUser = mk(CreateTaskInput{Title: "Auth", Kind: model.KindEpic, Priority: prio(1)})
	mk(CreateTaskInput{Title: "Client secret", ParentRef: f.CompositeWithUser, OwnerRole: model.OwnerUser})
	mk(CreateTaskInput{Title: "Callback", ParentRef: f.CompositeWithUser, Difficulty: model.DifficultyEasy})

	f.StaleLeaf = mk(CreateTaskInput{Title: "Registers", Priority: prio(0), Difficulty: model.DifficultyExpert, Tags: []string{"backend"}})
	flag(f.StaleLeaf, false)
	f.StaleParent = mk(CreateTaskInput{Title: "Codegen", Priority: prio(1)})
	f.StaleProp = mk(CreateTaskInput{Title: "Selection", ParentRef: f.StaleParent, Difficulty: model.DifficultyHard})
	flag(f.StaleParent, false)
	flag(f.DoneLeaf, true)

	f.DiamondTop = mk(CreateTaskInput{Title: "Parser panic", Kind: model.KindBug, Priority: prio(0), Difficulty: model.DifficultyEasy, Tags: []string{"cli"}})
	done(f.DiamondTop)
	left := mk(CreateTaskInput{Title: "Fuzz", DependsOn: []string{f.DiamondTop}, Tags: []string{"cli"}})
	right := mk(CreateTaskInput{Title: "Spans", DependsOn: []string{f.DiamondTop}, Tags: []string{"cli"}})
	mk(CreateTaskInput{Title: "Parity", DependsOn: []string{left, right}, Tags: []string{"cli"}})

	mk(CreateTaskInput{ProjectKey: "MB", Title: "Scheduler", Priority: prio(1), Difficulty: model.DifficultyEasy})
	mk(CreateTaskInput{ProjectKey: "MB", Title: "Integrate lexer", DependsOn: []string{f.ReadyLeaf}, Difficulty: model.DifficultyMedium, Tags: []string{"cli"}})
	mk(CreateTaskInput{ProjectKey: "MX", Title: "Legacy"})
	_, err = s.UpdateProject(ctx, "MX", UpdateProjectInput{Archived: ptr(true)})
	check(err)
	return f
}

// Every action on a task in every state, by an agent and by the user: allowed or refused, with
// which code, and what the task becomes.
func TestActionsOnTasksInEveryState(t *testing.T) {
	seeded := newTestStore(t)
	fx := seedMatrix(t, seeded)
	image := filepath.Join(t.TempDir(), "seed.db")
	if _, err := seeded.db.Exec(`VACUUM INTO ?`, image); err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}

	states := []struct{ name, key string }{
		{"agent_todo_ready", fx.ReadyLeaf},
		{"agent_todo_dep_blocked", fx.DepOnUser},
		{"agent_todo_inherited_dep_blocked", fx.InheritedDep},
		{"agent_todo_stale_direct", fx.StaleLeaf},
		{"agent_todo_stale_propagated", fx.StaleProp},
		{"agent_in_progress", fx.InProgress},
		{"agent_blocked_external", fx.BlockedExternal},
		{"agent_done", fx.DiamondTop},
		{"agent_cancelled", fx.Cancelled},
		{"agent_composite_open_children", fx.SubParent},
		{"agent_composite_with_user_child", fx.CompositeWithUser},
		{"user_todo_decision", fx.UserDecision},
		{"user_todo_stale", fx.UserStale},
		{"user_done", fx.UserDone},
	}

	type expectation struct {
		errCode    string
		wantStatus model.Status
		deleted    bool
	}
	okStatus := func(st model.Status) expectation { return expectation{wantStatus: st} }
	fail := func(errCode string) expectation { return expectation{errCode: errCode} }
	// The user (or an agent that says by_user) amends an answered for:user task; it stays done.
	amendAnswer := func(actor model.OwnerRole) expectation {
		if actor != model.OwnerUser {
			return fail(model.ErrCodeGuardrailUserTask)
		}
		return okStatus(model.StatusDone)
	}

	actions := []struct {
		name  string
		run   func(s *Store, ctx context.Context, k string, role model.OwnerRole) error
		check func(state string, actor model.OwnerRole) expectation
	}{
		{
			name: "start",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.StartTask(ctx, "", k, false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ErrCodeGuardrailComposite)
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ErrCodeGuardrailStaleTask)
					}
					if s == "user_done" {
						return fail(model.ErrCodeValidation)
					}
					return okStatus(model.StatusInProgress)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ErrCodeGuardrailStaleTask)
				case "agent_done", "agent_cancelled":
					return fail(model.ErrCodeValidation)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				case "agent_in_progress":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeConflict) // someone else has it
					}
					return okStatus(model.StatusInProgress)
				case "agent_todo_ready":
					return okStatus(model.StatusInProgress)
				}
				return fail("no expectation")
			},
		},
		{
			name: "start_ack_stale",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.StartTask(ctx, "", k, true, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ErrCodeGuardrailComposite)
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					if s == "user_done" {
						return fail(model.ErrCodeValidation)
					}
					return okStatus(model.StatusInProgress)
				case "agent_done", "agent_cancelled":
					return fail(model.ErrCodeValidation)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				case "agent_in_progress":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeConflict)
					}
					return okStatus(model.StatusInProgress)
				default:
					return okStatus(model.StatusInProgress)
				}
			},
		},
		{
			name: "done",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.CompleteTask(ctx, "", k, "ok", false, false, false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "user_todo_decision", "user_todo_stale":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ErrCodeGuardrailStaleTask)
					}
					return okStatus(model.StatusDone)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ErrCodeGuardrailStaleTask)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ErrCodeGuardrailComposite)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "done_by_user_ack_stale_complete_children",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.CompleteTask(ctx, "", k, "ok", true, true, true, role, "tester")
				return err
			},
			check: func(s string, _ model.OwnerRole) expectation {
				actor := model.OwnerUser // by_user
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "done_complete_children",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.CompleteTask(ctx, "", k, "ok", false, true, false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "user_todo_decision", "user_todo_stale":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ErrCodeGuardrailStaleTask)
					}
					return okStatus(model.StatusDone)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ErrCodeGuardrailStaleTask)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children":
					// DoneLeaf child is stale! validateSubtreeForCompletionTx skips terminal children, so open ReadyAgentLeaf succeeds.
					return okStatus(model.StatusDone)
				case "agent_composite_with_user_child":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					return okStatus(model.StatusDone)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "done_by_user_ack_stale",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.CompleteTask(ctx, "", k, "ok", true, false, true, role, "tester")
				return err
			},
			check: func(s string, _ model.OwnerRole) expectation {
				actor := model.OwnerUser // by_user
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ErrCodeGuardrailComposite)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "block",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.BlockTask(ctx, "", k, "wait", role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != model.OwnerUser {
					return fail(model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_done" || s == "agent_cancelled" || s == "user_done" {
					return fail(model.ErrCodeValidation)
				}
				return okStatus(model.StatusBlocked)
			},
		},
		{
			name: "unblock",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.UnblockTask(ctx, "", k, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != model.OwnerUser {
					return fail(model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_blocked_external" {
					return okStatus(model.StatusTodo)
				}
				return fail(model.ErrCodeValidation)
			},
		},
		{
			name: "cancel",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, _, err := s.CancelTask(ctx, "", k, "nope", false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "user_done":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					return fail(model.ErrCodeValidation)
				case "agent_done", "agent_cancelled":
					return fail(model.ErrCodeValidation)
				case "user_todo_decision", "user_todo_stale", "agent_composite_with_user_child":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					return okStatus(model.StatusCancelled)
				default:
					return okStatus(model.StatusCancelled)
				}
			},
		},
		{
			name: "reopen",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.ReopenTask(ctx, "", k, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != model.OwnerUser {
					return fail(model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_done" || s == "agent_cancelled" || s == "user_done" {
					return okStatus(model.StatusTodo)
				}
				return fail(model.ErrCodeValidation)
			},
		},
		{
			name: "delete",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.DeleteTask(ctx, "", k, false, false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					return expectation{deleted: true}
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ErrCodeGuardrailComposite)
				case "agent_todo_ready", "agent_done", "agent_cancelled":
					// These fixture tasks have open dependents: agents need force (PTM-78).
					if actor != model.OwnerUser {
						return fail(model.ErrCodeConflict)
					}
					return expectation{deleted: true}
				default:
					return expectation{deleted: true}
				}
			},
		},
		{
			name: "delete_cascade",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.DeleteTask(ctx, "", k, true, false, role, "tester")
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				switch s {
				case "user_todo_decision", "user_todo_stale", "user_done", "agent_composite_with_user_child":
					if actor != model.OwnerUser {
						return fail(model.ErrCodeGuardrailUserTask)
					}
					return expectation{deleted: true}
				case "agent_todo_ready", "agent_done", "agent_cancelled", "agent_composite_open_children":
					// Open dependents on the task or its subtree: agents need force (PTM-78).
					if actor != model.OwnerUser {
						return fail(model.ErrCodeConflict)
					}
					return expectation{deleted: true}
				default:
					return expectation{deleted: true}
				}
			},
		},
		{
			name: "split",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.SplitTaskRich(ctx, "", k, []SplitSubtaskInput{{Title: "Sub A"}, {Title: "Sub B"}}, false, nil, role, "tester")
				return err
			},
			check: func(s string, _ model.OwnerRole) expectation {
				if s == "agent_cancelled" {
					return fail(model.ErrCodeValidation)
				}
				// Splitting an in_progress or done parent leaves parent todo/re-synced; no error suffices.
				return expectation{}
			},
		},
		{
			name: "update_for_agent",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.UpdateTask(ctx, "", k, UpdateTaskInput{OwnerRole: ptr(model.OwnerAgent), ActorRole: role, ActorName: "tester"})
				return err
			},
			check: func(s string, actor model.OwnerRole) expectation {
				if (s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done") && actor != model.OwnerUser {
					return fail(model.ErrCodeGuardrailUserTask)
				}
				return expectation{}
			},
		},
		{
			name: "flag_update",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.FlagNeedsUpdate(ctx, "", k, "drift", false, false, role, "tester")
				return err
			},
			check: func(s string, _ model.OwnerRole) expectation {
				if s == "agent_cancelled" {
					return fail(model.ErrCodeValidation)
				}
				return expectation{}
			},
		},
		{
			name: "clear_update",
			run: func(s *Store, ctx context.Context, k string, role model.OwnerRole) error {
				_, err := s.ClearNeedsUpdate(ctx, "", k, false, false, "", role, "tester")
				return err
			},
			check: func(s string, _ model.OwnerRole) expectation {
				return expectation{}
			},
		},
	}

	for _, st := range states {
		for _, act := range actions {
			for _, role := range []model.OwnerRole{model.OwnerAgent, model.OwnerUser} {
				t.Run(st.name+"/"+act.name+"/"+string(role), func(t *testing.T) {
					t.Parallel()
					path := filepath.Join(t.TempDir(), "ptm.db")
					if err := os.WriteFile(path, seed, 0o600); err != nil {
						t.Fatal(err)
					}
					conn, err := db.Open(path)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					s, ctx := NewLocal(conn), t.Context()
					want := act.check(st.name, role)

					err = act.run(s, ctx, st.key, role)
					if want.errCode != "" {
						if err == nil || appCode(err) != want.errCode {
							t.Fatalf("want %s, got %v", want.errCode, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					after, err := s.GetTask(ctx, "", st.key)
					switch {
					case want.deleted:
						if appCode(err) != model.ErrCodeNotFound {
							t.Fatalf("still there: %s %v", after.Status, err)
						}
					case err != nil:
						t.Fatal(err)
					case want.wantStatus != "" && after.Status != want.wantStatus:
						t.Fatalf("want %s, got %s", want.wantStatus, after.Status)
					}
					var bad int
					if err := conn.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&bad); err != nil || bad != 0 {
						t.Fatalf("%d broken foreign keys (%v)", bad, err)
					}
				})
			}
		}
	}
}

// Each list filter, alone and combined, against the same condition applied to the whole list.
func TestListFiltersMatchTheirConditions(t *testing.T) {
	s := newTestStore(t)
	fx := seedMatrix(t, s)
	ctx := t.Context()
	list := func(f ListTasksFilter) []model.Task {
		t.Helper()
		got, err := s.ListTasks(ctx, f)
		if err != nil {
			t.Fatalf("%+v: %v", f, err)
		}
		return got
	}
	blocked := func(tk model.Task) bool {
		return tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal
	}
	type filter struct {
		name  string
		set   func(*ListTasksFilter)
		match func(model.Task) bool
	}
	// Filters of different groups can be combined; within a group they exclude each other.
	var groups [][]filter
	var g []filter
	for _, v := range model.ValidStatuses {
		g = append(g, filter{"status=" + string(v), func(f *ListTasksFilter) { f.Status = &v }, func(tk model.Task) bool { return tk.Status == v }})
	}
	groups, g = append(groups, g), nil
	for _, v := range []model.OwnerRole{model.OwnerAgent, model.OwnerUser} {
		g = append(g, filter{"owner=" + string(v), func(f *ListTasksFilter) { f.OwnerRole = &v }, func(tk model.Task) bool { return tk.OwnerRole == v }})
	}
	groups, g = append(groups, g), nil
	for _, v := range model.ValidKinds {
		g = append(g, filter{"kind=" + string(v), func(f *ListTasksFilter) { f.Kind = &v }, func(tk model.Task) bool { return tk.Kind == v }})
	}
	groups, g = append(groups, g), nil
	for v := model.Priority(0); v <= 3; v++ {
		g = append(g, filter{"priority=" + string(rune('0'+v)), func(f *ListTasksFilter) { f.Priority = &v }, func(tk model.Task) bool { return tk.Priority == v }})
	}
	groups, g = append(groups, g), nil
	for _, v := range append(slices.Clone(model.ValidDifficulties), "") {
		g = append(g, filter{"difficulty=" + string(v), func(f *ListTasksFilter) { f.Difficulty = &v }, func(tk model.Task) bool { return tk.Difficulty == v }})
	}
	groups = append(groups, g,
		[]filter{
			{"stale", func(f *ListTasksFilter) { f.NeedsUpdate = ptr(true) }, func(tk model.Task) bool { return tk.NeedsUpdate }},
			{"not stale", func(f *ListTasksFilter) { f.NeedsUpdate = ptr(false) }, func(tk model.Task) bool { return !tk.NeedsUpdate }},
		},
		[]filter{
			{"ready", func(f *ListTasksFilter) { f.ReadyOnly = true }, func(tk model.Task) bool { return tk.EffectiveState == model.EffectiveReady }},
			{"blocked", func(f *ListTasksFilter) { f.BlockedOnly = true }, blocked},
		},
		[]filter{
			{"top", func(f *ListTasksFilter) { f.TopLevel = true }, func(tk model.Task) bool { return tk.ParentKey == "" }},
			{"parent", func(f *ListTasksFilter) { f.ParentRef = fx.CompositeWithUser }, func(tk model.Task) bool { return tk.ParentKey == fx.CompositeWithUser }},
		},
		[]filter{{"leaves", func(f *ListTasksFilter) { f.LeavesOnly = true }, func(tk model.Task) bool { return tk.IsLeaf }}},
		[]filter{{"tag", func(f *ListTasksFilter) { f.Tag = "cli" }, func(tk model.Task) bool { return slices.Contains(tk.Tags, "cli") }}},
	)

	for _, scope := range []ListTasksFilter{{ProjectKey: "MA"}, {AllProjects: true}} {
		base := list(scope)
		if slices.ContainsFunc(base, func(tk model.Task) bool { return tk.ProjectKey == "MX" }) {
			t.Fatal("tasks of an archived project are listed")
		}
		check := func(fs ...filter) {
			t.Helper()
			in, name := scope, "all projects:"+map[bool]string{true: "yes", false: "no"}[scope.AllProjects]
			for _, f := range fs {
				f.set(&in)
				name += " " + f.name
			}
			var got, want []string
			for _, tk := range list(in) {
				got = append(got, tk.Key)
			}
			for _, tk := range base {
				if !slices.ContainsFunc(fs, func(f filter) bool { return !f.match(tk) }) {
					want = append(want, tk.Key)
				}
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %v, want %v", name, got, want)
			}
		}
		for i, a := range groups {
			for _, fa := range a {
				check(fa)
				for _, b := range groups[i+1:] {
					for _, fb := range b {
						check(fa, fb)
					}
				}
			}
		}
	}

	// A parent alone says which project.
	if got := list(ListTasksFilter{ParentRef: fx.SubParent}); len(got) != 2 {
		t.Errorf("children of %s without a project: %d", fx.SubParent, len(got))
	}
}

// What ptm calls ready, for every scope, owner and difficulty, with and without stale and parents.
func TestReadyFiltersMatchTheirConditions(t *testing.T) {
	s := newTestStore(t)
	fx := seedMatrix(t, s)
	all, err := s.ListTasks(t.Context(), ListTasksFilter{AllProjects: true})
	if err != nil {
		t.Fatal(err)
	}
	under := []string{fx.Epic, fx.SubParent, fx.ReadyLeaf, fx.DoneLeaf} // the task itself counts
	owners := []*model.OwnerRole{nil, ptr(model.OwnerAgent), ptr(model.OwnerUser)}
	diffs := []*model.Difficulty{nil, ptr(model.Difficulty(""))}
	for _, d := range model.ValidDifficulties {
		diffs = append(diffs, &d)
	}
	seen := 0
	for _, scope := range []ReadyOptions{{ProjectKey: "MA"}, {AllProjects: true}, {UnderRef: fx.Epic}} {
		for _, own := range owners {
			for _, diff := range diffs {
				for i := range 4 {
					opts := scope
					opts.Filter.OwnerRole, opts.Filter.Difficulty, opts.IncludeStale, opts.IncludeComposite = own, diff, i&1 != 0, i&2 != 0
					tasks, err := s.GetReady(t.Context(), opts)
					if err != nil {
						t.Fatal(err)
					}
					var got, want []string
					for _, tk := range tasks {
						got = append(got, tk.Key)
					}
					for _, tk := range all {
						waiting := tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal
						if tk.Status == model.StatusTodo && !waiting &&
							(opts.IncludeStale || !tk.NeedsUpdate) && (opts.IncludeComposite || tk.IsLeaf) &&
							(own == nil || tk.OwnerRole == *own) && (diff == nil || tk.Difficulty == *diff) &&
							(scope.ProjectKey == "" || tk.ProjectKey == scope.ProjectKey) &&
							(scope.UnderRef == "" || slices.Contains(under, tk.Key)) {
							want = append(want, tk.Key)
						}
					}
					seen += len(got)
					slices.Sort(got)
					slices.Sort(want)
					if !slices.Equal(got, want) {
						t.Errorf("%+v owner %v difficulty %v: got %v, want %v", scope, own, diff, got, want)
					}
				}
			}
		}
	}
	if seen == 0 {
		t.Error("nothing was ever ready")
	}
}
