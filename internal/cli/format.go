package cli

import (
	"fmt"
	"strings"

	"ptm/internal/model"
)

func (a *App) renderProjectSummaries(projects []model.ProjectSummary) {
	if len(projects) == 0 {
		if !a.Quiet {
			fmt.Fprintln(a.Out, "No projects found. Create one with: ptm project create \"My App\" --key APP --path .")
		}
		return
	}
	for _, p := range projects {
		if a.Quiet {
			fmt.Fprintln(a.Out, p.Key)
			continue
		}
		arch := ""
		if p.Archived {
			arch = " [ARCHIVED]"
		}
		fmt.Fprintf(a.Out, "%-8s %-24s open:%d leaves:%d/%d(ready:%d) ready(agent):%d user:%d(blk:%d) stale:%d wip:%d done:%d%s\n",
			p.Key, p.Name, p.OpenTasks, p.OpenLeaves, p.TotalLeaves, p.ReadyLeaves, p.ReadyAgent, p.ReadyUser, p.UserBlocking, p.NeedsUpdateCount, p.InProgressCount, p.DoneCount, arch)
		if p.RootPath != "" {
			fmt.Fprintf(a.Out, "         path: %s\n", p.RootPath)
		}
	}
}

func formatTaskBadges(t model.Task) string {
	var badges []string
	if t.OwnerRole == model.OwnerUser {
		badges = append(badges, "[USER]")
	} else {
		badges = append(badges, "[AGENT]")
	}
	if t.Kind != model.KindTask {
		badges = append(badges, "["+strings.ToUpper(string(t.Kind))+"]")
	}
	badges = append(badges, fmt.Sprintf("[P%d]", t.Priority))
	if t.Difficulty != "" {
		badges = append(badges, "[diff:"+string(t.Difficulty)+"]")
	}
	if !t.IsLeaf {
		badges = append(badges, fmt.Sprintf("(%d/%d)", t.ChildrenDone, t.ChildrenTotal))
	}
	if t.NeedsUpdate {
		if t.NeedsUpdateSource == model.StalePropagated && t.NeedsUpdateOriginKey != "" {
			badges = append(badges, fmt.Sprintf("[NEEDS UPDATE<-%s]", t.NeedsUpdateOriginKey))
		} else {
			badges = append(badges, "[NEEDS UPDATE]")
		}
	}
	if len(t.BlockingDeps) > 0 {
		var keys []string
		for _, b := range t.BlockingDeps {
			keys = append(keys, b.Key)
		}
		badges = append(badges, "[BLOCKED:"+strings.Join(keys, ",")+"]")
	} else if t.EffectiveState == model.EffectiveBlockedExternal {
		badges = append(badges, "[BLOCKED:EXT]")
	}
	if t.UnblocksCount > 0 {
		badges = append(badges, fmt.Sprintf("[unblocks:%d]", t.UnblocksCount))
	}
	return strings.Join(badges, " ")
}

func statusIcon(st model.Status) string {
	switch st {
	case model.StatusDone:
		return "[x]"
	case model.StatusInProgress:
		return "[~]"
	case model.StatusBlocked:
		return "[!]"
	case model.StatusCancelled:
		return "[-]"
	default:
		return "[ ]"
	}
}

func (a *App) renderTaskList(tasks []model.Task) {
	if len(tasks) == 0 {
		if !a.Quiet {
			fmt.Fprintln(a.Out, "(no tasks)")
		}
		return
	}
	for _, t := range tasks {
		if a.Quiet {
			fmt.Fprintln(a.Out, t.Key)
			continue
		}
		fmt.Fprintf(a.Out, "%s %-8s %s  %s\n", statusIcon(t.Status), t.Key, t.Title, formatTaskBadges(t))
	}
}

