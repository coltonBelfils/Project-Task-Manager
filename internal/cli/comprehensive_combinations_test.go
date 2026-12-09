package cli

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestComprehensiveFilterCombinationMatrix(t *testing.T) {
	env, fx := seedRichFixture(t)

	allAlpha := decodeTasks(t, env.mustJSON("-p", "ALPHA", "list").Data)
	allProjects := decodeTasks(t, env.mustJSON("--all-projects", "list").Data)
	if len(allAlpha) < 15 || len(allProjects) <= len(allAlpha) {
		t.Fatalf("unexpected fixture size: alpha=%d all=%d", len(allAlpha), len(allProjects))
	}

	// Ensure archived ARCH project tasks are excluded from --all-projects list.
	for _, tk := range allProjects {
		if tk.ProjectKey == fx.ArchKey {
			t.Fatalf("archived project task %s leaked into --all-projects list", tk.Key)
		}
	}

	type listFilterCase struct {
		name      string
		scopeArgs []string
		args      []string
		alias     bool
		match     func(model.Task) bool
		base      []model.Task
	}

	var cases []listFilterCase
	scopes := []struct {
		name string
		args []string
		base []model.Task
	}{
		{"alpha", []string{"-p", "ALPHA"}, allAlpha},
		{"all", []string{"--all-projects"}, allProjects},
	}

	// Single-filter coverage across every enum and boolean flag.
	for _, sc := range scopes {
		for _, st := range model.ValidStatuses {
			st := st
			cases = append(cases, listFilterCase{
				name:      sc.name + "/status=" + string(st),
				scopeArgs: sc.args,
				args:      []string{"--status", string(st)},
				match:     func(tk model.Task) bool { return tk.Status == st },
				base:      sc.base,
			})
		}
		for _, own := range []model.OwnerRole{model.OwnerAgent, model.OwnerUser} {
			own := own
			cases = append(cases, listFilterCase{
				name:      sc.name + "/for=" + string(own),
				scopeArgs: sc.args,
				args:      []string{"--for", string(own)},
				match:     func(tk model.Task) bool { return tk.OwnerRole == own },
				base:      sc.base,
			})
		}
		for _, knd := range model.ValidKinds {
			knd := knd
			cases = append(cases, listFilterCase{
				name:      sc.name + "/kind=" + string(knd),
				scopeArgs: sc.args,
				args:      []string{"--kind", string(knd)},
				match:     func(tk model.Task) bool { return tk.Kind == knd },
				base:      sc.base,
			})
		}
		for p := 0; p <= 3; p++ {
			p := p
			cases = append(cases, listFilterCase{
				name:      sc.name + "/priority=" + strconv.Itoa(p),
				scopeArgs: sc.args,
				args:      []string{"--priority", strconv.Itoa(p)},
				match:     func(tk model.Task) bool { return int(tk.Priority) == p },
				base:      sc.base,
			})
		}
		for _, diff := range append(slices.Clone(model.ValidDifficulties), "none") {
			diff := diff
			want := diff
			if diff == "none" {
				want = ""
			}
			cases = append(cases, listFilterCase{
				name:      sc.name + "/difficulty=" + string(diff),
				scopeArgs: sc.args,
				args:      []string{"--difficulty", string(diff)},
				match:     func(tk model.Task) bool { return tk.Difficulty == want },
				base:      sc.base,
			})
		}

		cases = append(cases,
			listFilterCase{
				name:      sc.name + "/top",
				scopeArgs: sc.args,
				args:      []string{"--top"},
				match:     func(tk model.Task) bool { return tk.ParentKey == "" },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/needs-update",
				scopeArgs: sc.args,
				args:      []string{"--needs-update"},
				alias:     true,
				match:     func(tk model.Task) bool { return tk.NeedsUpdate },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/no-stale",
				scopeArgs: sc.args,
				args:      []string{"--no-stale"},
				match:     func(tk model.Task) bool { return !tk.NeedsUpdate },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/ready",
				scopeArgs: sc.args,
				args:      []string{"--ready"},
				match:     func(tk model.Task) bool { return tk.EffectiveState == model.EffectiveReady },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/blocked",
				scopeArgs: sc.args,
				args:      []string{"--blocked"},
				match: func(tk model.Task) bool {
					return tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal
				},
				base: sc.base,
			},
			listFilterCase{
				name:      sc.name + "/leaves",
				scopeArgs: sc.args,
				args:      []string{"--leaves"},
				match:     func(tk model.Task) bool { return tk.IsLeaf },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/tag=backend",
				scopeArgs: sc.args,
				args:      []string{"--tag", "backend"},
				match:     func(tk model.Task) bool { return slices.Contains(tk.Tags, "backend") },
				base:      sc.base,
			},
		)

		// Pairwise and multi-way filter combinations.
		cases = append(cases,
			listFilterCase{
				name:      sc.name + "/status+for",
				scopeArgs: sc.args,
				args:      []string{"--status", "todo", "--for", "user"},
				match:     func(tk model.Task) bool { return tk.Status == model.StatusTodo && tk.OwnerRole == model.OwnerUser },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/kind+difficulty",
				scopeArgs: sc.args,
				args:      []string{"--kind", "bug", "--difficulty", "easy"},
				match:     func(tk model.Task) bool { return tk.Kind == model.KindBug && tk.Difficulty == model.DifficultyEasy },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/priority+ready",
				scopeArgs: sc.args,
				args:      []string{"--priority", "0", "--ready"},
				match:     func(tk model.Task) bool { return tk.Priority == 0 && tk.EffectiveState == model.EffectiveReady },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/priority+blocked",
				scopeArgs: sc.args,
				args:      []string{"--priority", "1", "--blocked"},
				match: func(tk model.Task) bool {
					return tk.Priority == 1 && (tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal)
				},
				base: sc.base,
			},
			listFilterCase{
				name:      sc.name + "/needs-update+leaves",
				scopeArgs: sc.args,
				args:      []string{"--needs-update", "--leaves"},
				match:     func(tk model.Task) bool { return tk.NeedsUpdate && tk.IsLeaf },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/no-stale+leaves+ready",
				scopeArgs: sc.args,
				args:      []string{"--no-stale", "--leaves", "--ready"},
				match: func(tk model.Task) bool {
					return !tk.NeedsUpdate && tk.IsLeaf && tk.EffectiveState == model.EffectiveReady
				},
				base: sc.base,
			},
			listFilterCase{
				name:      sc.name + "/tag+difficulty",
				scopeArgs: sc.args,
				args:      []string{"--tag", "cli", "--difficulty", "hard"},
				match: func(tk model.Task) bool {
					return slices.Contains(tk.Tags, "cli") && tk.Difficulty == model.DifficultyHard
				},
				base: sc.base,
			},
			listFilterCase{
				name:      sc.name + "/top+kind",
				scopeArgs: sc.args,
				args:      []string{"--top", "--kind", "epic"},
				match:     func(tk model.Task) bool { return tk.ParentKey == "" && tk.Kind == model.KindEpic },
				base:      sc.base,
			},
			listFilterCase{
				name:      sc.name + "/for+blocked+leaves",
				scopeArgs: sc.args,
				args:      []string{"--for", "agent", "--blocked", "--leaves"},
				match: func(tk model.Task) bool {
					return tk.OwnerRole == model.OwnerAgent && tk.IsLeaf &&
						(tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal)
				},
				base: sc.base,
			},
			listFilterCase{
				name:      sc.name + "/status+no-stale+tag",
				scopeArgs: sc.args,
				args:      []string{"--status", "done", "--no-stale", "--tag", "cli"},
				match: func(tk model.Task) bool {
					return tk.Status == model.StatusDone && !tk.NeedsUpdate && slices.Contains(tk.Tags, "cli")
				},
				base: sc.base,
			},
		)
	}

	// --parent combinations (with -p ALPHA and inferred without -p).
	cases = append(cases,
		listFilterCase{
			name:      "parent+status+for",
			scopeArgs: []string{"-p", "ALPHA"},
			args:      []string{"--parent", fx.CompositeWithUser, "--status", "todo", "--for", "user"},
			match: func(tk model.Task) bool {
				return tk.ParentKey == fx.CompositeWithUser && tk.Status == model.StatusTodo && tk.OwnerRole == model.OwnerUser
			},
			base: allAlpha,
		},
		listFilterCase{
			name:      "parent-inferred-no-p",
			scopeArgs: nil,
			args:      []string{"--parent", fx.EpicSubParent, "--leaves"},
			match:     func(tk model.Task) bool { return tk.ParentKey == fx.EpicSubParent && tk.IsLeaf },
			base:      allAlpha,
		},
	)

	for _, tc := range cases {
		cmdName := "list"
		if tc.alias {
			cmdName = "ls"
		}
		full := append([]string{}, tc.scopeArgs...)
		full = append(full, cmdName)
		full = append(full, tc.args...)
		got := decodeTasks(t, env.mustJSON(full...).Data)

		var wantKeys []string
		for _, tk := range tc.base {
			if tc.match(tk) {
				wantKeys = append(wantKeys, tk.Key)
			}
		}
		var gotKeys []string
		for _, tk := range got {
			gotKeys = append(gotKeys, tk.Key)
		}
		slices.Sort(wantKeys)
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("list case %s mismatch:\ngot:  %v\nwant: %v", tc.name, gotKeys, wantKeys)
		}
	}

	// Conflicting flag pairs and invalid enum values on list -> ExitValidation (2).
	invalidList := [][]string{
		{"-p", "ALPHA", "list", "--needs-update", "--no-stale"},
		{"-p", "ALPHA", "list", "--ready", "--blocked"},
		{"-p", "ALPHA", "list", "--top", "--parent", fx.EpicRoot},
		{"-p", "ALPHA", "list", "--status", "bogus"},
		{"-p", "ALPHA", "list", "--for", "bogus"},
		{"-p", "ALPHA", "list", "--kind", "bogus"},
		{"-p", "ALPHA", "list", "--priority", "9"},
		{"-p", "ALPHA", "list", "--difficulty", "bogus"},
	}
	for _, args := range invalidList {
		env.expectError(model.ExitValidation, model.ErrCodeValidation, append([]string{"--json"}, args...)...)
	}

	// Exhaustive Cartesian `ready` matrix across scopes, --for, --difficulty, --include-stale, --include-parents.
	readyScopes := []struct {
		name string
		args []string
	}{
		{"alpha", []string{"-p", "ALPHA"}},
		{"all", []string{"--all-projects"}},
		{"under", []string{"--under", fx.EpicRoot}},
	}
	owners := []string{"", "agent", "user"}
	diffs := []string{"", "trivial", "easy", "medium", "hard", "expert", "none"}

	for _, sc := range readyScopes {
		for _, own := range owners {
			for _, diff := range diffs {
				var baseSet, staleSet, parentSet []model.Task
				for _, incStale := range []bool{false, true} {
					for _, incParents := range []bool{false, true} {
						args := []string{"ready"}
						if sc.name != "under" {
							args = append(sc.args, args...)
						} else {
							args = append(args, sc.args...)
						}
						if own != "" {
							args = append(args, "--for", own)
						}
						if diff != "" {
							args = append(args, "--difficulty", diff)
						}
						if incStale {
							args = append(args, "--include-stale")
						}
						if incParents {
							args = append(args, "--include-parents")
						}

						tasks := decodeTasks(t, env.mustJSON(args...).Data)
						for _, tk := range tasks {
							if tk.Status != model.StatusTodo {
								t.Fatalf("ready %v returned non-todo %s (%s)", args, tk.Key, tk.Status)
							}
							if tk.EffectiveState == model.EffectiveBlockedByDeps || tk.EffectiveState == model.EffectiveBlockedExternal {
								t.Fatalf("ready %v returned blocked task %s (%s)", args, tk.Key, tk.EffectiveState)
							}
							if !incStale && tk.NeedsUpdate {
								t.Fatalf("ready %v returned stale task %s without --include-stale", args, tk.Key)
							}
							if !incParents && !tk.IsLeaf {
								t.Fatalf("ready %v returned non-leaf %s without --include-parents", args, tk.Key)
							}
							if own != "" && string(tk.OwnerRole) != own {
								t.Fatalf("ready %v returned wrong owner %s for %s", args, tk.OwnerRole, tk.Key)
							}
							if diff != "" {
								wantDiff := model.Difficulty(diff)
								if diff == "none" {
									wantDiff = ""
								}
								if tk.Difficulty != wantDiff {
									t.Fatalf("ready %v returned wrong difficulty %q for %s", args, tk.Difficulty, tk.Key)
								}
							}
							if sc.name == "alpha" && tk.ProjectKey != "ALPHA" {
								t.Fatalf("ready %v leaked project %s", args, tk.ProjectKey)
							}
							if tk.ProjectKey == fx.ArchKey {
								t.Fatalf("ready %v leaked archived task %s", args, tk.Key)
							}
						}

						if !incStale && !incParents {
							baseSet = tasks
						} else if incStale && !incParents {
							staleSet = tasks
						} else if !incStale && incParents {
							parentSet = tasks
						}
					}
				}

				// Monotonic superset invariants.
				assertSuperset(t, "include-stale", baseSet, staleSet)
				assertSuperset(t, "include-parents", baseSet, parentSet)
			}
		}
	}
}

