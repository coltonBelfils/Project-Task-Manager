package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newAddCmd() *cobra.Command {
	var desc, accept, kindStr, ownerStr, parentRef, diffStr, scopePolicyStr string
	var priority int
	var files, verifyCmds, tags, deps []string

	cmd := &cobra.Command{
		Use:   "add <title>",
		Short: "Create an atomic task (or composite parent task)",
		Long: `Creates a new task in the active project with optional parent, dependencies, file pointers,
acceptance criteria, tags, and ownership (agent vs user).`,
		Example: `  ptm add "Fix NaN != handling in LLVM backend" --files internal/codegen/llvmgen.go --accept "go test ./tests -run NaN passes"
  ptm add "Choose concurrency model" --for user --kind decision --desc "1:1 OS threads vs M:N green threads"
  ptm add "Port lexer" --parent LOW-10 --depends-on LOW-9 --tag selfhost`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := a.optionalProjectKey(cmd.Context())
			if projKey == "" && strings.TrimSpace(parentRef) == "" {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			prio := model.Priority(priority)
			diff, err := model.NormalizeDifficulty(diffStr)
			if err != nil {
				return err
			}
			scopePolicy, err := model.NormalizeFileScopePolicy(scopePolicyStr)
			if err != nil {
				return err
			}
			t, err := st.CreateTask(cmd.Context(), store.CreateTaskInput{
				ProjectKey:         projKey,
				ParentRef:          parentRef,
				Title:              args[0],
				Description:        desc,
				AcceptanceCriteria: accept,
				Kind:               model.Kind(kindStr),
				OwnerRole:          model.OwnerRole(ownerStr),
				Priority:           &prio,
				Difficulty:         diff,
				FileRefs:           files,
				VerifyCmds:         verifyCmds,
				FileScopePolicy:    scopePolicy,
				Tags:               tags,
				DependsOn:          deps,
				ActorRole:          role,
				ActorName:          name,
			})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Created %s: %s %s\n", t.Key, t.Title, formatTaskBadges(t))
			return nil
		},
	}

	cmd.Flags().StringVar(&desc, "desc", "", "Detailed description (Markdown)")
	cmd.Flags().StringVar(&accept, "accept", "", "Acceptance criteria / verification checklist")
	cmd.Flags().StringVar(&kindStr, "kind", "task", "Task kind: task|decision|question|bug|chore|epic")
	cmd.Flags().StringVar(&ownerStr, "for", "agent", "Owner role: agent|user")
	cmd.Flags().IntVar(&priority, "priority", 2, "Priority: 0 (critical), 1 (high), 2 (medium), 3 (low)")
	cmd.Flags().StringVar(&diffStr, "difficulty", "", "Estimated difficulty: trivial|easy|medium|hard|expert")
	cmd.Flags().StringVar(&parentRef, "parent", "", "Parent task key or number (makes this a subtask)")
	cmd.Flags().StringArrayVar(&files, "files", nil, "Relevant file/symbol reference (repeatable; commas are kept as part of the ref)")
	cmd.Flags().StringArrayVar(&verifyCmds, "verify-cmd", nil, "Executable shell verification command (repeatable; commas are kept)")
	cmd.Flags().StringVar(&scopePolicyStr, "file-scope-policy", "", "File-scope check policy against --files: off|warn|strict")
	cmd.Flags().StringSliceVar(&tags, "tag", nil, "Tags (repeatable or comma-separated)")
	cmd.Flags().StringSliceVar(&deps, "depends-on", nil, "Blocking prerequisite task keys (repeatable or comma-separated)")
	return cmd
}

func (a *App) newShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "show <id>",
		Short:   "Show task details, subtasks, dependencies, references, and comments",
		Example: `  ptm show LOW-42`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := a.optionalProjectKey(cmd.Context())
			detail, err := st.GetTask(cmd.Context(), projKey, args[0])
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(detail)
			}
			a.renderTaskDetail(detail)
			return nil
		},
	}
}

func (a *App) newContextCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "context <id>",
		Short: "Load complete agent context dossier for a task in one call",
		Long: `Returns everything an AI agent needs to execute a task: project info, ancestor chain,
direct subtasks, own & inherited prerequisites (including resolved decisions!), tasks it unblocks,
bidirectional references, and comments.`,
		Example: `  ptm context LOW-42 --json`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := a.optionalProjectKey(cmd.Context())
			ctxDossier, err := st.GetContext(cmd.Context(), projKey, args[0])
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(ctxDossier)
			}
			a.renderContextDossier(ctxDossier)
			return nil
		},
	}
}

