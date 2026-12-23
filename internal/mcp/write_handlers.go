package mcp

import (
	"context"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Typed handlers behind ptm_add, ptm_start and ptm_done, also called by the hidden aliases
// ptm_add, ptm_batch_add, ptm_split, ptm_start, ptm_done and ptm_batch_done.

type addArgs struct {
	Title              string                 `json:"title"`
	Project            string                 `json:"project"`
	CWD                string                 `json:"cwd"`
	Parent             string                 `json:"parent"`
	Description        string                 `json:"description"`
	AcceptanceCriteria string                 `json:"acceptance_criteria"`
	Kind               string                 `json:"kind"`
	OwnerRole          string                 `json:"owner_role"`
	Priority           *int                   `json:"priority"`
	Difficulty         string                 `json:"difficulty"`
	FileRefs           []string               `json:"file_refs"`
	VerifyCmds         []string               `json:"verify_cmds"`
	FileScopePolicy    string                 `json:"file_scope_policy"`
	Tags               []string               `json:"tags"`
	DependsOn          []string               `json:"depends_on"`
	Refs               []store.InlineRefInput `json:"refs"`
	Verbose            bool                   `json:"verbose"`
}

func (s *Server) addTask(ctx context.Context, in addArgs) (*writeReply, error) {
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	if projKey == "" && strings.TrimSpace(in.Parent) == "" {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	var prioPtr *model.Priority
	if in.Priority != nil {
		p := model.Priority(*in.Priority)
		prioPtr = &p
	}
	diff, err := model.NormalizeDifficulty(in.Difficulty)
	if err != nil {
		return nil, err
	}
	scopePolicy, err := model.NormalizeFileScopePolicy(in.FileScopePolicy)
	if err != nil {
		return nil, err
	}
	return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
		t, err := s.store.CreateTask(ctx, store.CreateTaskInput{
			ProjectKey:         projKey,
			ParentRef:          in.Parent,
			Title:              in.Title,
			Description:        in.Description,
			AcceptanceCriteria: in.AcceptanceCriteria,
			Kind:               model.Kind(in.Kind),
			OwnerRole:          model.OwnerRole(in.OwnerRole),
			Priority:           prioPtr,
			Difficulty:         diff,
			FileRefs:           in.FileRefs,
			VerifyCmds:         in.VerifyCmds,
			FileScopePolicy:    scopePolicy,
			Tags:               in.Tags,
			DependsOn:          in.DependsOn,
			Refs:               in.Refs,
			ActorRole:          s.opts.ActorRole,
			ActorName:          s.opts.ActorName,
		})
		return writeOutcome{task: t}, err
	})
}

type batchAddArgs struct {
	Project string         `json:"project"`
	CWD     string         `json:"cwd"`
	Tasks   []batchAddTask `json:"tasks"`
	Verbose bool           `json:"verbose"`
}

type batchAddTask struct {
	TmpID              string                 `json:"tmp_id"`
	Parent             string                 `json:"parent"`
	Title              string                 `json:"title"`
	Description        string                 `json:"description"`
	AcceptanceCriteria string                 `json:"acceptance_criteria"`
	Kind               string                 `json:"kind"`
	OwnerRole          string                 `json:"owner_role"`
	Priority           *int                   `json:"priority"`
	Difficulty         string                 `json:"difficulty"`
	FileRefs           []string               `json:"file_refs"`
	VerifyCmds         []string               `json:"verify_cmds"`
	FileScopePolicy    string                 `json:"file_scope_policy"`
	Tags               []string               `json:"tags"`
	DependsOn          []string               `json:"depends_on"`
	Refs               []store.InlineRefInput `json:"refs"`
	SortOrder          *float64               `json:"sort_order"`
}

func (s *Server) batchAdd(ctx context.Context, in batchAddArgs) (*multiWriteReply, error) {
	projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
	if err != nil {
		return nil, err
	}
	items := make([]store.BatchTaskItem, len(in.Tasks))
	for i, t := range in.Tasks {
		var prioPtr *model.Priority
		if t.Priority != nil {
			p := model.Priority(*t.Priority)
			prioPtr = &p
		}
		diff, err := model.NormalizeDifficulty(t.Difficulty)
		if err != nil {
			return nil, err
		}
		scopePolicy, err := model.NormalizeFileScopePolicy(t.FileScopePolicy)
		if err != nil {
			return nil, err
		}
		items[i] = store.BatchTaskItem{
			TmpID:              t.TmpID,
			ParentRef:          t.Parent,
			Title:              t.Title,
			Description:        t.Description,
			AcceptanceCriteria: t.AcceptanceCriteria,
			Kind:               model.Kind(t.Kind),
			OwnerRole:          model.OwnerRole(t.OwnerRole),
			Priority:           prioPtr,
			Difficulty:         diff,
			FileRefs:           t.FileRefs,
			VerifyCmds:         t.VerifyCmds,
			FileScopePolicy:    scopePolicy,
			Tags:               t.Tags,
			DependsOn:          t.DependsOn,
			Refs:               t.Refs,
			SortOrder:          t.SortOrder,
		}
	}
	ctx, rec := store.WithEffects(ctx)
	res, err := s.store.BatchCreateTasks(ctx, store.BatchCreateTasksInput{
		ProjectKey: projKey,
		Tasks:      items,
		ActorRole:  s.opts.ActorRole,
		ActorName:  s.opts.ActorName,
	})
	if err != nil {
		return nil, err
	}
	tmpByKey := make(map[string]string, len(res.IDMap))
	for tmp, key := range res.IDMap {
		tmpByKey[key] = tmp
	}
	reply := &multiWriteReply{
		Tasks:        summarizeTasks(res.Tasks, tmpByKey),
		WriteEffects: rec.Effects(taskKeys(res.Tasks)...),
	}
	if in.Verbose {
		reply.Full = nonNilTasks(res.Tasks)
	}
	return reply, nil
}

