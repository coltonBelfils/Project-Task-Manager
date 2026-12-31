package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

func mergeProps(dst map[string]any, src map[string]any) map[string]any {
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// batchDecisionWarnings checks each decision or question of a batch, naming it by its key in
// created (the tasks, in input order).
func batchDecisionWarnings(items []batchAddTask, created []itemSummary) []string {
	var out []string
	for i, it := range items {
		if !isUserDecisionKind(it.Kind) {
			continue
		}
		if w := bundledDecisionWarning(created[i].Key, it.Title, it.Description); w != "" {
			out = append(out, w)
		}
	}
	return out
}

type refRemoval struct {
	To           string `json:"to"`
	RelationType string `json:"relation_type"`
}

// staleWhenItem is one entry of ptm_update's stale_when list.
type staleWhenItem struct {
	Task              string `json:"task"`
	Reason            string `json:"reason"`
	IncludeDone       bool   `json:"include_done"`
	CascadeDependents bool   `json:"cascade_dependents"`
	Remove            bool   `json:"remove"`
}

// coreUpdateItem is one ptm_update change set: field edits plus structural changes and actions.
type coreUpdateItem struct {
	updateArgs
	Parent            *string         `json:"parent"`
	AddDeps           []string        `json:"add_deps"`
	RemoveDeps        []string        `json:"remove_deps"`
	RemoveRefs        []refRemoval    `json:"remove_refs"`
	Action            string          `json:"action"`
	Reason            string          `json:"reason"`
	WaitKind          string          `json:"wait_kind"`
	WaitTarget        string          `json:"wait_target"`
	FlagDependents    bool            `json:"flag_dependents"`
	FlagStale         string          `json:"flag_stale"`
	IncludeDone       bool            `json:"include_done"`
	CascadeDependents bool            `json:"cascade_dependents"`
	ClearStale        bool            `json:"clear_stale"`
	ClearRecursive    bool            `json:"clear_recursive"`
	ForceAll          bool            `json:"force_all"`
	Comment           string          `json:"comment"`
	ToProject         string          `json:"to_project"`
	StaleWhen         []staleWhenItem `json:"stale_when"`
	Evidence          *struct {
		Command string   `json:"command"`
		Output  string   `json:"output"`
		Files   []string `json:"files"`
	} `json:"evidence"`
}

func (it coreUpdateItem) hasFieldEdits() bool {
	a := it.updateArgs
	return a.Title != nil || a.Description != nil || a.AcceptanceCriteria != nil || a.Kind != nil ||
		a.OwnerRole != nil || a.Priority != nil || a.Difficulty != nil || a.FileRefs != nil || a.VerifyCmds != nil || a.FileScopePolicy != nil || a.Tags != nil ||
		len(a.Refs) > 0 || (a.Resolution != nil && it.Action != "rollup") || a.ClearUpdate ||
		(a.ReviewAfter != nil && it.Action != "block")
}

func coreUpdateItemProps() map[string]any {
	props := updateToolProps()
	for _, f := range []string{"project", "cwd", "verbose"} {
		delete(props, f)
	}
	return mergeProps(props, map[string]any{
		"parent":      strProp("Move the task under this parent; \"none\" makes it top-level."),
		"to_project":  strProp("Move the task and its subtasks to this project (new keys; links are kept). parent then names a task there."),
		"add_deps":    strArrayProp("Add prerequisites: this task waits until each of these is done."),
		"remove_deps": strArrayProp("Remove prerequisites."),
		"remove_refs": map[string]any{
			"type":        "array",
			"description": "Remove references ({to, relation_type?}).",
			"items": objSchema(map[string]any{
				"to":            strProp("Target task key."),
				"relation_type": strProp("Reference type.", "related", "see_also", "supersedes", "informed_by", "duplicates", "discovered_from"),
			}, "to"),
		},
		"action": strProp("block (needs reason or wait_kind+wait_target), release (give back a task you started), escalate (needs a stronger model; give reason, evidence, difficulty), rollup (fold a done parent's subtasks into its resolution).", "block", "unblock", "cancel", "reopen", "release", "escalate", "rollup"),
		"reason": strProp("Reason for block, cancel, release or escalate."),
		"evidence": objSchema(map[string]any{
			"command": strProp("The failing command."),
			"output":  strProp("Its output; the first 4 KiB are kept."),
			"files":   strArrayProp("Files outside file_refs that the task needs."),
		}),
		"wait_kind":          strProp("With action:\"block\": self-clearing wait type.", "date", "gh_pr", "gh_run"),
		"wait_target":        strProp("With wait_kind: YYYY-MM-DD, or a PR number or workflow run id (or owner/repo#number)."),
		"flag_dependents":    boolProp("On cancel, reopen: flag dependents."),
		"flag_stale":         strProp("Flag this task and its open subtasks needs_update, with this reason (what changed)."),
		"include_done":       boolProp("With flag_stale: also flag done subtasks."),
		"cascade_dependents": boolProp("With flag_stale: also flag tasks that depend on this subtree."),
		"clear_stale":        boolProp("Clear needs_update after you refreshed the task."),
		"clear_recursive":    boolProp("With clear_stale: also clear subtasks flagged from here or above."),
		"force_all":          boolProp("With clear_recursive: also clear subtasks flagged on their own."),
		"comment":            strProp("Add a comment."),
		"stale_when": map[string]any{
			"type":        "array",
			"description": "Flag this task needs_update when another task is done; remove:true deletes the rule.",
			"items": objSchema(map[string]any{
				"task":               strProp("Task whose completion triggers the flag."),
				"reason":             strProp("Why this plan will be out of date."),
				"include_done":       boolProp("Also flag tasks already done."),
				"cascade_dependents": boolProp("Also flag tasks that depend on this one."),
				"remove":             boolProp("Delete the rule."),
			}, "task"),
		},
	})
}

// applyUpdateItem performs one change set inside the caller's transaction and returns the
// task's canonical key plus warnings worth showing the agent.
func (s *Server) applyUpdateItem(ctx context.Context, projKey string, it coreUpdateItem) (string, []string, error) {
	role, name := s.opts.ActorRole, s.opts.ActorName
	if strings.TrimSpace(it.Task) == "" {
		return "", nil, model.NewAppError(model.ErrCodeValidation, "task is required", "")
	}
	_, key, err := s.store.ResolveTaskRef(ctx, projKey, it.Task)
	if err != nil {
		return "", nil, err
	}
	switch it.Action {
	case "", "block", "unblock", "cancel", "reopen", "release", "escalate", "rollup":
	default:
		return "", nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", it.Action), "Use block, unblock, cancel, reopen, release, escalate or rollup.")
	}
	if it.Evidence != nil && it.Action != "escalate" {
		return "", nil, model.NewAppError(model.ErrCodeValidation, `evidence only applies to action "escalate"`, "")
	}
	if it.ExpectedVersion != nil {
		// Once, before anything below bumps the version (PTM-900).
		if err := s.store.CheckTaskVersion(ctx, projKey, key, *it.ExpectedVersion); err != nil {
			return "", nil, err
		}
		it.ExpectedVersion = nil
	}
	did := false
	var warnings []string

	switch it.Action {
	case "reopen":
		_, dependents, err := s.store.ReopenTaskWithOptions(ctx, projKey, key, store.ReopenOptions{FlagDependents: it.FlagDependents}, role, name)
		if err != nil {
			return "", nil, err
		}
		if w := store.ReopenWarning(key, dependents); w != "" && !it.FlagDependents {
			warnings = append(warnings, w+" Check them, or flag them with ptm_update {flag_stale, include_done: true}.")
		}
		did = true
	case "unblock":
		if _, err := s.store.UnblockTask(ctx, projKey, key, role, name); err != nil {
			return "", nil, err
		}
		did = true
	case "release":
		if _, err := s.store.ReleaseTask(ctx, projKey, key, it.Reason, role, name); err != nil {
			return "", nil, err
		}
		did = true
	case "escalate":
		in := store.EscalationInput{Reason: it.Reason}
		if it.Difficulty != nil {
			d, err := model.NormalizeDifficulty(*it.Difficulty)
			if err != nil {
				return "", nil, model.NewAppError(model.ErrCodeValidation, err.Error(), "")
			}
			// Applied by EscalateTask, after the attempt has recorded the old difficulty.
			in.Difficulty, it.Difficulty = d, nil
		}
		if e := it.Evidence; e != nil {
			in.Command, in.Output, in.Files = e.Command, e.Output, e.Files
		}
		if _, err := s.store.EscalateTask(ctx, projKey, key, in, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	if it.hasFieldEdits() {
		upd, err := s.updateInput(it.updateArgs)
		if err != nil {
			return "", nil, err
		}
		if it.Action == "block" {
			upd.ReviewAfter = nil
		}
		if _, err := s.store.UpdateTask(ctx, projKey, key, upd); err != nil {
			return "", nil, err
		}
		did = true
	}
	if strings.TrimSpace(it.ToProject) != "" {
		parent := ""
		if it.Parent != nil {
			parent = *it.Parent
		}
		res, err := s.store.MoveTaskToProject(ctx, projKey, key, it.ToProject, parent, role, name)
		if err != nil {
			return "", nil, err
		}
		for from, to := range res.Keys {
			warnings = append(warnings, fmt.Sprintf("%s is now %s", from, to))
		}
		sort.Strings(warnings)
		key, did = res.Keys[key], true
	} else if it.Parent != nil {
		if _, err := s.store.MoveTask(ctx, projKey, key, *it.Parent, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	for _, d := range it.AddDeps {
		if _, _, err := s.store.AddDependency(ctx, projKey, key, d, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	for _, d := range it.RemoveDeps {
		if _, _, err := s.store.RemoveDependency(ctx, projKey, key, d, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	for _, r := range it.RemoveRefs {
		if _, _, err := s.store.RemoveReference(ctx, projKey, key, r.To, model.RelationType(r.RelationType), role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	switch it.Action {
	case "block":
		opts := store.BlockOptions{
			Reason:     it.Reason,
			WaitKind:   model.WaitKind(it.WaitKind),
			WaitTarget: it.WaitTarget,
		}
		if it.ReviewAfter != nil {
			opts.ReviewAfter = *it.ReviewAfter
		}
		if strings.TrimSpace(opts.Reason) == "" && strings.TrimSpace(string(opts.WaitKind)) == "" {
			return "", nil, model.NewAppError(model.ErrCodeValidation, "block needs a reason", "Say what it is waiting on, or set wait_kind + wait_target.")
		}
		if _, err := s.store.BlockTaskWithOptions(ctx, projKey, key, opts, role, name); err != nil {
			return "", nil, err
		}
		if w := s.ghWaitWarning(key, opts.WaitKind); w != "" {
			warnings = append(warnings, w)
		}
		did = true
	case "cancel":
		_, impacted, err := s.store.CancelTask(ctx, projKey, key, it.Reason, it.FlagDependents, role, name)
		if err != nil {
			return "", nil, err
		}
		if len(impacted) > 0 && !it.FlagDependents {
			var keys []string
			for _, r := range impacted {
				keys = append(keys, r.Key)
			}
			warnings = append(warnings, fmt.Sprintf("%s still blocks %s: a cancelled prerequisite never counts as done. Remove those dependencies or reopen %s.",
				key, strings.Join(keys, ", "), key))
		}
		did = true
	case "rollup":
		summary := ""
		if it.Resolution != nil {
			summary = *it.Resolution
		}
		if _, err := s.store.RollupTask(ctx, projKey, key, summary, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	if strings.TrimSpace(it.FlagStale) != "" {
		if _, err := s.store.FlagNeedsUpdate(ctx, projKey, key, it.FlagStale, it.IncludeDone, it.CascadeDependents, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	if it.ClearStale {
		if _, err := s.store.ClearNeedsUpdate(ctx, projKey, key, it.ClearRecursive, it.ForceAll, "", role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	for _, r := range it.StaleWhen {
		var err error
		if r.Remove {
			_, _, err = s.store.RemoveInvalidationRule(ctx, projKey, key, r.Task, role, name)
		} else {
			_, err = s.store.AddInvalidationRule(ctx, projKey, key, store.RuleInput{
				WhenRef: r.Task, Reason: r.Reason, IncludeDone: r.IncludeDone, CascadeDependents: r.CascadeDependents,
			}, role, name)
		}
		if err != nil {
			return "", nil, err
		}
		did = true
	}
	if strings.TrimSpace(it.Comment) != "" {
		if _, err := s.store.AddComment(ctx, projKey, key, it.Comment, role, name); err != nil {
			return "", nil, err
		}
		did = true
	}
	if it.Telemetry != nil {
		tel := *it.Telemetry
		if it.Action == "release" && tel.Escalated != nil && *tel.Escalated && strings.TrimSpace(tel.EscalationReason) == "" && strings.TrimSpace(it.Reason) != "" {
			tel.EscalationReason = it.Reason
		}
		telProj := projKey
		if strings.TrimSpace(it.ToProject) != "" {
			telProj = ""
		}
		if _, err := s.store.RecordTaskTelemetry(ctx, telProj, key, tel); err != nil {
			return "", nil, err
		}
		did = true
	}
	if !did {
		return "", nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("nothing to change on %s", key),
			"Pass fields to edit, parent, add_deps/remove_deps, refs/remove_refs, action, flag_stale, clear_stale, stale_when, comment or telemetry.")
	}
	return key, warnings, nil
}

func (c *toolCatalog) addCoreWriteTools() {
	c.addAddTool()
	c.addAskTool()
	c.addStartTool()
	c.addDoneTool()
	c.addUpdateTool()
	c.addNoteTool()
	c.addResolveTool()
	c.addDeleteTool()
}

// addAddTool adds ptm_add.
func (c *toolCatalog) addAddTool() {
	// ptm_add: one task, a batch with @tmp_id wiring, or a split of an existing task.
	addProps := addToolProps()
	addProps["tasks"] = batchTasksProp()
	addProps["split"] = strProp("Break this existing task into the given tasks (they become its subtasks).")
	addProps["chain"] = boolProp("With split: make each subtask depend on the previous one.")
	addDef := Tool{
		Name:        "ptm_add",
		Description: "Plan work. Log every task the user gives you before you start it, as atomic tasks with acceptance_criteria, file_refs and relationships, not a placeholder. Pass one task's fields, tasks:[…] (tmp_id and @tmp_id link them, atomically), or split:\"KEY\" with tasks. Keep distant work coarse. Questions for the user go to ptm_ask.",
		InputSchema: objSchema(addProps),
		Annotations: writeHints(false),
	}
	c.add(addDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		m, err := argMap(raw, addDef)
		if err != nil {
			return nil, err
		}
		var in struct {
			addArgs
			Tasks json.RawMessage `json:"tasks"`
			Split string          `json:"split"`
			Chain bool            `json:"chain"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		_, hasTasks := m["tasks"]
		switch {
		case strings.TrimSpace(in.Split) != "":
			if !hasTasks {
				return nil, model.NewAppError(model.ErrCodeValidation, "split needs tasks", "Pass tasks: [{\"title\": \"Step A\"}, {\"title\": \"Step B\"}].")
			}
			args := splitArgs{Task: in.Split, Chain: in.Chain, Project: in.Project, CWD: in.CWD, Verbose: in.Verbose}
			if _, ok := m["owner_role"]; ok {
				args.OwnerRole = &in.OwnerRole
			}
			if err := decodeArgs(in.Tasks, &args.Subtasks); err != nil {
				return nil, err
			}
			return s.splitTask(ctx, args)
		case hasTasks:
			if _, ok := m["title"]; ok {
				return nil, model.NewAppError(model.ErrCodeValidation, "pass either title (one task) or tasks (several), not both", "")
			}
			args := batchAddArgs{Project: in.Project, CWD: in.CWD, Verbose: in.Verbose}
			if err := decodeArgs(in.Tasks, &args.Tasks); err != nil {
				return nil, err
			}
			res, err := s.batchAdd(ctx, args)
			if err != nil {
				return nil, err
			}
			res.Warnings = slices.Concat(res.Warnings, batchDecisionWarnings(args.Tasks, res.Tasks), batchReadinessWarnings(args.Tasks, res.Tasks))
			return res, nil
		default:
			if _, ok := m["chain"]; ok {
				return nil, model.NewAppError(model.ErrCodeValidation, "chain only applies with split", "")
			}
			res, err := s.addTask(ctx, in.addArgs)
			if err != nil {
				return nil, err
			}
			warning := ""
			if isUserDecisionKind(in.Kind) {
				warning = bundledDecisionWarning(res.Key, in.Title, in.Description)
			} else {
				warning = readinessWarning(res.Key, in.readinessInput())
			}
			if warning != "" {
				res.Warnings = append(res.Warnings, warning)
			}
			return res, nil
		}
	})
}

// addAskTool adds ptm_ask.
func (c *toolCatalog) addAskTool() {
	// ptm_ask: a decision or question for the user, wired to the work that waits on it.
	askDef := Tool{
		Name:        "ptm_ask",
		Description: "Ask the user to decide something: creates a for:user decision and makes the tasks in blocks wait on it. Then tell the user in the conversation, and record their answer with ptm_resolve (by_user: true). Never answer it yourself. One question per call.",
		InputSchema: objSchema(map[string]any{
			"question": strProp("The question, phrased for the user (becomes the title)."),
			"context":  strProp("What the user needs to know to answer: background, trade-offs, your recommendation."),
			"options":  strArrayProp("Concrete choices, if any (shown numbered)."),
			"blocks":   strArrayProp("Tasks that must wait for the answer."),
			"kind":     strProp("decision (default) or question.", "decision", "question"),
			"parent":   strProp("Optional parent task."),
			"priority": intProp("Priority: 0 (critical) … 3 (low); default 2.", intPtr(0), intPtr(3)),
			"project":  projectProp(),
			"cwd":      cwdProp(),
			"verbose":  verboseProp(),
		}, "question"),
		Annotations: writeHints(false),
	}
	c.add(askDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Question string   `json:"question"`
			Context  string   `json:"context"`
			Options  []string `json:"options"`
			Blocks   []string `json:"blocks"`
			Kind     string   `json:"kind"`
			Parent   string   `json:"parent"`
			Priority *int     `json:"priority"`
			Project  string   `json:"project"`
			CWD      string   `json:"cwd"`
			Verbose  bool     `json:"verbose"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Question) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "question is required", "")
		}
		kind := model.KindDecision
		if in.Kind == "question" {
			kind = model.KindQuestion
		} else if in.Kind != "" && in.Kind != "decision" {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid kind %q", in.Kind), "Use decision or question.")
		}
		var desc strings.Builder
		desc.WriteString(strings.TrimSpace(in.Context))
		if len(in.Options) > 0 {
			if desc.Len() > 0 {
				desc.WriteString("\n\n")
			}
			desc.WriteString("Options:")
			for i, o := range in.Options {
				fmt.Fprintf(&desc, "\n%d) %s", i+1, strings.TrimSpace(o))
			}
		}
		if desc.Len() == 0 {
			return nil, model.NewAppError(model.ErrCodeValidation, "give the user context or options",
				"A bare question is hard to answer: say why it matters and what the choices are.")
		}
		projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
		create := store.CreateTaskInput{
			ProjectKey: projKey, ParentRef: in.Parent, Title: strings.TrimSpace(in.Question), Description: desc.String(),
			Kind: kind, OwnerRole: model.OwnerUser, ActorRole: s.opts.ActorRole, ActorName: s.opts.ActorName,
		}
		if in.Priority != nil {
			p := model.Priority(*in.Priority)
			create.Priority = &p
		}
		return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
			var t model.Task
			err := s.store.RunInTx(ctx, func(ctx context.Context) error {
				var err error
				if t, err = s.store.CreateTask(ctx, create); err != nil {
					return err
				}
				for _, b := range in.Blocks {
					if _, _, err := s.store.AddDependency(ctx, projKey, b, t.Key, s.opts.ActorRole, s.opts.ActorName); err != nil {
						return fmt.Errorf("blocks %s: %w", b, err)
					}
				}
				return nil
			})
			if err != nil {
				return writeOutcome{}, err
			}
			if d, err := s.store.GetTask(ctx, projKey, t.Key); err == nil {
				t = d.Task
			}
			var warnings []string
			if w := bundledDecisionWarning(t.Key, in.Question, in.Context); w != "" {
				warnings = append(warnings, w)
			}
			return writeOutcome{task: t, warnings: warnings}, nil
		})
	})
}

// addStartTool adds ptm_start.
func (c *toolCatalog) addStartTool() {
	// ptm_start: claim a task and get everything needed to work on it.
	startProps := startToolProps()
	startProps["brief"] = boolProp("Reply without the context.")
	startProps["compact"] = boolProp("A shorter dossier: the task in full, resolutions and comments trimmed, only the notes that share a file or tag with it.")
	startProps["include_notes"] = boolProp("Notes in full (default true). Pass false, for titles only, once you have read them.")
	startProps["take_over"] = boolProp("Take a task another agent holds: only if that agent is gone (the refusal says so) or the user told you to.")
	startDef := Tool{
		Name:        "ptm_start",
		Description: "Claim a ready task and get its context: ancestors, prerequisite resolutions, dependents, comments, relevant notes, and agents working in the same files (overlaps). Refuses held, for:user, blocked, parent and needs_update tasks.",
		InputSchema: objSchema(startProps, "task"),
		Annotations: writeHints(true),
	}
	c.add(startDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			startArgs
			Brief        bool  `json:"brief"`
			Compact      bool  `json:"compact"`
			IncludeNotes *bool `json:"include_notes"`
			TakeOver     bool  `json:"take_over"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if in.TakeOver {
			ctx = store.WithTakeOver(ctx)
		}
		ctx, joined := s.joinForStart(ctx, in.startArgs)
		started, err := s.startTask(ctx, in.startArgs)
		if err != nil {
			if joined != "" {
				_ = s.store.LeaveTeam(ctx, joined) // the name was only for this claim
			}
			return nil, err
		}
		out := &startReply{writeReply: *started, startTeam: s.teamForStart(ctx, started.Key, in.Brief)}
		out.nameAgent(joined)
		if in.Brief {
			return out, nil
		}
		d, err := s.taskContext(ctx, taskArgs{Task: started.Key, Project: in.Project, CWD: in.CWD})
		if err != nil {
			return nil, err
		}
		includeNotes := in.IncludeNotes == nil || *in.IncludeNotes
		switch {
		case in.Compact:
			out.Context = compactContext(d, includeNotes, s.noteSeer(ctx))
		default:
			out.Context = shapeContext(d, includeNotes, s.noteSeer(ctx))
		}
		return out, nil
	})
}

// addDoneTool adds ptm_done.
func (c *toolCatalog) addDoneTool() {
	// ptm_done: complete one or many tasks, or log ad-hoc work in one call.
	doneProps := doneToolProps()
	doneProps["items"] = batchDoneItemsProp()
	doneProps["title"] = strProp("Instead of task: log work already finished (needs resolution).")
	doneProps["parent"] = strProp("With title: parent task for the logged work.")
	doneProps["kind"] = strProp("With title: task kind (default task).", "task", "bug", "chore")
	doneProps["tags"] = strArrayProp("With title: tags.")
	doneProps["description"] = strProp("With title: optional longer description.")
	doneDef := Tool{
		Name:        "ptm_done",
		Description: "Finish work: task, items (several, atomically) or title (done but never logged). The resolution is what later sessions rely on: what changed, where, how verified. Pass the file_refs you changed.",
		InputSchema: objSchema(doneProps),
		Annotations: writeHints(false),
	}
	c.add(doneDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		m, err := argMap(raw, doneDef)
		if err != nil {
			return nil, err
		}
		_, hasItems := m["items"]
		hasTask := rawString(m, "task") != ""
		hasTitle := rawString(m, "title") != ""
		if (hasItems && (hasTask || hasTitle)) || (hasTask && hasTitle) {
			return nil, model.NewAppError(model.ErrCodeValidation, "pass exactly one of task, items or title", "")
		}
		switch {
		case hasItems, hasTask:
			var in struct {
				doneArgs
				Items json.RawMessage `json:"items"`
				// Fields that apply only with title; ignored here, as before.
				Parent      json.RawMessage `json:"parent"`
				Kind        json.RawMessage `json:"kind"`
				Tags        json.RawMessage `json:"tags"`
				Description json.RawMessage `json:"description"`
			}
			if err := decodeArgs(raw, &in); err != nil {
				return nil, err
			}
			if !hasItems {
				return s.doneTask(ctx, in.doneArgs, s.opts.ActorName)
			}
			args := batchDoneArgs{Project: in.Project, CWD: in.CWD, Verbose: in.Verbose}
			if err := decodeArgs(in.Items, &args.Items); err != nil {
				return nil, err
			}
			return s.batchDone(ctx, args)
		case hasTitle:
			var in struct {
				Title       string                `json:"title"`
				Resolution  string                `json:"resolution"`
				Parent      string                `json:"parent"`
				Kind        string                `json:"kind"`
				Tags        []string              `json:"tags"`
				Description string                `json:"description"`
				FileRefs    *[]string             `json:"file_refs"`
				Telemetry   *model.TelemetryInput `json:"telemetry"`
				Project     string                `json:"project"`
				CWD         string                `json:"cwd"`
				Verbose     bool                  `json:"verbose"`
			}
			for _, k := range []string{"by_user", "complete_children", "ack_stale"} {
				if _, ok := m[k]; ok {
					return nil, model.NewAppError(model.ErrCodeValidation, k+" does not apply with title",
						"With title, only resolution, parent, kind, tags, description, file_refs, telemetry, project, cwd and verbose apply.")
				}
			}
			// An empty task beside title means task was not used.
			delete(m, "task")
			args, err := json.Marshal(m)
			if err != nil {
				return nil, err
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			create := store.CreateTaskInput{ProjectKey: projKey, ParentRef: in.Parent, Title: in.Title, Description: in.Description,
				Kind: model.Kind(in.Kind), Tags: in.Tags, ActorRole: s.opts.ActorRole, ActorName: s.opts.ActorName}
			if in.FileRefs != nil {
				create.FileRefs = *in.FileRefs
			}
			return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
				var res model.CompleteResult
				err := s.store.RunInTx(ctx, func(ctx context.Context) error {
					var err error
					res, err = s.store.LogCompletedTask(ctx, create, in.Resolution)
					if err != nil {
						return err
					}
					if in.Telemetry != nil {
						if _, err := s.store.RecordTaskTelemetry(ctx, projKey, res.Task.Key, *in.Telemetry); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					return writeOutcome{}, err
				}
				t := res.Task
				if in.Telemetry != nil {
					if d, err := s.store.GetTask(ctx, projKey, t.Key); err == nil {
						t = d.Task
					}
				}
				return writeOutcome{task: t, warnings: missingRefsWarning(t.Key, res.MissingFileRefs), possiblyStale: res.PossiblyStale, possiblyStaleDirs: res.PossiblyStaleDirs, skippedHubs: res.SkippedHubFiles}, nil
			})
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, "pass task, items or title", "task completes planned work; title records work already finished without a task.")
		}
	})
}

// addUpdateTool adds ptm_update.
func (c *toolCatalog) addUpdateTool() {
	// ptm_update: every change to existing tasks.
	itemProps := coreUpdateItemProps()
	updProps := mergeProps(map[string]any{}, itemProps)
	updProps["items"] = map[string]any{
		"type":        "array",
		"description": "Several change sets, atomically and in order. Their fields are this tool's parameters.",
		"items":       objSchema(itemProps, "task"),
		"minItems":    1,
	}
	updProps["project"] = projectProp()
	updProps["cwd"] = cwdProp()
	updProps["verbose"] = verboseProp()
	updDef := Tool{
		Name:        "ptm_update",
		Description: "Change tasks: fields, parent, dependencies, refs, action, comment, flag_stale (code changed under a plan), clear_stale (after refreshing it). items: many, atomically.",
		InputSchema: objSchema(updProps),
		Annotations: writeHints(false),
	}
	c.add(updDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			coreUpdateItem
			updateScope
			Items []coreUpdateItem `json:"items"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if len(in.Items) == 0 {
			return s.updateOne(ctx, in.updateScope, in.coreUpdateItem)
		}
		if strings.TrimSpace(in.Task) != "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "pass either task (one change set) or items, not both", "")
		}
		return s.updateMany(ctx, in.updateScope, in.Items)
	})
}

// updateScope is what a ptm_update call says beside its change sets.
type updateScope struct {
	Project string `json:"project"`
	CWD     string `json:"cwd"`
	Verbose bool   `json:"verbose"`
}

// updateOne applies one change set.
func (s *Server) updateOne(ctx context.Context, scope updateScope, it coreUpdateItem) (*writeReply, error) {
	projKey := s.resolveProjectOptional(ctx, scope.Project, scope.CWD)
	return s.runWrite(ctx, scope.Verbose, func(ctx context.Context) (writeOutcome, error) {
		keys, warnings, err := s.applyUpdates(ctx, projKey, []coreUpdateItem{it}, func(_ int, err error) error { return err })
		if err != nil {
			return writeOutcome{}, err
		}
		d, err := s.store.GetTask(ctx, projKey, keys[0])
		return writeOutcome{task: d.Task, warnings: warnings}, err
	})
}

// updateMany applies several change sets, all or none.
func (s *Server) updateMany(ctx context.Context, scope updateScope, items []coreUpdateItem) (*multiWriteReply, error) {
	projKey := s.resolveProjectOptional(ctx, scope.Project, scope.CWD)
	ctx, rec := store.WithEffects(ctx)
	keys, warnings, err := s.applyUpdates(ctx, projKey, items, func(i int, err error) error { return itemError(i, items[i].Task, err) })
	if err != nil {
		return nil, err
	}
	reply := &multiWriteReply{Tasks: make([]itemSummary, 0, len(keys)), Warnings: warnings}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		d, err := s.store.GetTask(ctx, projKey, k)
		if err != nil {
			return nil, err
		}
		reply.Tasks = append(reply.Tasks, itemSummary{taskSummary: summarizeTask(d.Task)})
		if scope.Verbose {
			reply.Full = append(reply.Full, d.Task)
		}
	}
	reply.WriteEffects = rec.Effects(keys...)
	return reply, nil
}

// applyUpdates applies change sets in one transaction and returns the key each task now has.
// failed words the error of item i.
func (s *Server) applyUpdates(ctx context.Context, projKey string, items []coreUpdateItem, failed func(i int, err error) error) (keys, warnings []string, err error) {
	runs := make([]*model.DispatchRun, len(items))
	err = s.store.RunInTx(ctx, func(ctx context.Context) error {
		keys, warnings = nil, nil
		for i, it := range items {
			var err error
			if runs[i], err = s.escalatedRun(ctx, projKey, it); err != nil {
				return failed(i, err)
			}
			k, w, err := s.applyUpdateItem(ctx, projKey, it)
			if err != nil {
				return failed(i, err)
			}
			keys = append(keys, k)
			warnings = append(warnings, w...)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	s.reportEscalations(runs, items)
	return keys, warnings, nil
}

// addNoteTool adds ptm_note.
func (c *toolCatalog) addNoteTool() {
	// ptm_note: project and global memory that is not tied to a task.
	noteDef := Tool{
		Name:        "ptm_note",
		Description: "Project or global notes: durable facts, conventions, or standards. Pinned notes show in ptm_next; matching tag/file notes show on ptm_start. Global writes need by_user: true.",
		InputSchema: objSchema(map[string]any{
			"action":           strProp("Default list.", "add", "update", "archive", "restore", "list", "show", "reset", "mute", "unmute"),
			"id":               intProp("Note id (update, archive, restore, show, reset, mute, unmute).", intPtr(1), nil),
			"global":           boolProp("Owner-scoped global note (list, add)."),
			"include_global":   boolProp("list: include active non-muted global notes."),
			"audience":         strProp("Target role.", "all", "lead", "worker", "review"),
			"by_user":          boolProp("Global write: user confirmed."),
			"title":            strProp("Short, searchable title."),
			"summary":          strProp("One line, ≤160 chars. Workers see only this (or title) off-task."),
			"body":             strProp("Note text (Markdown)."),
			"tags":             strArrayProp("Tags matching task tags."),
			"file_refs":        strArrayProp("Files or directories."),
			"pinned":           boolProp("Show in ptm_next."),
			"query":            strProp("list: search text."),
			"tag":              strProp("list: filter by tag."),
			"pinned_only":      boolProp("list: only pinned notes."),
			"include_archived": boolProp("list: include archived notes."),
			"limit":            intProp("list: max notes (default 50).", intPtr(1), intPtr(500)),
			"project":          projectProp(),
			"cwd":              cwdProp(),
		}),
		Annotations: writeHints(false),
	}
	c.add(noteDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Action          string              `json:"action"`
			ID              int64               `json:"id"`
			Global          bool                `json:"global"`
			IncludeGlobal   bool                `json:"include_global"`
			Audience        *model.NoteAudience `json:"audience"`
			ByUser          bool                `json:"by_user"`
			Title           *string             `json:"title"`
			Summary         *string             `json:"summary"`
			Body            *string             `json:"body"`
			Tags            *[]string           `json:"tags"`
			FileRefs        *[]string           `json:"file_refs"`
			Pinned          *bool               `json:"pinned"`
			Query           string              `json:"query"`
			Tag             string              `json:"tag"`
			PinnedOnly      bool                `json:"pinned_only"`
			IncludeArchived bool                `json:"include_archived"`
			Limit           int                 `json:"limit"`
			Project         string              `json:"project"`
			CWD             string              `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		role, name := s.opts.ActorRole, s.opts.ActorName
		needID := func() error {
			if in.ID <= 0 {
				return model.NewAppError(model.ErrCodeValidation, "id is required", "Find it with action list.")
			}
			return nil
		}
		noteProj := func() string {
			if in.Global {
				return ""
			}
			return s.resolveProjectOptional(ctx, in.Project, in.CWD)
		}
		noteScopeFor := func(id int64) string {
			projKey := noteProj()
			if projKey != "" {
				if g, err := s.store.GetNote(ctx, "", id); err == nil && g.Global {
					return ""
				}
			}
			return projKey
		}
		input := store.NoteInput{
			Global: in.Global, Audience: in.Audience, ByUser: in.ByUser,
			Title: in.Title, Summary: in.Summary, Body: in.Body, Tags: in.Tags, FileRefs: in.FileRefs, Pinned: in.Pinned,
		}
		switch in.Action {
		case "", "list":
			limit := in.Limit
			if limit <= 0 {
				limit = 50
			}
			var aud model.NoteAudience
			if in.Audience != nil {
				aud = *in.Audience
			}
			if in.Global {
				projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
				notes, err := s.store.ListNotes(ctx, store.NoteFilter{ProjectKey: projKey, GlobalOnly: true, Audience: aud, Query: in.Query, Tag: in.Tag,
					PinnedOnly: in.PinnedOnly, IncludeArchived: in.IncludeArchived, Limit: limit})
				if err != nil {
					return nil, err
				}
				return map[string]any{"notes": notes, "returned": len(notes)}, nil
			}
			projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			notes, err := s.store.ListNotes(ctx, store.NoteFilter{ProjectKey: projKey, IncludeGlobal: in.IncludeGlobal, Audience: aud, Query: in.Query, Tag: in.Tag,
				PinnedOnly: in.PinnedOnly, IncludeArchived: in.IncludeArchived, Limit: limit})
			if err != nil {
				return nil, err
			}
			return map[string]any{"notes": notes, "returned": len(notes)}, nil
		case "add":
			if in.Global {
				if strings.TrimSpace(in.Project) != "" {
					return nil, model.NewAppError(model.ErrCodeValidation, "pass either global: true or project, not both", "")
				}
				return s.store.AddNote(ctx, input, role, name)
			}
			projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			input.ProjectKey = projKey
			return s.store.AddNote(ctx, input, role, name)
		case "update":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.UpdateNote(ctx, noteScopeFor(in.ID), in.ID, input, role, name)
		case "archive":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.ArchiveNoteWithOpts(ctx, noteScopeFor(in.ID), in.ID, "", in.ByUser, role, name)
		case "restore":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.RestoreNoteWithOpts(ctx, noteScopeFor(in.ID), in.ID, "", in.ByUser, role, name)
		case "reset":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.ResetBuiltinNote(ctx, in.ID, in.ByUser, role, name)
		case "mute", "unmute":
			if err := needID(); err != nil {
				return nil, err
			}
			projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			return s.store.SetProjectNoteMute(ctx, projKey, in.ID, in.Action == "mute", in.ByUser, role, name)
		case "show":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.GetNote(ctx, noteScopeFor(in.ID), in.ID)
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", in.Action), "Use add, update, archive, restore, reset, mute, unmute, list or show.")
		}
	})
}

// ghWaitWarning warns when a gh_pr/gh_run wait cannot be checked now: a hosted server has no
// gh and checks these waits through a connected ptm-link (PTM-455).
func (s *Server) ghWaitWarning(key string, kind model.WaitKind) string {
	k := model.WaitKind(strings.ToLower(strings.TrimSpace(string(kind))))
	if (k != model.WaitGHPR && k != model.WaitGHRun) || s.opts.GHWaitsChecked == nil || s.opts.GHWaitsChecked() {
		return ""
	}
	return fmt.Sprintf("This server checks %s waits only through a connected ptm-link on a machine with gh installed and signed in, and none of your machines has ptm-link connected now. %s stays blocked until one connects, or until you unblock it.", k, key)
}

// addResolveTool adds ptm_resolve.
func (c *toolCatalog) addResolveTool() {
	c.add(Tool{
		Name:        "ptm_resolve",
		Description: "Record the user's answer to a decision or user task and report unblocked tasks. On an answered one, by_user: true appends their amendment and flags open dependents needs_update. With approve: their answer on an in_review task or a tier_change.",
		InputSchema: objSchema(map[string]any{
			"task":        strProp("Task key to resolve."),
			"resolution":  strProp("The answer or outcome (required, except to accept). On an answered task: the amendment only."),
			"by_user":     boolProp("The answer came from the human user (required for for:user tasks, reviews and tier changes)."),
			"tier_change": intProp("Instead of task: id from pending_tier_changes.", intPtr(1), nil),
			"approve":     boolProp("in_review task or tier_change: true accepts, false rejects. Only what the user said."),
			"ack_stale":   boolProp("Allow resolving even if marked needs_update."),
			"project":     projectProp(),
			"cwd":         cwdProp(),
			"verbose":     verboseProp(),
		}),
		Annotations: writeHints(false),
	}, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task       string `json:"task"`
			Resolution string `json:"resolution"`
			ByUser     bool   `json:"by_user"`
			TierChange int64  `json:"tier_change"`
			Approve    *bool  `json:"approve"`
			AckStale   bool   `json:"ack_stale"`
			Project    string `json:"project"`
			CWD        string `json:"cwd"`
			Verbose    bool   `json:"verbose"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if in.TierChange != 0 {
			if strings.TrimSpace(in.Task) != "" {
				return nil, model.NewAppError(model.ErrCodeValidation, "pass task or tier_change, not both", "")
			}
			return s.resolveTierChange(ctx, in.TierChange, in.Approve, in.ByUser)
		}
		if strings.TrimSpace(in.Task) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "task is required", "Pass task, or tier_change with approve for a pending expense tier change.")
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if in.Approve != nil {
			role := s.opts.ActorRole
			if in.ByUser {
				role = model.OwnerUser
			}
			return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
				t, err := s.store.ReviewTask(ctx, projKey, in.Task, *in.Approve, in.Resolution, role, s.opts.ActorName)
				return writeOutcome{task: t}, err
			})
		}
		if strings.TrimSpace(in.Resolution) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "resolution is required", "Pass resolution with the user's decision or outcome.")
		}
		return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
			res, err := s.store.CompleteTask(ctx, projKey, in.Task, in.Resolution, in.ByUser, false, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
			return writeOutcome{task: res.Task}, err
		})
	})
}

// resolveTierChange records the user's approve/reject of a pending expense tier change
// (PTM-368). A pending move would stop a model needing the user's approval, so an agent acting
// alone may not decide it: it needs by_user, or a server whose actor is the user.
func (s *Server) resolveTierChange(ctx context.Context, id int64, approve *bool, byUser bool) (any, error) {
	if !byUser && s.opts.ActorRole != model.OwnerUser {
		return nil, model.NewAppError(model.ErrCodeForbidden, "only the user can approve or reject an expense tier change",
			"Show the user the change from ptm_next pending_tier_changes; once they answer, call ptm_resolve {tier_change, approve, by_user: true}.")
	}
	if approve == nil {
		return nil, model.NewAppError(model.ErrCodeValidation, "approve is required with tier_change", "Pass approve: true to apply the move or false to reject it.")
	}
	c, err := s.store.DecideExpenseTierChange(ctx, id, *approve)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tier_change": c}, nil
}

// addDeleteTool adds ptm_delete.
func (c *toolCatalog) addDeleteTool() {
	c.add(Tool{
		Name:        "ptm_delete",
		Description: "Permanently delete a task (cascade: with its subtree).",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to delete."),
			"cascade": boolProp("Delete task along with all child subtasks."),
			"force":   boolProp("Delete even if open tasks depend on it (they lose the dependency). Prefer action cancel."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: destructiveHints(false),
	}, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Cascade bool   `json:"cascade"`
			Force   bool   `json:"force"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		ctx, rec := store.WithEffects(ctx)
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		res, err := s.store.DeleteTask(ctx, projKey, in.Task, in.Cascade, in.Force, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		var warnings []string
		if len(res.ImpactedDependents) > 0 {
			keys := make([]string, 0, len(res.ImpactedDependents))
			for _, imp := range res.ImpactedDependents {
				keys = append(keys, imp.Key)
			}
			warnings = append(warnings, fmt.Sprintf("These tasks depended on %s and lost that dependency (they may now be ready): %s", res.Deleted, strings.Join(keys, ", ")))
		}
		return struct {
			Deleted         string   `json:"deleted"`
			RemovedSubtasks []string `json:"removed_subtasks,omitempty"`
			model.WriteEffects
			Warnings []string `json:"warnings,omitempty"`
		}{
			Deleted:         res.Deleted,
			RemovedSubtasks: res.RemovedSubtasks,
			WriteEffects:    rec.Effects(res.Deleted),
			Warnings:        warnings,
		}, nil
	})
}