func (a *App) newListCmd() *cobra.Command {
	var statusStr, ownerStr, kindStr, parentRef, tag, diffStr string
	var priority int
	var topLevel, needsUpdate, noStale, readyOnly, blockedOnly, leavesOnly, includeRolledUp bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List tasks with rich filters",
		Example: `  ptm list --ready
  ptm list --for user --status todo
  ptm list --needs-update --all-projects --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if needsUpdate && noStale {
				return model.NewAppError(model.ErrCodeValidation, "conflicting flags: --needs-update and --no-stale cannot be combined", "")
			}
			if readyOnly && blockedOnly {
				return model.NewAppError(model.ErrCodeValidation, "conflicting flags: --ready and --blocked cannot be combined", "")
			}
			if topLevel && strings.TrimSpace(parentRef) != "" {
				return model.NewAppError(model.ErrCodeValidation, "conflicting flags: --top and --parent cannot be combined", "")
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				projKey = a.optionalProjectKey(cmd.Context())
				if projKey == "" && strings.TrimSpace(parentRef) == "" {
					projKey, err = a.resolveProjectKey(cmd.Context())
					if err != nil {
						return err
					}
				}
			}
			f := store.ListTasksFilter{
				ProjectKey:      projKey,
				AllProjects:     a.AllProjects,
				ParentRef:       parentRef,
				TopLevel:        topLevel,
				Tag:             tag,
				ReadyOnly:       readyOnly,
				BlockedOnly:     blockedOnly,
				LeavesOnly:      leavesOnly,
				IncludeRolledUp: includeRolledUp,
			}
			if cmd.Flags().Changed("status") {
				s := model.Status(statusStr)
				if !s.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", statusStr), "Valid: todo, in_progress, blocked, done, cancelled.")
				}
				f.Status = &s
			}
			if cmd.Flags().Changed("for") {
				o := model.OwnerRole(ownerStr)
				if !o.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner %q", ownerStr), "Valid: agent, user.")
				}
				f.OwnerRole = &o
			}
			if cmd.Flags().Changed("kind") {
				k := model.Kind(kindStr)
				if !k.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid kind %q", kindStr), "")
				}
				f.Kind = &k
			}
			if cmd.Flags().Changed("priority") {
				p := model.Priority(priority)
				if !p.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid priority %d", priority), "")
				}
				f.Priority = &p
			}
			if cmd.Flags().Changed("difficulty") {
				d, err := model.NormalizeDifficulty(diffStr)
				if err != nil {
					return err
				}
				f.Difficulty = &d
			}
			if needsUpdate {
				v := true
				f.NeedsUpdate = &v
			} else if noStale {
				v := false
				f.NeedsUpdate = &v
			}

			tasks, err := st.ListTasks(cmd.Context(), f)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tasks)
			}
			a.renderTaskList(tasks)
			return nil
		},
	}

	cmd.Flags().StringVar(&statusStr, "status", "", "Filter by status: todo|in_progress|blocked|done|cancelled")
	cmd.Flags().StringVar(&ownerStr, "for", "", "Filter by owner: agent|user")
	cmd.Flags().StringVar(&kindStr, "kind", "", "Filter by kind: task|decision|question|bug|chore|epic")
	cmd.Flags().IntVar(&priority, "priority", 0, "Filter by priority (0-3); all priorities when omitted")
	cmd.Flags().StringVar(&diffStr, "difficulty", "", "Filter by difficulty: trivial|easy|medium|hard|expert|none")
	cmd.Flags().StringVar(&parentRef, "parent", "", "Filter by direct parent task key")
	cmd.Flags().BoolVar(&topLevel, "top", false, "Only top-level tasks (no parent)")
	cmd.Flags().StringVar(&tag, "tag", "", "Filter by tag name")
	cmd.Flags().BoolVar(&needsUpdate, "needs-update", false, "Only tasks marked needs_update")
	cmd.Flags().BoolVar(&noStale, "no-stale", false, "Exclude tasks marked needs_update")
	cmd.Flags().BoolVar(&readyOnly, "ready", false, "Only unblocked ready leaf tasks")
	cmd.Flags().BoolVar(&blockedOnly, "blocked", false, "Only blocked tasks")
	cmd.Flags().BoolVar(&leavesOnly, "leaves", false, "Only leaf tasks")
	cmd.Flags().BoolVar(&includeRolledUp, "include-rolled-up", false, "Include subtasks that were rolled up into a parent")
	return cmd
}

func (a *App) newTreeCmd() *cobra.Command {
	var compact, includeRolledUp bool
	var maxDepth int
	var statusStr string

	cmd := &cobra.Command{
		Use:   "tree [root-id]",
		Short: "Display hierarchical task tree with progress and badges",
		Example: `  ptm tree
  ptm tree LOW-10
  ptm tree --compact --max-depth 2 --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			rootRef := ""
			if len(args) > 0 {
				rootRef = args[0]
			}
			projKey := a.optionalProjectKey(cmd.Context())
			if projKey == "" && rootRef == "" {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			opts := store.TreeOptions{
				ProjectKey:      projKey,
				RootRef:         rootRef,
				IncludeRolledUp: includeRolledUp,
			}
			if cmd.Flags().Changed("max-depth") {
				opts.MaxDepth = &maxDepth
			}
			if cmd.Flags().Changed("status") {
				s := model.Status(strings.TrimSpace(statusStr))
				if !s.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", statusStr), "Valid: todo, in_progress, blocked, done, cancelled.")
				}
				opts.Status = &s
			}
			tree, err := st.GetTreeWithOptions(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				if compact {
					return a.printJSON(model.CompactTree(tree))
				}
				return a.printJSON(tree)
			}
			a.renderTree(tree)
			return nil
		},
	}
	cmd.Flags().BoolVar(&compact, "compact", false, "Emit lightweight tree nodes in --json output")
	cmd.Flags().IntVar(&maxDepth, "max-depth", -1, "Maximum tree depth to return (0 = roots only)")
	cmd.Flags().StringVar(&statusStr, "status", "", "Filter to tasks with status: todo|in_progress|blocked|done|cancelled")
	cmd.Flags().BoolVar(&includeRolledUp, "include-rolled-up", false, "Include subtasks that were rolled up into a parent")
	return cmd
}