func (a *App) renderTree(nodes []*model.TaskNode) {
	if len(nodes) == 0 {
		fmt.Fprintln(a.Out, "(empty tree)")
		return
	}
	var walk func(n *model.TaskNode, prefix string, isLast bool, isRoot bool)
	walk = func(n *model.TaskNode, prefix string, isLast bool, isRoot bool) {
		branch := ""
		nextPrefix := prefix
		if !isRoot {
			if isLast {
				branch = "└── "
				nextPrefix += "    "
			} else {
				branch = "├── "
				nextPrefix += "│   "
			}
		}
		fmt.Fprintf(a.Out, "%s%s%s %s: %s  %s\n", prefix, branch, statusIcon(n.Status), n.Key, n.Title, formatTaskBadges(n.Task))
		for i, c := range n.Children {
			walk(c, nextPrefix, i == len(n.Children)-1, false)
		}
	}
	for i, n := range nodes {
		walk(n, "", i == len(nodes)-1, true)
	}
}

func (a *App) renderTaskDetail(d model.TaskDetail) {
	t := d.Task
	fmt.Fprintf(a.Out, "%s %s — %s\n", statusIcon(t.Status), t.Key, t.Title)
	fmt.Fprintf(a.Out, "Project: %s | State: %s (effective: %s) | Owner: %s | Kind: %s | Priority: %s | Version: %d",
		t.ProjectKey, t.Status, t.EffectiveState, t.OwnerRole, t.Kind, t.Priority.Label(), t.Version)
	if t.Difficulty != "" {
		fmt.Fprintf(a.Out, " | Difficulty: %s", t.Difficulty)
	}
	fmt.Fprintln(a.Out)
	if t.ParentKey != "" {
		fmt.Fprintf(a.Out, "Parent: %s\n", t.ParentKey)
	}
	if len(t.Tags) > 0 {
		fmt.Fprintf(a.Out, "Tags: %s\n", strings.Join(t.Tags, ", "))
	}
	if len(t.FileRefs) > 0 {
		fmt.Fprintf(a.Out, "Files: %s\n", strings.Join(t.FileRefs, ", "))
	}
	if t.FileScopePolicy != "" {
		fmt.Fprintf(a.Out, "File Scope Policy: %s\n", t.FileScopePolicy)
	}
	if t.NeedsUpdate {
		fmt.Fprintf(a.Out, "NEEDS UPDATE (%s, origin=%s): %s\n", t.NeedsUpdateSource, t.NeedsUpdateOriginKey, t.NeedsUpdateReason)
	}
	if t.BlockedReason != "" {
		fmt.Fprintf(a.Out, "External Blocker: %s\n", t.BlockedReason)
	}
	if w := t.WaitCheck; w != nil && w.LastError != "" {
		fmt.Fprintf(a.Out, "Wait not checked (%d times, last %s): %s\n", w.Failures, w.LastCheckedAt, w.LastError)
	}
	if t.ReviewAfter != "" {
		fmt.Fprintf(a.Out, "Review After: %s\n", t.ReviewAfter)
	}
	if t.Description != "" {
		fmt.Fprintf(a.Out, "\nDescription:\n%s\n", t.Description)
	}
	if t.AcceptanceCriteria != "" {
		fmt.Fprintf(a.Out, "\nAcceptance Criteria:\n%s\n", t.AcceptanceCriteria)
	}
	if len(t.VerifyCmds) > 0 {
		fmt.Fprintln(a.Out, "\nVerify Commands:")
		for _, cmd := range t.VerifyCmds {
			fmt.Fprintf(a.Out, "  $ %s\n", cmd)
		}
	}
	if t.Resolution != "" {
		fmt.Fprintf(a.Out, "\nResolution:\n%s\n", t.Resolution)
	}
	if len(d.Children) > 0 {
		fmt.Fprintf(a.Out, "\nSubtasks (%d/%d done):\n", t.ChildrenDone, t.ChildrenTotal)
		for _, c := range d.Children {
			fmt.Fprintf(a.Out, "  %s %-8s %s %s\n", statusIcon(c.Status), c.Key, c.Title, formatTaskBadges(c))
		}
	}
	if len(d.Dependencies) > 0 {
		fmt.Fprintln(a.Out, "\nDepends On:")
		for _, dep := range d.Dependencies {
			fmt.Fprintf(a.Out, "  %s %-8s %s [%s]\n", statusIcon(dep.Status), dep.Key, dep.Title, dep.OwnerRole)
		}
	}
	if len(d.Dependents) > 0 {
		fmt.Fprintln(a.Out, "\nBlocks:")
		for _, dep := range d.Dependents {
			fmt.Fprintf(a.Out, "  %s %-8s %s [%s]\n", statusIcon(dep.Status), dep.Key, dep.Title, dep.OwnerRole)
		}
	}
	if len(d.References) > 0 || len(d.ReferencedBy) > 0 {
		fmt.Fprintln(a.Out, "\nReferences:")
		for _, r := range d.References {
			fmt.Fprintf(a.Out, "  -> (%s) %-8s %s", r.RelationType, r.ToKey, r.ToTitle)
			if r.Note != "" {
				fmt.Fprintf(a.Out, " — %s", r.Note)
			}
			fmt.Fprintln(a.Out)
		}
		for _, r := range d.ReferencedBy {
			fmt.Fprintf(a.Out, "  <- (%s) %-8s %s", r.RelationType, r.FromKey, r.FromTitle)
			if r.Note != "" {
				fmt.Fprintf(a.Out, " — %s", r.Note)
			}
			fmt.Fprintln(a.Out)
		}
	}
	a.renderStaleRules(d.StaleWhen, d.MakesStale)
	if len(d.Comments) > 0 {
		fmt.Fprintln(a.Out, "\nComments:")
		for _, c := range d.Comments {
			who := string(c.AuthorRole)
			if c.AuthorName != "" {
				who += ":" + c.AuthorName
			}
			fmt.Fprintf(a.Out, "  [%s %s] %s\n", who, c.CreatedAt, c.Body)
		}
	}
}

