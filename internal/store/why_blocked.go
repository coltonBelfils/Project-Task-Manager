package store

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

const maxRootBlockers = 25

// WhyBlocked explains why a task cannot be worked on: its direct reasons (own and inherited
// dependencies, external blocks on it or an ancestor, needs_update) and the root blockers at
// the bottom of each chain, with the path that leads to them. A dependency on a composite task
// means waiting for all of its open descendants, so the walk descends into those.
func (s *Store) WhyBlocked(ctx context.Context, projectKey, ref string) (model.BlockExplanation, error) {
	var out model.BlockExplanation
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		t = tasks[0]
		g, err := loadGraphTx(ctx, tx)
		if err != nil {
			return err
		}
		byID, childrenOf, depsOf := g.byID, g.childrenOf, g.depsOf
		blockedReason := func(id int64) string {
			var r string
			_ = tx.QueryRowContext(ctx, `SELECT blocked_reason FROM tasks WHERE id = ?`, id).Scan(&r)
			return r
		}

		out = model.BlockExplanation{
			Key:            t.Key,
			Title:          t.Title,
			Status:         t.Status,
			EffectiveState: t.EffectiveState,
			Reasons:        []model.BlockReason{},
			RootBlockers:   []model.RootBlocker{},
		}
		if t.Status.IsTerminal() {
			out.Summary = fmt.Sprintf("%s is %s; nothing blocks it.", t.Key, t.Status)
			return nil
		}

		// Direct reasons: walk self -> root.
		own, inherited := 0, 0
		for cur, depth := t.ID, 0; ; depth++ {
			lt, ok := byID[cur]
			if !ok {
				break
			}
			if lt.status == model.StatusBlocked {
				r := model.BlockReason{Kind: "external_block", Key: lt.key, Title: lt.title, Status: lt.status, Detail: blockedReason(lt.id)}
				if depth > 0 {
					r.Kind = "ancestor_external_block"
					r.Via = lt.key
					inherited++
				} else {
					own++
				}
				out.Reasons = append(out.Reasons, r)
			}
			for _, d := range depsOf[cur] {
				dep, ok := byID[d]
				if !ok || dep.status == model.StatusDone {
					continue
				}
				r := model.BlockReason{Kind: "dependency", Key: dep.key, Title: dep.title, Status: dep.status, OwnerRole: dep.ownerRole}
				if depth > 0 {
					r.Kind = "inherited_dependency"
					r.Via = lt.key
					inherited++
				} else {
					own++
				}
				if dep.status == model.StatusCancelled {
					r.Detail = "dependency is cancelled; only done satisfies it, so remove the dependency or reopen it"
				} else if openKids := countOpenChildren(d, byID, childrenOf); openKids > 0 {
					r.Detail = fmt.Sprintf("composite task: waits for its %d open child task(s) and their subtrees", openKids)
				}
				out.Reasons = append(out.Reasons, r)
			}
			if lt.parentID == nil {
				break
			}
			cur = *lt.parentID
		}
		if t.NeedsUpdate {
			out.Reasons = append(out.Reasons, model.BlockReason{Kind: "needs_update", Key: t.Key, Title: t.Title, Status: t.Status, Detail: t.NeedsUpdateReason})
		}
		out.Blocked = own+inherited > 0
		out.OnlyInherited = own == 0 && inherited > 0

		// Root blockers: breadth-first over "waits on" edges starting from the direct blockers.
		type item struct {
			id   int64
			path []string
		}
		visited := map[int64]bool{t.ID: true}
		var queue []item
		push := func(id int64, path []string) {
			if visited[id] {
				return
			}
			visited[id] = true
			queue = append(queue, item{id: id, path: path})
		}
		for _, r := range out.Reasons {
			if r.Kind == "needs_update" {
				continue
			}
			id := idByKey(byID, r.Key)
			if r.Kind == "external_block" || r.Kind == "ancestor_external_block" {
				if id != t.ID {
					push(id, []string{t.Key, r.Key})
				}
				continue
			}
			path := []string{t.Key}
			if r.Via != "" {
				path = append(path, r.Via)
			}
			push(id, append(path, r.Key))
		}
		for len(queue) > 0 && len(out.RootBlockers) < maxRootBlockers {
			it := queue[0]
			queue = queue[1:]
			lt := byID[it.id]
			rb := model.RootBlocker{Key: lt.key, Title: lt.title, Status: lt.status, OwnerRole: lt.ownerRole, Path: it.path}
			switch {
			case lt.status == model.StatusCancelled:
				rb.Kind = "cancelled"
				rb.Detail = "cancelled dependency: remove the dependency or reopen it"
				out.RootBlockers = append(out.RootBlockers, rb)
				continue
			case lt.status == model.StatusBlocked:
				rb.Kind = "external_block"
				rb.Detail = blockedReason(lt.id)
				out.RootBlockers = append(out.RootBlockers, rb)
				continue
			}
			waits := waitsOn(it.id, byID, childrenOf, depsOf)
			if len(waits) == 0 {
				switch {
				case lt.ownerRole == model.OwnerUser:
					rb.Kind = "for_user"
					rb.Detail = "needs the user's answer or action"
				case lt.needsUpdate:
					rb.Kind = "needs_update"
				case lt.status == model.StatusInProgress:
					rb.Kind = "in_progress"
				default:
					rb.Kind = "ready"
				}
				out.RootBlockers = append(out.RootBlockers, rb)
				continue
			}
			for _, w := range waits {
				next := append(append([]string{}, it.path...), byID[w].key)
				push(w, next)
			}
		}

		out.Summary = summarizeBlock(out)
		return nil
	})
	return out, err
}