func (a *App) newUpdateCmd() *cobra.Command {
	var title, desc, accept, kindStr, ownerStr, resolution, diffStr, scopePolicyStr string
	var priority int
	var expectedVer int64
	var files, verifyCmds, tags []string
	var clearUpdate bool
	var reviewAfter string

	cmd := &cobra.Command{
		Use:   "update <id>",
		Short: "Update task fields (optionally clearing needs_update atomically)",
		Example: `  ptm update LOW-42 --desc "Updated plan" --files internal/sema/a.go --clear-update
  ptm update LOW-42 --for user --kind decision`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			in := store.UpdateTaskInput{
				ClearUpdate: clearUpdate,
				ActorRole:   role,
				ActorName:   name,
			}
			if cmd.Flags().Changed("title") {
				in.Title = &title
			}
			if cmd.Flags().Changed("desc") {
				in.Description = &desc
			}
			if cmd.Flags().Changed("accept") {
				in.AcceptanceCriteria = &accept
			}
			if cmd.Flags().Changed("kind") {
				k := model.Kind(kindStr)
				in.Kind = &k
			}
			if cmd.Flags().Changed("for") {
				o := model.OwnerRole(ownerStr)
				in.OwnerRole = &o
			}
			if cmd.Flags().Changed("priority") {
				p := model.Priority(priority)
				in.Priority = &p
			}
			if cmd.Flags().Changed("difficulty") {
				d, err := model.NormalizeDifficulty(diffStr)
				if err != nil {
					return err
				}
				in.Difficulty = &d
			}
			if cmd.Flags().Changed("files") {
				in.FileRefs = &files
			}
			if cmd.Flags().Changed("verify-cmd") {
				in.VerifyCmds = &verifyCmds
			}
			if cmd.Flags().Changed("file-scope-policy") {
				p, err := model.NormalizeFileScopePolicy(scopePolicyStr)
				if err != nil {
					return err
				}
				in.FileScopePolicy = &p
			}
			if cmd.Flags().Changed("tag") {
				in.Tags = &tags
			}
			if cmd.Flags().Changed("resolution") {
				in.Resolution = &resolution
			}
			if cmd.Flags().Changed("expected-version") {
				in.ExpectedVersion = &expectedVer
			}
			if cmd.Flags().Changed("review-after") {
				in.ReviewAfter = &reviewAfter
			}

			t, err := st.UpdateTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], in)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Updated %s (v%d): %s\n", t.Key, t.Version, t.Title)
			return nil
		},
	}

	cmd.Flags().StringVar(&title, "title", "", "New title")
	cmd.Flags().StringVar(&desc, "desc", "", "New description")
	cmd.Flags().StringVar(&accept, "accept", "", "New acceptance criteria")
	cmd.Flags().StringVar(&kindStr, "kind", "", "New kind: task|decision|question|bug|chore|epic")
	cmd.Flags().StringVar(&ownerStr, "for", "", "New owner: agent|user")
	cmd.Flags().IntVar(&priority, "priority", 0, "New priority (0-3); unchanged when omitted")
	cmd.Flags().StringVar(&diffStr, "difficulty", "", "New difficulty: trivial|easy|medium|hard|expert|none")
	cmd.Flags().StringArrayVar(&files, "files", nil, "Replace file references (repeatable; commas are kept as part of the ref)")
	cmd.Flags().StringArrayVar(&verifyCmds, "verify-cmd", nil, "Replace executable verification commands (repeatable; pass \"\" to clear)")
	cmd.Flags().StringVar(&scopePolicyStr, "file-scope-policy", "", "New file-scope check policy: off|warn|strict|none")
	cmd.Flags().StringSliceVar(&tags, "tag", nil, "Replace tags")
	cmd.Flags().StringVar(&resolution, "resolution", "", "Update resolution text")
	cmd.Flags().BoolVar(&clearUpdate, "clear-update", false, "Atomically clear needs_update flag on this task")
	cmd.Flags().Int64Var(&expectedVer, "expected-version", 0, "Optimistic concurrency version check")
	cmd.Flags().StringVar(&reviewAfter, "review-after", "", "Review date (YYYY-MM-DD) for a blocked task; empty string clears it")
	return cmd
}

