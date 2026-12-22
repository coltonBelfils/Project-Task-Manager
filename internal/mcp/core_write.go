package mcp

import (
	"context"
	"encoding/json"
	"fmt"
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

// toMap re-encodes a reply so fields can be added to it.
func toMap(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	return out, json.Unmarshal(b, &out)
}

// batchDecisionWarnings checks each decision or question in a ptm_add tasks list, naming it by
// the key the reply gave it (the reply lists tasks in input order).
func batchDecisionWarnings(raw json.RawMessage, reply any) []string {
	var keys []string
	if out, err := toMap(reply); err == nil {
		tasks, _ := out["tasks"].([]any)
		for _, t := range tasks {
			tm, _ := t.(map[string]any)
			k, _ := tm["key"].(string)
			keys = append(keys, k)
		}
	}
	var items []struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Kind        string `json:"kind"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []string
	for i, it := range items {
		if !isUserDecisionKind(it.Kind) {
			continue
		}
		ref := fmt.Sprintf("%q", strings.TrimSpace(it.Title))
		if i < len(keys) && keys[i] != "" {
			ref = keys[i]
		}
		if w := bundledDecisionWarning(ref, it.Title, it.Description); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// withBundledDecisionWarnings appends warnings to a write reply's warnings list.
func withBundledDecisionWarnings(res any, warnings []string) (any, error) {
	if len(warnings) == 0 {
		return res, nil
	}
	out, err := toMap(res)
	if err != nil {
		return nil, err
	}
	existing, _ := out["warnings"].([]any)
	for _, w := range warnings {
		existing = append(existing, w)
	}
	out["warnings"] = existing
	return out, nil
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

func coreUpdateItemProps(s *Server) map[string]any {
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

func (s *Server) registerCoreWriteTools() {
	s.registerAddTool()
	s.registerAskTool()
	s.registerStartTool()
	s.registerDoneTool()
	s.registerUpdateTool()
	s.registerNoteTool()
}

// registerAddTool registers ptm_add.
func (s *Server) registerAddTool() {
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
	s.registerTool(addDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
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
			return withBundledDecisionWarnings(res, append(batchDecisionWarnings(m["tasks"], res), batchReadinessWarnings(m["tasks"], res)...))
		default:
			if _, ok := m["chain"]; ok {
				return nil, model.NewAppError(model.ErrCodeValidation, "chain only applies with split", "")
			}
			res, err := s.addTask(ctx, in.addArgs)
			if err != nil {
				return res, err
			}
			out, err := toMap(res)
			if err != nil {
				return nil, err
			}
			key, _ := out["key"].(string)
			var warnings []string
			if isUserDecisionKind(rawString(m, "kind")) {
				if w := bundledDecisionWarning(key, rawString(m, "title"), rawString(m, "description")); w != "" {
					warnings = append(warnings, w)
				}
			} else {
				warnings = singleReadinessWarnings(m, key)
			}
			if len(warnings) == 0 {
				return res, nil
			}
			return withBundledDecisionWarnings(out, warnings)
		}
	})
}

// registerAskTool registers ptm_ask.
func (s *Server) registerAskTool() {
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
	s.registerTool(askDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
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

// registerStartTool registers ptm_start.
func (s *Server) registerStartTool() {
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
	s.registerTool(startDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		m, err := argMap(raw, startDef)
		if err != nil {
			return nil, err
		}
		if rawBool(m, "take_over") {
			ctx = store.WithTakeOver(ctx)
		}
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
		ctx, joined := s.joinForStart(ctx, m)
		res, err := s.startTask(ctx, in.startArgs)
		if err != nil && joined != "" {
			_ = s.store.LeaveTeam(ctx, joined) // the name was only for this claim
		}
		brief := rawBool(m, "brief")
		if err == nil {
			res = s.addTeamToStart(ctx, res, brief)
			res = withJoinedAgent(res, joined)
		}
		if err != nil || brief {
			return res, err
		}
		out, err := toMap(res)
		if err != nil {
			return nil, err
		}
		ref := taskArgs{Task: in.Task, Project: in.Project, CWD: in.CWD}
		if k, ok := out["key"].(string); ok && k != "" {
			ref.Task = k
		}
		d, err := s.taskContext(ctx, ref)
		if err != nil {
			return nil, err
		}
		includeNotes := in.IncludeNotes == nil || *in.IncludeNotes
		switch {
		case in.Compact:
			out["context"] = compactContext(d, includeNotes, s.noteSeer(ctx))
		default:
			out["context"] = shapeContext(d, includeNotes, s.noteSeer(ctx))
		}
		return out, nil
	})
}

// registerDoneTool registers ptm_done.
func (s *Server) registerDoneTool() {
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
	s.registerTool(doneDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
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
				return s.doneTask(ctx, in.doneArgs)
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

// registerUpdateTool registers ptm_update.
func (s *Server) registerUpdateTool() {
	// ptm_update: every change to existing tasks.
	itemProps := coreUpdateItemProps(s)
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
	s.registerTool(updDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			coreUpdateItem
			Items   []coreUpdateItem `json:"items"`
			Project string           `json:"project"`
			CWD     string           `json:"cwd"`
			Verbose bool             `json:"verbose"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if len(in.Items) == 0 {
			return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
				var key string
				var warnings []string
				var run *model.DispatchRun
				err := s.store.RunInTx(ctx, func(ctx context.Context) error {
					var err error
					if run, err = s.dispatchedUpdate(ctx, projKey, in.coreUpdateItem); err != nil {
						return err
					}
					key, warnings, err = s.applyUpdateItem(ctx, projKey, in.coreUpdateItem)
					return err
				})
				if err != nil {
					return writeOutcome{}, err
				}
				s.reportEscalations([]*model.DispatchRun{run}, []coreUpdateItem{in.coreUpdateItem})
				d, err := s.store.GetTask(ctx, projKey, key)
				return writeOutcome{task: d.Task, warnings: warnings}, err
			})
		}
		if strings.TrimSpace(in.Task) != "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "pass either task (one change set) or items, not both", "")
		}
		ctx, rec := store.WithEffects(ctx)
		var keys, warnings []string
		runs := make([]*model.DispatchRun, len(in.Items))
		err := s.store.RunInTx(ctx, func(ctx context.Context) error {
			for i, it := range in.Items {
				run, err := s.dispatchedUpdate(ctx, projKey, it)
				if err != nil {
					return itemError(i, it.Task, err)
				}
				runs[i] = run
				k, w, err := s.applyUpdateItem(ctx, projKey, it)
				if err != nil {
					return itemError(i, it.Task, err)
				}
				keys = append(keys, k)
				warnings = append(warnings, w...)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.reportEscalations(runs, in.Items)
		reply := multiWriteReply{Tasks: make([]itemSummary, 0, len(keys)), Warnings: warnings}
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
			if in.Verbose {
				reply.Full = append(reply.Full, d.Task)
			}
		}
		reply.WriteEffects = rec.Effects(keys...)
		return reply, nil
	})
}