func countOpenChildren(id int64, byID map[int64]lightTask, childrenOf map[int64][]int64) int {
	n := 0
	for _, c := range childrenOf[id] {
		if !byID[c].status.IsTerminal() {
			n++
		}
	}
	return n
}

// waitsOn lists what a task waits for before it can finish: unfinished dependencies on itself
// or an ancestor, externally blocked ancestors, and (for a composite) its open children.
func waitsOn(id int64, byID map[int64]lightTask, childrenOf, depsOf map[int64][]int64) []int64 {
	var out []int64
	seen := map[int64]bool{}
	add := func(x int64) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	for cur, depth := id, 0; ; depth++ {
		lt, ok := byID[cur]
		if !ok {
			break
		}
		if depth > 0 && lt.status == model.StatusBlocked {
			add(cur)
		}
		for _, d := range depsOf[cur] {
			if dep, ok := byID[d]; ok && dep.status != model.StatusDone {
				add(d)
			}
		}
		if lt.parentID == nil {
			break
		}
		cur = *lt.parentID
	}
	for _, c := range childrenOf[id] {
		if !byID[c].status.IsTerminal() {
			add(c)
		}
	}
	return out
}

func idByKey(byID map[int64]lightTask, key string) int64 {
	for id, lt := range byID {
		if lt.key == key {
			return id
		}
	}
	return 0
}

func summarizeBlock(e model.BlockExplanation) string {
	if !e.Blocked {
		if len(e.Reasons) > 0 {
			return fmt.Sprintf("%s is not blocked, but it is flagged needs_update: refresh its spec before starting.", e.Key)
		}
		return fmt.Sprintf("%s is not blocked.", e.Key)
	}
	var parts []string
	for _, r := range e.Reasons {
		switch r.Kind {
		case "dependency":
			parts = append(parts, fmt.Sprintf("depends on %s (%s)", r.Key, r.Status))
		case "inherited_dependency":
			parts = append(parts, fmt.Sprintf("inherits a dependency on %s (%s) from ancestor %s", r.Key, r.Status, r.Via))
		case "external_block":
			parts = append(parts, "is externally blocked")
		case "ancestor_external_block":
			parts = append(parts, fmt.Sprintf("sits under externally blocked %s", r.Via))
		}
	}
	msg := fmt.Sprintf("%s %s.", e.Key, strings.Join(parts, "; "))
	if e.OnlyInherited {
		msg += " It is blocked only because of where it sits in the tree; if that is unintended, move it (ptm_move) or remove the ancestor's dependency."
	}
	if len(e.RootBlockers) > 0 {
		var keys []string
		for _, rb := range e.RootBlockers {
			keys = append(keys, fmt.Sprintf("%s [%s]", rb.Key, rb.Kind))
		}
		msg += " Work that must happen first: " + strings.Join(keys, ", ") + "."
	}
	return msg
}