// describeRekey lists key changes in a stable order, e.g. "TMP-1 -> LOW-9, TMP-2 -> LOW-10".
func describeRekey(keys map[string]string) string {
	out := make([]string, 0, len(keys))
	for from, to := range keys {
		out = append(out, from+" -> "+to)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func (a *App) newMoveCmd() *cobra.Command {
	var parentRef, dest string
	cmd := &cobra.Command{
		Use:   "move <id> [--parent <parent-id|none>] [--to-project <key>]",
		Short: "Reparent a task, promote it to top-level, or move it to another project",
		Long:  "With --to-project, the task and its subtasks move to that project and get new keys. Dependencies,\nreferences, comments and tags are kept, including links to tasks left behind.",
		Example: `  ptm move LOW-14 --parent LOW-10
  ptm move LOW-14 --parent none
  ptm move TMP-3 --to-project LOW --parent LOW-10`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			if dest != "" {
				res, err := st.MoveTaskToProject(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], dest, parentRef, role, name)
				if err != nil {
					return err
				}
				return a.printRekey(res, "Moved "+describeRekey(res.Keys))
			}
			if !cmd.Flags().Changed("parent") {
				return model.NewAppError(model.ErrCodeValidation, "pass --parent or --to-project", "")
			}
			t, err := st.MoveTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], parentRef, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			if t.ParentKey != "" {
				fmt.Fprintf(a.Out, "Moved %s under %s\n", t.Key, t.ParentKey)
			} else {
				fmt.Fprintf(a.Out, "Moved %s to top level\n", t.Key)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&parentRef, "parent", "", "Target parent key or 'none' for top-level")
	cmd.Flags().StringVar(&dest, "to-project", "", "Move the task and its subtasks to this project")
	return cmd
}

func (a *App) newSplitCmd() *cobra.Command {
	var into []string
	var chain bool
	var ownerStr string

	cmd := &cobra.Command{
		Use:     "split <id> --into <subtask1> --into <subtask2>...",
		Short:   "Break a task into atomic child subtasks",
		Long:    "Creates atomic child subtasks under <id>. With --chain, each new subtask depends on the previous one.",
		Example: `  ptm split LOW-20 --into "Add parser AST node" --into "Update sema checks" --into "Add unit tests" --chain`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			var ownerPtr *model.OwnerRole
			if cmd.Flags().Changed("for") {
				o := model.OwnerRole(ownerStr)
				ownerPtr = &o
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			children, err := st.SplitTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], into, chain, ownerPtr, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(children)
			}
			if !a.Quiet {
				fmt.Fprintf(a.Out, "Split into %d subtasks:\n", len(children))
			}
			a.renderTaskList(children)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&into, "into", nil, "Subtask title (repeat at least twice)")
	cmd.Flags().BoolVar(&chain, "chain", false, "Chain subtasks sequentially via depends_on")
	cmd.Flags().StringVar(&ownerStr, "for", "", "Override owner role for created subtasks (agent|user)")
	_ = cmd.MarkFlagRequired("into")
	return cmd
}