func assertSuperset(t *testing.T, label string, sub, sup []model.Task) {
	t.Helper()
	supKeys := make(map[string]bool, len(sup))
	for _, tk := range sup {
		supKeys[tk.Key] = true
	}
	for _, tk := range sub {
		if !supKeys[tk.Key] {
			t.Fatalf("%s monotonic superset violated: %s present in base but missing in superset", label, tk.Key)
		}
	}
}

func TestComprehensiveStateCommandMatrix(t *testing.T) {
	baseEnv, fx := seedRichFixture(t)

	type stateEntry struct {
		name string
		key  string
	}
	states := []stateEntry{
		{"agent_todo_ready", fx.ReadyAgentLeaf},
		{"agent_todo_dep_blocked", fx.DepOnUserLeaf},
		{"agent_todo_inherited_dep_blocked", fx.InheritedDepChild},
		{"agent_todo_stale_direct", fx.StaleDirectLeaf},
		{"agent_todo_stale_propagated", fx.StalePropChild},
		{"agent_in_progress", fx.InProgressLeaf},
		{"agent_blocked_external", fx.BlockedExternal},
		{"agent_done", fx.DiamondTop},
		{"agent_cancelled", fx.CancelledTask},
		{"agent_composite_open_children", fx.EpicSubParent},
		{"agent_composite_with_user_child", fx.CompositeWithUser},
		{"user_todo_decision", fx.UserDecision},
		{"user_todo_stale", fx.UserStaleTask},
		{"user_done", fx.UserDoneTask},
	}

	type expectation struct {
		exitCode   int
		errCode    string
		wantStatus model.Status
		deleted    bool
	}

	type cmdSpec struct {
		name  string
		build func(key string) []string
		check func(stateName, actor string) expectation
	}

	okStatus := func(st model.Status) expectation {
		return expectation{exitCode: model.ExitOK, wantStatus: st}
	}
	fail := func(exitCode int, errCode string) expectation {
		return expectation{exitCode: exitCode, errCode: errCode}
	}

	// The user (or an agent passing --by-user) amends an answered for:user task; it stays done.
	amendAnswer := func(actor string) expectation {
		if actor != "user" {
			return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
		}
		return okStatus(model.StatusDone)
	}

	commands := []cmdSpec{
		{
			name:  "start",
			build: func(k string) []string { return []string{"start", k} },
			check: func(s, actor string) expectation {
				switch s {
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
					}
					if s == "user_done" {
						return fail(model.ExitValidation, model.ErrCodeValidation)
					}
					return okStatus(model.StatusInProgress)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
				case "agent_done", "agent_cancelled":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_in_progress":
					if actor != "user" {
						return fail(model.ExitConflict, model.ErrCodeConflict) // someone else has it
					}
					return okStatus(model.StatusInProgress)
				case "agent_todo_ready":
					return okStatus(model.StatusInProgress)
				}
				return fail(model.ExitGeneral, "")
			},
		},
		{
			name:  "start_ack_stale",
			build: func(k string) []string { return []string{"start", k, "--ack-stale"} },
			check: func(s, actor string) expectation {
				switch s {
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					if s == "user_done" {
						return fail(model.ExitValidation, model.ErrCodeValidation)
					}
					return okStatus(model.StatusInProgress)
				case "agent_done", "agent_cancelled":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_in_progress":
					if actor != "user" {
						return fail(model.ExitConflict, model.ErrCodeConflict)
					}
					return okStatus(model.StatusInProgress)
				default:
					return okStatus(model.StatusInProgress)
				}
			},
		},
		{
			name:  "done",
			build: func(k string) []string { return []string{"done", k, "--resolution", "ok"} },
			check: func(s, actor string) expectation {
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "user_todo_decision", "user_todo_stale":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
					}
					return okStatus(model.StatusDone)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "done_by_user_ack_stale_complete_children",
			build: func(k string) []string {
				return []string{"done", k, "--by-user", "--ack-stale", "--complete-children", "--resolution", "ok"}
			},
			check: func(s, _ string) expectation {
				actor := "user" // --by-user
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name:  "done_complete_children",
			build: func(k string) []string { return []string{"done", k, "--complete-children", "--resolution", "ok"} },
			check: func(s, actor string) expectation {
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "user_todo_decision", "user_todo_stale":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
					}
					return okStatus(model.StatusDone)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children":
					// DoneLeaf child is stale! validateSubtreeForCompletionTx skips terminal children, so open ReadyAgentLeaf succeeds.
					return okStatus(model.StatusDone)
				case "agent_composite_with_user_child":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					return okStatus(model.StatusDone)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name:  "resolve",
			build: func(k string) []string { return []string{"resolve", k, "--resolution", "ok"} },
			check: func(s, actor string) expectation {
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "user_todo_decision", "user_todo_stale":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					if s == "user_todo_stale" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
					}
					return okStatus(model.StatusDone)
				case "agent_todo_stale_direct", "agent_todo_stale_propagated":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name: "resolve_by_user_ack_stale",
			build: func(k string) []string {
				return []string{"resolve", k, "--by-user", "--ack-stale", "--resolution", "ok"}
			},
			check: func(s, _ string) expectation {
				actor := "user" // --by-user
				switch s {
				case "agent_cancelled", "agent_done":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_done":
					return amendAnswer(actor)
				case "agent_blocked_external", "agent_todo_dep_blocked", "agent_todo_inherited_dep_blocked":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailBlocked)
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				default:
					return okStatus(model.StatusDone)
				}
			},
		},
		{
			name:  "block",
			build: func(k string) []string { return []string{"block", k, "--reason", "wait"} },
			check: func(s, actor string) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != "user" {
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_done" || s == "agent_cancelled" || s == "user_done" {
					return fail(model.ExitValidation, model.ErrCodeValidation)
				}
				return okStatus(model.StatusBlocked)
			},
		},
		{
			name:  "unblock",
			build: func(k string) []string { return []string{"unblock", k} },
			check: func(s, actor string) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != "user" {
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_blocked_external" {
					return okStatus(model.StatusTodo)
				}
				return fail(model.ExitValidation, model.ErrCodeValidation)
			},
		},
		{
			name:  "cancel",
			build: func(k string) []string { return []string{"cancel", k, "--reason", "nope"} },
			check: func(s, actor string) expectation {
				switch s {
				case "user_done":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "agent_done", "agent_cancelled":
					return fail(model.ExitValidation, model.ErrCodeValidation)
				case "user_todo_decision", "user_todo_stale", "agent_composite_with_user_child":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					return okStatus(model.StatusCancelled)
				default:
					return okStatus(model.StatusCancelled)
				}
			},
		},
		{
			name:  "reopen",
			build: func(k string) []string { return []string{"reopen", k} },
			check: func(s, actor string) expectation {
				userOwned := s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done"
				if userOwned && actor != "user" {
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
				}
				if s == "agent_done" || s == "agent_cancelled" || s == "user_done" {
					return okStatus(model.StatusTodo)
				}
				return fail(model.ExitValidation, model.ErrCodeValidation)
			},
		},
		{
			name:  "delete",
			build: func(k string) []string { return []string{"delete", k} },
			check: func(s, actor string) expectation {
				switch s {
				case "user_todo_decision", "user_todo_stale", "user_done":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					return expectation{exitCode: model.ExitOK, deleted: true}
				case "agent_composite_open_children", "agent_composite_with_user_child":
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailComposite)
				case "agent_todo_ready", "agent_done", "agent_cancelled":
					// These fixture tasks have open dependents: agents need --force (PTM-78).
					if actor != "user" {
						return fail(model.ExitConflict, model.ErrCodeConflict)
					}
					return expectation{exitCode: model.ExitOK, deleted: true}
				default:
					return expectation{exitCode: model.ExitOK, deleted: true}
				}
			},
		},
		{
			name:  "delete_cascade",
			build: func(k string) []string { return []string{"delete", k, "--cascade"} },
			check: func(s, actor string) expectation {
				switch s {
				case "user_todo_decision", "user_todo_stale", "user_done", "agent_composite_with_user_child":
					if actor != "user" {
						return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
					}
					return expectation{exitCode: model.ExitOK, deleted: true}
				case "agent_todo_ready", "agent_done", "agent_cancelled", "agent_composite_open_children":
					// Open dependents on the task or its subtree: agents need --force (PTM-78).
					if actor != "user" {
						return fail(model.ExitConflict, model.ErrCodeConflict)
					}
					return expectation{exitCode: model.ExitOK, deleted: true}
				default:
					return expectation{exitCode: model.ExitOK, deleted: true}
				}
			},
		},
		{
			name:  "split",
			build: func(k string) []string { return []string{"split", k, "--into", "Sub A", "--into", "Sub B"} },
			check: func(s, _ string) expectation {
				if s == "agent_cancelled" {
					return fail(model.ExitValidation, model.ErrCodeValidation)
				}
				// Splitting an in_progress or done parent leaves parent todo/re-synced; checking ExitOK suffices.
				return expectation{exitCode: model.ExitOK}
			},
		},
		{
			name:  "update_for_agent",
			build: func(k string) []string { return []string{"update", k, "--for", "agent"} },
			check: func(s, actor string) expectation {
				if (s == "user_todo_decision" || s == "user_todo_stale" || s == "user_done") && actor != "user" {
					return fail(model.ExitGuardrail, model.ErrCodeGuardrailUserTask)
				}
				return expectation{exitCode: model.ExitOK}
			},
		},
		{
			name:  "flag_update",
			build: func(k string) []string { return []string{"flag-update", k, "--reason", "drift"} },
			check: func(s, _ string) expectation {
				if s == "agent_cancelled" {
					return fail(model.ExitValidation, model.ErrCodeValidation)
				}
				return expectation{exitCode: model.ExitOK}
			},
		},
		{
			name:  "clear_update",
			build: func(k string) []string { return []string{"clear-update", k} },
			check: func(s, _ string) expectation {
				return expectation{exitCode: model.ExitOK}
			},
		},
	}

	actors := []string{"agent", "user"}
	integrityChecked := 0
	for _, st := range states {
		for _, cmd := range commands {
			for _, actor := range actors {
				cellName := st.name + "/" + cmd.name + "/" + actor
				t.Run(cellName, func(t *testing.T) {
					cloneEnv := baseEnv.clone(t)
					args := append([]string{"--json", "--actor", actor}, cmd.build(st.key)...)
					want := cmd.check(st.name, actor)

					code, env, stdout, stderr := cloneEnv.run(args...)
					if code != want.exitCode {
						t.Fatalf("cell %s: want exit %d, got %d (stdout=%s stderr=%s)", cellName, want.exitCode, code, stdout, stderr)
					}
					if want.exitCode != model.ExitOK {
						if env.OK || env.Error == nil {
							t.Fatalf("cell %s: expected JSON error envelope, got stdout=%s", cellName, stdout)
						}
						if want.errCode != "" && env.Error.Code != want.errCode {
							t.Fatalf("cell %s: want errCode %s, got %s (msg=%s)", cellName, want.errCode, env.Error.Code, env.Error.Message)
						}
						return
					}
					if !env.OK {
						t.Fatalf("cell %s: expected ok=true, got stdout=%s", cellName, stdout)
					}
					if want.deleted {
						cloneEnv.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "show", st.key)
					} else if want.wantStatus != "" {
						after := decodeTaskDetail(t, cloneEnv.mustJSON("show", st.key).Data)
						if after.Status != want.wantStatus {
							t.Fatalf("cell %s: want post-status %s, got %s", cellName, want.wantStatus, after.Status)
						}
					}
					if integrityChecked < 20 {
						integrityChecked++
						cloneEnv.assertDBIntegrity(t)
					}
				})
			}
		}
	}
}

