package mcp

import (
	"fmt"
	"slices"

	"ptm/internal/dossier"
	"ptm/internal/model"
)

const (
	briefMaxChildren  = 50
	briefMaxComments  = 5
	briefCommentRunes = 300
)

// briefTask is ptm_show's default reply for a task with children: its own text in full, its
// children as rows, and its last comments, so that asking about an epic does not return the
// text of everything in it (PTM-894).
type briefTask struct {
	model.TaskDetail
	Children      []model.CompactTask `json:"children"`
	Comments      []model.Comment     `json:"comments"`
	OlderComments int                 `json:"older_comments,omitempty"`
	Truncated     bool                `json:"truncated,omitempty"`
	Hint          string              `json:"hint,omitempty"`
}

// shapeBriefTask returns a task without children as it is.
func shapeBriefTask(d model.TaskDetail) any {
	if len(d.Children) == 0 {
		return d
	}
	out := briefTask{TaskDetail: d}

	// Open children first, then done, then cancelled; each in plan order.
	rank := func(t model.Task) int {
		switch t.Status {
		case model.StatusCancelled:
			return 2
		case model.StatusDone:
			return 1
		}
		return 0
	}
	children := slices.Clone(d.Children)
	slices.SortStableFunc(children, func(a, b model.Task) int { return rank(a) - rank(b) })
	for _, c := range children[:min(len(children), briefMaxChildren)] {
		row := model.CompactTaskOf(c)
		row.ParentKey = "" // the task asked for
		out.Children = append(out.Children, row)
	}
	if n := len(children); n > briefMaxChildren {
		out.Truncated = true
		out.Hint = fmt.Sprintf("%d of %d children shown, open ones first; ptm_find {parent: %q} pages through all of them.", briefMaxChildren, n, d.Key)
	}

	out.Comments = slices.Clone(d.Comments)
	if n := len(out.Comments) - briefMaxComments; n > 0 {
		out.OlderComments, out.Truncated = n, true
		out.Comments = out.Comments[n:]
	}
	for i := range out.Comments {
		body, cut := dossier.ClipRunes(out.Comments[i].Body, briefCommentRunes)
		out.Comments[i].Body = body
		out.Truncated = out.Truncated || cut
	}
	if out.Truncated && out.Hint == "" {
		out.Hint = `ptm_show {detail: "full"} has every comment in full.`
	}
	return out
}