func (a *App) newStartCmd() *cobra.Command {
	var ackStale, takeOver bool
	var agent string
	cmd := &cobra.Command{
		Use:     "start <id>",
		Short:   "Mark a ready leaf task as in_progress",
		Long:    "Enforces guardrails: refuses tasks another agent holds (unless --take-over), composite parents, unfinished dependencies, for:user tasks (unless --actor user), and needs_update tasks (unless --ack-stale).",
		Example: `  ptm start LOW-42`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			ctx := store.WithAgent(cmd.Context(), agent)
			if takeOver {
				ctx = store.WithTakeOver(ctx)
			}
			t, err := st.StartTask(ctx, a.optionalProjectKey(cmd.Context()), args[0], ackStale, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Started %s: %s\n", t.Key, t.Title)
			return nil
		},
	}
	cmd.Flags().BoolVar(&ackStale, "ack-stale", false, "Allow starting even if marked needs_update")
	cmd.Flags().BoolVar(&takeOver, "take-over", false, "Take the task even though another agent holds it")
	cmd.Flags().StringVar(&agent, "agent", "", "Agent name to claim the task for")
	return cmd
}

// withAgentFlag adds --agent to a command that ends or breaks up a task's work, which is refused
// to anyone but the agent holding the task and the user.
func withAgentFlag(cmd *cobra.Command) *cobra.Command {
	var agent string
	cmd.Flags().StringVar(&agent, "agent", "", "Your agent name, if you hold the task under one")
	cmd.PreRun = func(cmd *cobra.Command, _ []string) {
		cmd.SetContext(store.WithAgent(cmd.Context(), agent))
	}
	return cmd
}

func (a *App) newDoneCmd() *cobra.Command {
	var resolution, title, parent string
	var byUser, completeChildren, ackStale bool
	var fileRefs []string
	cmd := &cobra.Command{
		Use:   "done <id> [<id>...] | done --title \"...\" --resolution \"...\"",
		Short: "Mark one or more tasks complete and record the resolution",
		Long: `Completes tasks, auto-completes eligible parents, and reports newly unblocked downstream tasks.
Works from todo or in_progress: unfinished dependencies, external blocks, needs_update, open
children and for:user ownership are enforced either way. With several ids, all are completed in one
transaction (in order) with the same resolution, or none are.`,
		Example: `  ptm done LOW-42 --resolution "Added IEEE-754 fcmp une handling; parity tests pass"
  ptm done LOW-40 --file-ref internal/export/export.ts --resolution "Exporters landed in export.ts"
  ptm done LOW-50 LOW-51 LOW-52 --resolution "Covered by the parser rewrite"
  ptm done --title "Fix README install path" --resolution "Corrected the path" --file-ref README.md`,
		Args: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(title) != "" {
				if len(args) > 0 {
					return model.NewAppError(model.ErrCodeValidation, "pass task ids or --title, not both", "--title records already-finished work as a new, already-done task.")
				}
				return nil
			}
			if parent != "" {
				return model.NewAppError(model.ErrCodeValidation, "--parent only applies with --title", "")
			}
			return cobra.MinimumNArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			var results []model.CompleteResult
			if strings.TrimSpace(title) != "" {
				projKey, err := a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
				res, err := st.LogCompletedTask(cmd.Context(), store.CreateTaskInput{ProjectKey: projKey, ParentRef: parent,
					Title: title, FileRefs: fileRefs, ActorRole: role, ActorName: name}, resolution)
				if err != nil {
					return err
				}
				results = append(results, res)
				return a.printDoneResults(results)
			}
			projKey := a.optionalProjectKey(cmd.Context())
			err = st.RunInTx(cmd.Context(), func(ctx context.Context) error {
				for _, id := range args {
					if cmd.Flags().Changed("file-ref") {
						refs := fileRefs
						if _, err := st.UpdateTask(ctx, projKey, id, store.UpdateTaskInput{FileRefs: &refs, ActorRole: role, ActorName: name}); err != nil {
							return err
						}
					}
					res, err := st.CompleteTask(ctx, projKey, id, resolution, byUser, completeChildren, ackStale, role, name)
					if err != nil {
						if len(args) > 1 {
							return fmt.Errorf("%s: %w (nothing was completed)", id, err)
						}
						return err
					}
					results = append(results, res)
				}
				return nil
			})
			if err != nil {
				return err
			}
			return a.printDoneResults(results)
		},
	}
	cmd.Flags().StringVar(&resolution, "resolution", "", "Summary of outcome, implementation, or decision")
	cmd.Flags().BoolVar(&byUser, "by-user", false, "Confirm completion on behalf of the user (required for for:user tasks)")
	cmd.Flags().BoolVar(&completeChildren, "complete-children", false, "Also mark all open descendant subtasks done")
	cmd.Flags().BoolVar(&ackStale, "ack-stale", false, "Allow completing even if marked needs_update")
	cmd.Flags().StringArrayVar(&fileRefs, "file-ref", nil, "Replace the task's file references before completing (repeatable)")
	cmd.Flags().StringVar(&title, "title", "", "Record work already finished without a task: create a task with this title, already done (needs --resolution)")
	cmd.Flags().StringVar(&parent, "parent", "", "With --title: parent task for the logged work")
	return cmd
}