func TestComprehensiveMultiCommandPipelines(t *testing.T) {
	// Pipeline 1: End-to-end cross-project lifecycle touching almost every command in sequence.
	t.Run("end_to_end_cross_project", func(t *testing.T) {
		env := newCLITestEnv(t)
		env.mustJSON("project", "create", "Core", "--key", "COR")
		env.mustJSON("project", "create", "UI", "--key", "UI")

		epic := decodeTask(t, env.mustJSON("-p", "COR", "add", "Core Epic", "--kind", "epic").Data)
		parts := decodeTasks(t, env.mustJSON("split", epic.Key, "--into", "Step 1", "--into", "Step 2", "--chain").Data)
		uiTask := decodeTask(t, env.mustJSON("-p", "UI", "add", "Build UI Screen").Data)

		env.mustJSON("dep", "add", uiTask.Key, "--on", parts[1].Key)
		for _, rt := range model.ValidRelationTypes {
			env.mustJSON("ref", "add", uiTask.Key, parts[0].Key, "--type", string(rt), "--note", "link-"+string(rt))
		}
		env.mustJSON("comment", parts[0].Key, "Started pipeline")
		env.mustJSON("flag-update", epic.Key, "--reason", "Spec change", "--cascade-dependents")

		var staleGroups []model.StaleGroup
		_ = json.Unmarshal(env.mustJSON("--all-projects", "stale").Data, &staleGroups)
		if len(staleGroups) == 0 {
			t.Fatal("expected stale groups after flag-update --cascade-dependents")
		}
		var nextRep model.NextReport
		_ = json.Unmarshal(env.mustJSON("--all-projects", "next").Data, &nextRep)
		if len(nextRep.NeedsUpdate) == 0 {
			t.Fatal("expected needs_update items in next report")
		}

		env.mustJSON("update", parts[0].Key, "--desc", "Refreshed", "--clear-update")
		env.mustJSON("clear-update", epic.Key, "--recursive")
		env.mustJSON("clear-update", uiTask.Key)

		env.mustJSON("start", parts[0].Key)
		env.mustJSON("block", parts[0].Key, "--reason", "Waiting")
		env.mustJSON("unblock", parts[0].Key)
		env.mustJSON("release", parts[0].Key)
		env.mustJSON("start", parts[0].Key)
		env.mustJSON("done", parts[0].Key, "--resolution", "Step 1 ok")
		env.mustJSON("reopen", parts[0].Key)
		env.mustJSON("done", parts[0].Key, "--resolution", "Step 1 ok again")
		env.mustJSON("done", parts[1].Key, "--resolution", "Step 2 ok")

		// uiTask is now unblocked; cancel a helper task with --flag-dependents, lint, clean up, move, delete, archive.
		helper := decodeTask(t, env.mustJSON("-p", "COR", "add", "Optional helper").Data)
		env.mustJSON("dep", "add", uiTask.Key, "--on", helper.Key)
		env.mustJSON("cancel", helper.Key, "--reason", "Cut", "--flag-dependents")
		var lintIssues []model.LintIssue
		_ = json.Unmarshal(env.mustJSON("--all-projects", "lint").Data, &lintIssues)
		if len(lintIssues) == 0 {
			t.Fatal("expected lint issue for cancelled dependency")
		}
		env.mustJSON("dep", "rm", uiTask.Key, "--on", helper.Key)
		env.mustJSON("ref", "rm", uiTask.Key, parts[0].Key)

		uiParent := decodeTask(t, env.mustJSON("-p", "UI", "add", "UI Group").Data)
		env.mustJSON("move", uiTask.Key, "--parent", uiParent.Key)
		env.mustJSON("delete", uiParent.Key, "--cascade")
		env.mustJSON("project", "update", "UI", "--name", "UI Renamed")
		env.mustJSON("project", "archive", "UI")
		env.mustJSON("project", "archive", "UI", "--unarchive")

		env.assertDBIntegrity(t)
	})

	// Pipeline 2: Parent rollup + staleness interaction.
	t.Run("parent_rollup_held_by_staleness", func(t *testing.T) {
		env := newCLITestEnv(t)
		env.mustJSON("project", "create", "Roll", "--key", "ROL")
		p := decodeTask(t, env.mustJSON("-p", "ROL", "add", "Parent").Data)
		c := decodeTask(t, env.mustJSON("add", "Child", "--parent", p.Key).Data)

		env.mustJSON("flag-update", p.Key, "--reason", "Verify rollup")
		env.mustJSON("clear-update", c.Key)
		env.mustJSON("done", c.Key, "--resolution", "Child finished")

		// Parent must remain open because needs_update=1 holds it back.
		pMid := decodeTaskDetail(t, env.mustJSON("show", p.Key).Data)
		if pMid.Status == model.StatusDone {
			t.Fatalf("expected stale parent %s to stay open until clear-update", p.Key)
		}

		var cu model.ClearUpdateResult
		_ = json.Unmarshal(env.mustJSON("clear-update", p.Key).Data, &cu)
		if !slices.Contains(cu.AutoCompleted, p.Key) {
			t.Fatalf("expected %s in AutoCompleted, got %+v", p.Key, cu)
		}
		if st := decodeTaskDetail(t, env.mustJSON("show", p.Key).Data).Status; st != model.StatusDone {
			t.Fatalf("expected parent %s done after clear-update, got %s", p.Key, st)
		}
	})

	// Pipeline 3: move + inherited dependencies + cycle prevention.
	t.Run("move_inherited_deps_and_cycles", func(t *testing.T) {
		env := newCLITestEnv(t)
		env.mustJSON("project", "create", "Move", "--key", "MOV")
		blocker := decodeTask(t, env.mustJSON("-p", "MOV", "add", "Blocker").Data)
		blockedParent := decodeTask(t, env.mustJSON("-p", "MOV", "add", "Blocked Parent", "--depends-on", blocker.Key).Data)
		freeLeaf := decodeTask(t, env.mustJSON("-p", "MOV", "add", "Free Leaf").Data)

		// Move freeLeaf under blockedParent -> inherits blocker -> blocked_by_deps.
		moved := decodeTask(t, env.mustJSON("move", freeLeaf.Key, "--parent", blockedParent.Key).Data)
		if moved.EffectiveState != model.EffectiveBlockedByDeps {
			t.Fatalf("expected %s to become blocked_by_deps under %s, got %s", freeLeaf.Key, blockedParent.Key, moved.EffectiveState)
		}
		// Promote back to top-level -> ready again.
		promoted := decodeTask(t, env.mustJSON("move", freeLeaf.Key, "--parent", "none").Data)
		if promoted.EffectiveState != model.EffectiveReady {
			t.Fatalf("expected %s to return to ready after move --parent none, got %s", freeLeaf.Key, promoted.EffectiveState)
		}
		// Moving blocker under a task depending on blocker creates a cycle -> ExitConflict (4).
		env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "move", blocker.Key, "--parent", blockedParent.Key)
	})

	// Pipeline 4: cancel + reopen cycle prevention & cancelled-ancestor rejection.
	t.Run("cancel_reopen_guardrails", func(t *testing.T) {
		env := newCLITestEnv(t)
		env.mustJSON("project", "create", "Reop", "--key", "REO")
		parent := decodeTask(t, env.mustJSON("-p", "REO", "add", "Parent").Data)
		child := decodeTask(t, env.mustJSON("add", "Child", "--parent", parent.Key).Data)
		env.mustJSON("cancel", parent.Key)

		// Cannot reopen child while parent is cancelled.
		env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "reopen", child.Key)
		env.mustJSON("reopen", parent.Key)
		env.mustJSON("reopen", child.Key)

		// Reopening a cancelled task that would recreate a cycle is rejected.
		a := decodeTask(t, env.mustJSON("-p", "REO", "add", "A").Data)
		b := decodeTask(t, env.mustJSON("-p", "REO", "add", "B", "--depends-on", a.Key).Data)
		env.mustJSON("cancel", a.Key)
		// A cancelled task cannot gain dependencies (PTM-92)...
		env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "add", a.Key, "--on", b.Key)
		// ...but older databases may hold such an edge; reopening into the cycle is still refused.
		conn, err := sql.Open("sqlite", env.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Exec(`INSERT INTO task_dependencies(task_id, depends_on_id, created_at)
			SELECT a.id, b.id, 'x' FROM tasks a, tasks b WHERE a.key = ? AND b.key = ?`, a.Key, b.Key); err != nil {
			t.Fatal(err)
		}
		env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "reopen", a.Key)
	})

	// Pipeline 5: Env vars (PTM_DB, PTM_ACTOR, PTM_ACTOR_NAME), CWD auto-detection (root_path subdir & .ptm-project), -p override, bare numeric IDs.
	t.Run("env_vars_cwd_and_bare_ids", func(t *testing.T) {
		env, fx := seedRichFixture(t)
		t.Setenv("PTM_DB", env.dbPath)
		t.Setenv("PTM_ACTOR", "user")
		t.Setenv("PTM_ACTOR_NAME", "env-alice")

		// Run without --db flag using PTM_DB!
		code, jEnv, stdout, stderr := env.runRaw("--json", "project", "list")
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf("PTM_DB failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}

		// PTM_ACTOR=user + PTM_ACTOR_NAME=env-alice applies to comments & user task resolve without --actor flags.
		code, jEnv, stdout, stderr = env.runRaw("--json", "comment", fx.ReadyAgentLeaf, "Env actor comment")
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf("PTM_ACTOR comment failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		var cmt model.Comment
		_ = json.Unmarshal(jEnv.Data, &cmt)
		if cmt.AuthorRole != model.OwnerUser || cmt.AuthorName != "env-alice" {
			t.Fatalf("expected user:env-alice on comment, got %+v", cmt)
		}

		// CWD inside nested subdirectory of ALPHA RootPath auto-detects ALPHA.
		subAlpha := filepath.Join(fx.AlphaDir, "pkg", "sub")
		if err := os.MkdirAll(subAlpha, 0o755); err != nil {
			t.Fatal(err)
		}
		origWD, _ := os.Getwd()
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		if err := os.Chdir(subAlpha); err != nil {
			t.Fatal(err)
		}
		code, jEnv, stdout, stderr = env.runRaw("--json", "status")
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf("CWD subdir status failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		var alphaSum model.ProjectSummary
		_ = json.Unmarshal(jEnv.Data, &alphaSum)
		if alphaSum.Key != "ALPHA" {
			t.Fatalf("expected CWD subdir to detect ALPHA, got %s", alphaSum.Key)
		}

		// Bare numeric task ID resolves to active CWD project ALPHA, while -p BETA overrides it.
		numAlpha := strings.TrimPrefix(fx.ReadyAgentLeaf, "ALPHA-")
		code, jEnv, stdout, stderr = env.runRaw("--json", "show", numAlpha)
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf("bare numeric show in CWD failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		if d := decodeTaskDetail(t, jEnv.Data); d.Key != fx.ReadyAgentLeaf {
			t.Fatalf("expected %s, got %s", fx.ReadyAgentLeaf, d.Key)
		}

		// CWD inside .ptm-project marker directory detects BETA, and -p ALPHA overrides it.
		if err := os.Chdir(fx.BetaMarkerDir); err != nil {
			t.Fatal(err)
		}
		code, jEnv, stdout, stderr = env.runRaw("--json", "status")
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf(".ptm-project marker status failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		var betaSum model.ProjectSummary
		_ = json.Unmarshal(jEnv.Data, &betaSum)
		if betaSum.Key != "BETA" {
			t.Fatalf("expected .ptm-project to detect BETA, got %s", betaSum.Key)
		}

		code, jEnv, stdout, stderr = env.runRaw("--json", "-p", "ALPHA", "status")
		if code != model.ExitOK || !jEnv.OK {
			t.Fatalf("-p ALPHA override failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		_ = json.Unmarshal(jEnv.Data, &alphaSum)
		if alphaSum.Key != "ALPHA" {
			t.Fatalf("expected -p ALPHA override, got %s", alphaSum.Key)
		}
	})
}