func (a *App) renderStaleRules(staleWhen, makesStale []model.InvalidationRule) {
	if len(staleWhen)+len(makesStale) == 0 {
		return
	}
	fmt.Fprintln(a.Out, "\nStaleness Rules:")
	line := func(text, reason string) {
		if reason != "" {
			text += " — " + reason
		}
		fmt.Fprintln(a.Out, "  "+text)
	}
	for _, r := range staleWhen {
		line(fmt.Sprintf("goes stale when %s is done (%s)", r.WhenKey, r.WhenTitle), r.Reason)
	}
	for _, r := range makesStale {
		line(fmt.Sprintf("makes %s stale when done (%s)", r.TargetKey, r.TargetTitle), r.Reason)
	}
}

func (a *App) renderContextDossier(c model.ContextDossier) {
	t := c.Task
	fmt.Fprintf(a.Out, "=== CONTEXT: %s (%s) ===\n", t.Key, c.Project.Name)
	fmt.Fprintf(a.Out, "%s %s\n", statusIcon(t.Status), t.Title)
	fmt.Fprintf(a.Out, "State: %s | Owner: %s | Kind: %s | Priority: %s | Leaf: %v",
		t.EffectiveState, t.OwnerRole, t.Kind, t.Priority.Label(), t.IsLeaf)
	if t.Difficulty != "" {
		fmt.Fprintf(a.Out, " | Difficulty: %s", t.Difficulty)
	}
	fmt.Fprintln(a.Out)
	if len(c.Ancestors) > 0 {
		var chain []string
		for _, anc := range c.Ancestors {
			chain = append(chain, fmt.Sprintf("%s (%s)", anc.Key, anc.Title))
		}
		fmt.Fprintf(a.Out, "Ancestors: %s\n", strings.Join(chain, " > "))
	}
	if len(t.FileRefs) > 0 {
		fmt.Fprintf(a.Out, "Files: %s\n", strings.Join(t.FileRefs, ", "))
	}
	if t.FileScopePolicy != "" {
		fmt.Fprintf(a.Out, "File Scope Policy: %s\n", t.FileScopePolicy)
	}
	if t.NeedsUpdate {
		fmt.Fprintf(a.Out, "WARNING NEEDS UPDATE (%s, origin=%s): %s\n", t.NeedsUpdateSource, t.NeedsUpdateOriginKey, t.NeedsUpdateReason)
	}
	if t.Description != "" {
		fmt.Fprintf(a.Out, "\nDescription:\n%s\n", t.Description)
	}
	if t.AcceptanceCriteria != "" {
		fmt.Fprintf(a.Out, "\nAcceptance Criteria:\n%s\n", t.AcceptanceCriteria)
	}
	if len(t.VerifyCmds) > 0 {
		fmt.Fprintln(a.Out, "\nVerify Commands:")
		for _, cmd := range t.VerifyCmds {
			fmt.Fprintf(a.Out, "  $ %s\n", cmd)
		}
	}
	if len(c.OwnDependencies) > 0 || len(c.InheritedDeps) > 0 {
		fmt.Fprintln(a.Out, "\nPrerequisites:")
		for _, d := range c.OwnDependencies {
			fmt.Fprintf(a.Out, "  %s %-8s %s", statusIcon(d.Status), d.Key, d.Title)
			if d.Resolution != "" {
				fmt.Fprintf(a.Out, " | resolution: %s", d.Resolution)
			}
			fmt.Fprintln(a.Out)
		}
		for _, d := range c.InheritedDeps {
			fmt.Fprintf(a.Out, "  %s %-8s %s (inherited via %s)", statusIcon(d.Status), d.Key, d.Title, d.ViaKey)
			if d.Resolution != "" {
				fmt.Fprintf(a.Out, " | resolution: %s", d.Resolution)
			}
			fmt.Fprintln(a.Out)
		}
	}
	if len(c.Children) > 0 {
		fmt.Fprintln(a.Out, "\nDirect Subtasks:")
		a.renderTaskList(c.Children)
	}
	if len(c.Unblocks) > 0 {
		fmt.Fprintln(a.Out, "\nCompleting this unblocks:")
		for _, u := range c.Unblocks {
			fmt.Fprintf(a.Out, "  -> %-8s %s [%s]\n", u.Key, u.Title, u.OwnerRole)
		}
	}
	if len(c.References) > 0 || len(c.ReferencedBy) > 0 {
		fmt.Fprintln(a.Out, "\nReferences:")
		for _, r := range c.References {
			fmt.Fprintf(a.Out, "  -> (%s) %-8s %s %s\n", r.RelationType, r.ToKey, r.ToTitle, r.Note)
		}
		for _, r := range c.ReferencedBy {
			fmt.Fprintf(a.Out, "  <- (%s) %-8s %s %s\n", r.RelationType, r.FromKey, r.FromTitle, r.Note)
		}
	}
	a.renderStaleRules(c.StaleWhen, c.MakesStale)
	if len(c.Comments) > 0 {
		fmt.Fprintln(a.Out, "\nComments:")
		for _, cm := range c.Comments {
			fmt.Fprintf(a.Out, "  [%s] %s\n", cm.AuthorRole, cm.Body)
		}
	}
}