func (a *App) printDoneResults(results []model.CompleteResult) error {
	if a.JSONOutput {
		if len(results) == 1 {
			return a.printJSON(results[0])
		}
		return a.printJSON(results)
	}
	for _, res := range results {
		if a.Quiet {
			fmt.Fprintln(a.Out, res.Task.Key)
			continue
		}
		fmt.Fprintf(a.Out, "Completed %s: %s\n", res.Task.Key, res.Task.Title)
		if len(res.AutoCompleted) > 0 {
			fmt.Fprintf(a.Out, "Auto-completed parents: %s\n", strings.Join(res.AutoCompleted, ", "))
		}
		if len(res.FlaggedStale) > 0 {
			fmt.Fprintf(a.Out, "Flagged needs_update by completion rules: %s\n", strings.Join(res.FlaggedStale, ", "))
		}
		if len(res.NewlyUnblocked) > 0 {
			var keys []string
			for _, u := range res.NewlyUnblocked {
				keys = append(keys, fmt.Sprintf("%s (%s)", u.Key, u.Title))
			}
			fmt.Fprintf(a.Out, "Newly unblocked: %s\n", strings.Join(keys, "; "))
		}
		if len(res.MissingFileRefs) > 0 {
			fmt.Fprintf(a.Out, "Warning: listed file refs not found in the project folder: %s (pass --file-ref to record where the work landed)\n", strings.Join(res.MissingFileRefs, ", "))
		}
		if len(res.PossiblyStale) > 0 {
			var keys []string
			for _, r := range res.PossiblyStale {
				keys = append(keys, fmt.Sprintf("%s (%s)", r.Key, r.Title))
			}
			fmt.Fprintf(a.Out, "Possibly stale (open tasks touching the same files): %s\n", strings.Join(keys, "; "))
		}
		if len(res.PossiblyStaleDirs) > 0 {
			var keys []string
			for _, r := range res.PossiblyStaleDirs {
				keys = append(keys, fmt.Sprintf("%s (%s)", r.Key, r.Title))
			}
			fmt.Fprintf(a.Out, "Possibly stale (broad directory overlap): %s\n", strings.Join(keys, "; "))
		}
	}
	return nil
}