// registerNoteTool registers ptm_note.
func (s *Server) registerNoteTool() {
	// ptm_note: project memory that is not tied to a task.
	noteDef := Tool{
		Name:        "ptm_note",
		Description: "Project notes: durable facts that are not tasks (conventions, gotchas, how to test or release). Pinned notes show in ptm_next; notes sharing a tag or file show when a task starts. Archive ones that stop being true.",
		InputSchema: objSchema(map[string]any{
			"action":           strProp("Default list.", "add", "update", "archive", "list", "show"),
			"id":               intProp("Note id (update, archive, show).", intPtr(1), nil),
			"title":            strProp("Short, searchable title."),
			"summary":          strProp("One line, ≤160 chars. Workers see only this (or the title) for notes off their task."),
			"body":             strProp("The note (Markdown)."),
			"tags":             strArrayProp("Tags (match task tags to surface the note on those tasks)."),
			"file_refs":        strArrayProp("Files or directories the note is about."),
			"pinned":           boolProp("Show it in every ptm_next."),
			"query":            strProp("list: text to look for in title, summary, body or tags."),
			"tag":              strProp("list: only notes with this tag."),
			"pinned_only":      boolProp("list: only pinned notes."),
			"include_archived": boolProp("list: include archived notes."),
			"limit":            intProp("list: maximum notes (default 50).", intPtr(1), intPtr(500)),
			"project":          projectProp(),
			"cwd":              cwdProp(),
		}),
		Annotations: writeHints(false),
	}
	s.registerTool(noteDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Action          string    `json:"action"`
			ID              int64     `json:"id"`
			Title           *string   `json:"title"`
			Summary         *string   `json:"summary"`
			Body            *string   `json:"body"`
			Tags            *[]string `json:"tags"`
			FileRefs        *[]string `json:"file_refs"`
			Pinned          *bool     `json:"pinned"`
			Query           string    `json:"query"`
			Tag             string    `json:"tag"`
			PinnedOnly      bool      `json:"pinned_only"`
			IncludeArchived bool      `json:"include_archived"`
			Limit           int       `json:"limit"`
			Project         string    `json:"project"`
			CWD             string    `json:"cwd"`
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
		input := store.NoteInput{Title: in.Title, Summary: in.Summary, Body: in.Body, Tags: in.Tags, FileRefs: in.FileRefs, Pinned: in.Pinned}
		switch in.Action {
		case "", "list":
			projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 50
			}
			notes, err := s.store.ListNotes(ctx, store.NoteFilter{ProjectKey: projKey, Query: in.Query, Tag: in.Tag,
				PinnedOnly: in.PinnedOnly, IncludeArchived: in.IncludeArchived, Limit: limit})
			if err != nil {
				return nil, err
			}
			return map[string]any{"notes": notes, "returned": len(notes)}, nil
		case "add":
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
			return s.store.UpdateNote(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.ID, input, role, name)
		case "archive":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.ArchiveNote(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.ID, role, name)
		case "show":
			if err := needID(); err != nil {
				return nil, err
			}
			return s.store.GetNote(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.ID)
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", in.Action), "Use add, update, archive, list or show.")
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