func (a *App) renderNextReport(r model.NextReport) {
	if len(r.BlockingUser) > 0 {
		fmt.Fprintln(a.Out, "ACTION NEEDED FROM USER (blocking downstream work):")
		for _, u := range r.BlockingUser {
			var waiting []string
			for _, w := range u.WaitingTasks {
				waiting = append(waiting, w.Key)
			}
			fmt.Fprintf(a.Out, "  [USER:%s] %-8s %s (blocks %d: %s)\n", strings.ToUpper(string(u.Kind)), u.Key, u.Title, len(waiting), strings.Join(waiting, ", "))
		}
		fmt.Fprintln(a.Out)
	}
	if len(r.PendingTierChanges) > 0 {
		fmt.Fprintln(a.Out, "EXPENSE TIER CHANGES WAITING FOR USER (approve or reject on the dashboard or with ptm_resolve {tier_change, approve, by_user: true}):")
		for _, c := range r.PendingTierChanges {
			from, scope, effort := "?", "global", ""
			if c.FromTier != nil {
				from = fmt.Sprintf("E%d", *c.FromTier)
			}
			if c.ProjectKey != "" {
				scope = c.ProjectKey
			}
			if c.Effort != "" {
				effort = " (" + c.Effort + ")"
			}
			fmt.Fprintf(a.Out, "  #%d %s/%s%s %s -> E%d [%s] evidence: %s\n", c.ID, c.Provider, c.ModelSlug, effort, from, c.ToTier, scope, string(c.Evidence))
		}
		fmt.Fprintln(a.Out)
	}
	if len(r.NeedsUpdate) > 0 {
		fmt.Fprintln(a.Out, "NEEDS UPDATE (refresh spec before executing):")
		a.renderTaskList(r.NeedsUpdate)
		fmt.Fprintln(a.Out)
	}
	if len(r.InProgress) > 0 {
		fmt.Fprintln(a.Out, "IN PROGRESS:")
		a.renderTaskList(r.InProgress)
		if r.Summary != nil && r.Summary.AbandonedClaims > 0 {
			fmt.Fprintf(a.Out, "  (%d with nobody working on it for days: see ptm lint)\n", r.Summary.AbandonedClaims)
		}
		fmt.Fprintln(a.Out)
	}
	if len(r.DueForReview) > 0 {
		fmt.Fprintln(a.Out, "DUE FOR REVIEW (blocked; unblock, push the review date, or cancel):")
		for _, t := range r.DueForReview {
			fmt.Fprintf(a.Out, "  %-8s %s (review after %s: %s)\n", t.Key, t.Title, t.ReviewAfter, t.BlockedReason)
		}
		fmt.Fprintln(a.Out)
	}
	if len(r.PendingLandings) > 0 {
		fmt.Fprintln(a.Out, "WAITING TO LAND (the server does it):")
		for _, l := range r.PendingLandings {
			fmt.Fprintf(a.Out, "  %-8s %s: %s since %s", l.Task, l.Title, l.Branch, l.Since)
			if l.Note != "" {
				fmt.Fprintf(a.Out, " (%s)", l.Note)
			}
			fmt.Fprintln(a.Out)
		}
		fmt.Fprintln(a.Out)
	}
	fmt.Fprintln(a.Out, "READY FOR AGENT:")
	a.renderTaskList(r.ReadyAgent)
	if len(r.OtherUser) > 0 {
		fmt.Fprintln(a.Out, "\nOTHER OPEN USER TASKS:")
		for _, u := range r.OtherUser {
			fmt.Fprintf(a.Out, "  [USER:%s] %-8s %s\n", strings.ToUpper(string(u.Kind)), u.Key, u.Title)
		}
	}
}