func (a *App) newResolveCmd() *cobra.Command {
	var resolution string
	var byUser, ackStale bool
	cmd := &cobra.Command{
		Use:     "resolve <id> --resolution \"...\"",
		Short:   "Record the user's answer/completion for a decision or user task",
		Long:    "Convenience command for agents and humans to record a decision or user task outcome, mark it done, and surface newly unblocked tasks.",
		Example: `  ptm resolve LOW-12 --by-user --resolution "Use 1:1 OS threads with structured scope"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(resolution) == "" {
				return model.NewAppError(model.ErrCodeValidation, "--resolution is required", "Pass --resolution \"...\" with the user's decision or outcome.")
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			// `resolve` requires --by-user or --actor user for for:user tasks.
			res, err := st.CompleteTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], resolution, byUser, false, ackStale, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Task.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Resolved %s: %s\n", res.Task.Key, res.Task.Resolution)
			if len(res.AutoCompleted) > 0 {
				fmt.Fprintf(a.Out, "Auto-completed parents: %s\n", strings.Join(res.AutoCompleted, ", "))
			}
			if len(res.FlaggedStale) > 0 {
				fmt.Fprintf(a.Out, "Flagged needs_update by completion rules: %s\n", strings.Join(res.FlaggedStale, ", "))
			}
			if len(res.NewlyUnblocked) > 0 {
				var keys []string
				for _, u := range res.NewlyUnblocked {
					keys = append(keys, fmt.Sprintf("%s (%s)", u.Key, u.Title))
				}
				fmt.Fprintf(a.Out, "Newly unblocked: %s\n", strings.Join(keys, "; "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&resolution, "resolution", "", "Recorded answer/decision/outcome (required)")
	cmd.Flags().BoolVar(&byUser, "by-user", false, "Confirm resolution as provided by the user (required for for:user tasks unless --actor user)")
	cmd.Flags().BoolVar(&ackStale, "ack-stale", false, "Allow resolving even if marked needs_update")
	return cmd
}

func (a *App) newBlockCmd() *cobra.Command {
	var reason, reviewAfter, waitDate, waitPR, waitRun string
	cmd := &cobra.Command{
		Use:   "block <id> [--reason \"...\"] [--wait-date YYYY-MM-DD | --wait-pr <num> | --wait-run <id>]",
		Short: "Mark a task externally blocked (optionally with a self-clearing wait)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var waitKind model.WaitKind
			var waitTarget string
			waitCount := 0
			if strings.TrimSpace(waitDate) != "" {
				waitKind, waitTarget = model.WaitDate, waitDate
				waitCount++
			}
			if strings.TrimSpace(waitPR) != "" {
				waitKind, waitTarget = model.WaitGHPR, waitPR
				waitCount++
			}
			if strings.TrimSpace(waitRun) != "" {
				waitKind, waitTarget = model.WaitGHRun, waitRun
				waitCount++
			}
			if waitCount > 1 {
				return model.NewAppError(model.ErrCodeValidation, "pass at most one of --wait-date, --wait-pr, or --wait-run", "")
			}
			if strings.TrimSpace(reason) == "" && waitCount == 0 {
				return model.NewAppError(model.ErrCodeValidation, "required flag(s) \"reason\" not set", "Pass --reason \"...\" or one of --wait-date, --wait-pr, --wait-run.")
			}

			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			t, err := st.BlockTaskWithOptions(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], store.BlockOptions{
				Reason:      reason,
				ReviewAfter: reviewAfter,
				WaitKind:    waitKind,
				WaitTarget:  waitTarget,
			}, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Blocked %s: %s\n", t.Key, t.BlockedReason)
			if t.WaitKind != "" {
				fmt.Fprintf(a.Out, "Wait: %s (%s)\n", t.WaitKind, t.WaitTarget)
			}
			if t.ReviewAfter != "" {
				fmt.Fprintf(a.Out, "Review after: %s\n", t.ReviewAfter)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Reason for external blocker (required unless a --wait-* flag is set)")
	cmd.Flags().StringVar(&reviewAfter, "review-after", "", "Date (YYYY-MM-DD) after which the block shows up in `ptm next` as due for review")
	cmd.Flags().StringVar(&waitDate, "wait-date", "", "Self-clear wait once date (YYYY-MM-DD) is reached")
	cmd.Flags().StringVar(&waitPR, "wait-pr", "", "Self-clear wait once GitHub PR (<num> or owner/repo#<num>) is merged")
	cmd.Flags().StringVar(&waitRun, "wait-run", "", "Self-clear wait once GitHub Actions run (<id> or owner/repo#<id>) passes")
	return cmd
}

func (a *App) newUnblockCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unblock <id>",
		Short: "Clear an external block on a task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			t, err := st.UnblockTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Unblocked %s (status: %s)\n", t.Key, t.Status)
			return nil
		},
	}
}

func (a *App) newCancelCmd() *cobra.Command {
	var reason string
	var flagDeps bool
	cmd := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel a task (and its open subtasks)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			t, impacted, err := st.CancelTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], reason, flagDeps, role, name)
			if err != nil {
				return err
			}
			var warnings []string
			if len(impacted) > 0 && !flagDeps {
				var keys []string
				for _, imp := range impacted {
					keys = append(keys, imp.Key)
				}
				warnings = append(warnings, fmt.Sprintf("Downstream tasks depend on cancelled %s: %s", t.Key, strings.Join(keys, ", ")))
			}
			if a.JSONOutput {
				if impacted == nil {
					impacted = []model.TaskRef{}
				}
				return a.printJSON(map[string]any{
					"task":                t,
					"impacted_dependents": impacted,
				}, warnings...)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Cancelled %s\n", t.Key)
			for _, w := range warnings {
				fmt.Fprintf(a.Out, "Warning: %s\n", w)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Cancellation reason")
	cmd.Flags().BoolVar(&flagDeps, "flag-dependents", false, "Mark downstream dependents as needs_update")
	return cmd
}

func (a *App) newReopenCmd() *cobra.Command {
	var flagDeps bool
	cmd := &cobra.Command{
		Use:   "reopen <id>",
		Short: "Reopen a done or cancelled task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			t, dependents, err := st.ReopenTaskWithOptions(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0],
				store.ReopenOptions{FlagDependents: flagDeps}, role, name)
			if err != nil {
				return err
			}
			var warnings []string
			if w := store.ReopenWarning(t.Key, dependents); w != "" && !flagDeps {
				warnings = append(warnings, w)
			}
			if a.JSONOutput {
				return a.printJSON(t, warnings...)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Reopened %s\n", t.Key)
			for _, w := range warnings {
				fmt.Fprintf(a.Out, "Warning: %s\n", w)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&flagDeps, "flag-dependents", false, "Mark the tasks that depend on it, finished ones too, as needs_update")
	return cmd
}

func (a *App) newReleaseCmd() *cobra.Command {
	var agent, reason string
	cmd := &cobra.Command{
		Use:   "release <id>",
		Short: "Hand a task you started back to todo, unclaimed",
		Long:  "Moves an in_progress task back to todo and drops its claim. An agent can release only a task it holds; the user (--actor user) can release any.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			ctx := store.WithAgent(cmd.Context(), agent)
			t, err := st.ReleaseTask(ctx, a.optionalProjectKey(cmd.Context()), args[0], reason, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(t)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, t.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Released %s\n", t.Key)
			return nil
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "", "Agent name that holds the task")
	cmd.Flags().StringVar(&reason, "reason", "", "Why the task is handed back")
	return cmd
}

func (a *App) newDeleteCmd() *cobra.Command {
	var cascade, force bool
	cmd := &cobra.Command{
		Use:     "delete <id>",
		Aliases: []string{"rm"},
		Short:   "Permanently delete a task",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			res, err := st.DeleteTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], cascade, force, role, name)
			if err != nil {
				return err
			}
			var warnings []string
			if len(res.ImpactedDependents) > 0 {
				keys := make([]string, 0, len(res.ImpactedDependents))
				for _, imp := range res.ImpactedDependents {
					keys = append(keys, imp.Key)
				}
				warnings = append(warnings, fmt.Sprintf("These tasks depended on %s and lost that dependency (they may now be ready): %s", res.Deleted, strings.Join(keys, ", ")))
			}
			if a.JSONOutput {
				return a.printJSON(res, warnings...)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Deleted)
				return nil
			}
			fmt.Fprintf(a.Out, "Deleted %s\n", res.Deleted)
			if n := len(res.RemovedSubtasks); n > 0 {
				fmt.Fprintf(a.Out, "Also deleted %d subtask(s): %s\n", n, strings.Join(res.RemovedSubtasks, ", "))
			}
			for _, w := range warnings {
				fmt.Fprintf(a.Out, "Warning: %s\n", w)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&cascade, "cascade", false, "Delete task along with all child subtasks")
	cmd.Flags().BoolVar(&force, "force", false, "Delete even if open tasks depend on it (required for agents; they lose the dependency)")
	return cmd
}

func (a *App) newCommentCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "comment <id> \"<body>\"",
		Short:   "Add a comment to a task",
		Example: `  ptm comment LOW-42 "Verified C11 parity; waiting on LLVM test run"`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			c, err := st.AddComment(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], args[1], role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(c)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, c.TaskKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Comment added to %s (#%d)\n", c.TaskKey, c.ID)
			return nil
		},
	}
}

func (a *App) newRollupCmd() *cobra.Command {
	var summary string
	cmd := &cobra.Command{
		Use:   "rollup <id> [--summary \"...\"]",
		Short: "Roll up a finished parent task's subtasks into its resolution and hide them from default listings",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			res, err := st.RollupTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], summary, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Task.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Rolled up %d subtask(s) into %s\n", res.RolledUpCount, res.Task.Key)
			return nil
		},
	}
	cmd.Flags().StringVar(&summary, "summary", "", "Optional custom summary to replace/set on the parent resolution")
	return cmd
}