type splitArgs struct {
	Task      string                    `json:"task"`
	Subtasks  []store.SplitSubtaskInput `json:"subtasks"`
	Chain     bool                      `json:"chain"`
	OwnerRole *string                   `json:"owner_role"`
	Project   string                    `json:"project"`
	CWD       string                    `json:"cwd"`
	Verbose   bool                      `json:"verbose"`
}

func (s *Server) splitTask(ctx context.Context, in splitArgs) (*multiWriteReply, error) {
	var ownerPtr *model.OwnerRole
	if in.OwnerRole != nil {
		o := model.OwnerRole(*in.OwnerRole)
		ownerPtr = &o
	}
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	ctx, rec := store.WithEffects(ctx)
	children, err := s.store.SplitTaskRich(ctx, projKey, in.Task, in.Subtasks, in.Chain, ownerPtr, s.opts.ActorRole, s.opts.ActorName)
	if err != nil {
		return nil, err
	}
	reply := &multiWriteReply{Tasks: summarizeTasks(children, nil)}
	if parent, err := s.store.GetTask(ctx, projKey, in.Task); err == nil {
		ps := summarizeTask(parent.Task)
		reply.Parent = &ps
		reply.WriteEffects = rec.Effects(append(taskKeys(children), parent.Key)...)
	}
	if in.Verbose {
		reply.Full = nonNilTasks(children)
	}
	return reply, nil
}

type startArgs struct {
	Task     string `json:"task"`
	AckStale bool   `json:"ack_stale"`
	Project  string `json:"project"`
	CWD      string `json:"cwd"`
	Verbose  bool   `json:"verbose"`
}

func (s *Server) startTask(ctx context.Context, in startArgs) (*writeReply, error) {
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
		t, err := s.store.StartTask(ctx, projKey, in.Task, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
		return writeOutcome{task: t}, err
	})
}

type doneArgs struct {
	completeArgs
	Project string `json:"project"`
	CWD     string `json:"cwd"`
	Verbose bool   `json:"verbose"`
}

// doneTask completes a task as the agent named actor.
func (s *Server) doneTask(ctx context.Context, in doneArgs, actor string) (*writeReply, error) {
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	return s.runWrite(ctx, in.Verbose, func(ctx context.Context) (writeOutcome, error) {
		var res model.CompleteResult
		err := s.store.RunInTx(ctx, func(ctx context.Context) error {
			var err error
			res, err = s.completeOne(ctx, projKey, in.completeArgs, actor)
			return err
		})
		if err != nil {
			return writeOutcome{}, err
		}
		t := res.Task
		if detail, err := s.store.GetTask(ctx, projKey, t.Key); err == nil {
			t = detail.Task
		}
		return writeOutcome{task: t, warnings: missingRefsWarning(t.Key, res.MissingFileRefs), possiblyStale: res.PossiblyStale, possiblyStaleDirs: res.PossiblyStaleDirs, skippedHubs: res.SkippedHubFiles}, nil
	})
}

type batchDoneArgs struct {
	Items   []completeArgs `json:"items"`
	Project string         `json:"project"`
	CWD     string         `json:"cwd"`
	Verbose bool           `json:"verbose"`
}

func (s *Server) batchDone(ctx context.Context, in batchDoneArgs) (*multiWriteReply, error) {
	if len(in.Items) == 0 {
		return nil, model.NewAppError(model.ErrCodeValidation, "items is empty", "Pass at least one {task, resolution} item.")
	}
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	ctx, rec := store.WithEffects(ctx)
	var results []model.CompleteResult
	err := s.store.RunInTx(ctx, func(ctx context.Context) error {
		for i, item := range in.Items {
			res, err := s.completeOne(ctx, projKey, item, s.opts.ActorName)
			if err != nil {
				return itemError(i, item.Task, err)
			}
			results = append(results, res)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Re-read final states: an early item's state may have changed due to a later one.
	reply := &multiWriteReply{Tasks: make([]itemSummary, 0, len(results))}
	var keys []string
	for _, r := range results {
		t := r.Task
		if detail, err := s.store.GetTask(ctx, projKey, r.Task.Key); err == nil {
			t = detail.Task
		}
		keys = append(keys, t.Key)
		reply.Tasks = append(reply.Tasks, itemSummary{taskSummary: summarizeTask(t), MissingFileRefs: r.MissingFileRefs, PossiblyStale: r.PossiblyStale, PossiblyStaleDirs: r.PossiblyStaleDirs, SkippedHubFiles: r.SkippedHubFiles})
		if in.Verbose {
			reply.Full = append(reply.Full, t)
		}
	}
	reply.WriteEffects = rec.Effects(keys...)
	return reply, nil
}