func (a *App) renderStaleGroups(groups []model.StaleGroup) {
	if len(groups) == 0 {
		fmt.Fprintln(a.Out, "No tasks marked needs_update.")
		return
	}
	for _, g := range groups {
		if g.Origin != nil {
			fmt.Fprintf(a.Out, "Origin %s: %s (reason: %s)\n", g.Origin.Key, g.Origin.Title, g.Origin.NeedsUpdateReason)
		} else {
			fmt.Fprintln(a.Out, "Origin (unspecified):")
		}
		for _, t := range g.Tasks {
			fmt.Fprintf(a.Out, "  %-8s [%s] %s — %s\n", t.Key, t.NeedsUpdateSource, t.Title, t.NeedsUpdateReason)
		}
	}
}

func (a *App) renderDepTree(root *model.DepTreeNode, dir string) {
	if root == nil {
		return
	}
	label := "Prerequisites of"
	if strings.EqualFold(strings.TrimSpace(dir), "down") {
		label = "Dependents of"
	}
	fmt.Fprintf(a.Out, "%s %s:\n", label, root.Key)
	var walk func(n *model.DepTreeNode, prefix string, isLast bool, isRoot bool)
	walk = func(n *model.DepTreeNode, prefix string, isLast bool, isRoot bool) {
		branch := ""
		nextPrefix := prefix
		if !isRoot {
			if isLast {
				branch = "└── "
				nextPrefix += "    "
			} else {
				branch = "├── "
				nextPrefix += "│   "
			}
		}
		stale := ""
		if n.NeedsUpdate {
			stale = " [NEEDS UPDATE]"
		}
		if n.Repeated {
			fmt.Fprintf(a.Out, "%s%s%s %-8s (shown elsewhere)\n", prefix, branch, statusIcon(n.Status), n.Key)
			return
		}
		if n.Omitted > 0 {
			stale += fmt.Sprintf(" (%d more not shown)", n.Omitted)
		}
		fmt.Fprintf(a.Out, "%s%s%s %-8s %s [%s]%s\n", prefix, branch, statusIcon(n.Status), n.Key, n.Title, n.OwnerRole, stale)
		for i, c := range n.Children {
			walk(c, nextPrefix, i == len(n.Children)-1, false)
		}
	}
	walk(root, "", true, true)
}
