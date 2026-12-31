package dossier

import (
	"fmt"
	"sort"
	"strings"

	"ptm/internal/model"
)

// WorkerBrief renders the self-contained brief for a worker executing one leaf task (PTM-255),
// without a stop section: a dispatched run's launch prompt adds the one for its adapter
// (dispatch.WorkerStop, PTM-409), since only the worker-mode profile has ptm_finish.
func WorkerBrief(d model.ContextDossier) string {
	return renderBrief(d, model.NoteAudienceWorker)
}

// ReviewBrief renders the self-contained brief for a read-only reviewer run.
func ReviewBrief(d model.ContextDossier) string {
	return renderBrief(d, model.NoteAudienceReview)
}

// renderBrief filters notes to target audience, showing overlapping notes and pinned notes
// aimed specifically at target in full; other matching active notes appear in the digest.
// Ancestors, dependents and references are left out.
func renderBrief(d model.ContextDossier, target model.NoteAudience) string {
	c, _ := ShapeForAudience(d, true, nil, target)
	t := c.Task
	var b strings.Builder
	fmt.Fprintf(&b, "# %s %s\n", t.Key, t.Title)
	section := func(title, body string) {
		if body = strings.TrimSpace(body); body != "" {
			fmt.Fprintf(&b, "\n## %s\n%s\n", title, body)
		}
	}
	list := func(items []string) string {
		if len(items) == 0 {
			return ""
		}
		return "- " + strings.Join(items, "\n- ")
	}
	section("Task", t.Description)
	section("Acceptance criteria", t.AcceptanceCriteria)
	section("File refs", list(t.FileRefs))
	section("Verify commands", list(t.VerifyCmds))
	section("File scope policy", string(t.FileScopePolicy))
	var pre, comments, notes []string
	for _, p := range c.Prerequisites {
		pre = append(pre, fmt.Sprintf("%s %s [%s]: %s", p.Key, p.Title, p.Status, p.Resolution))
	}
	section("Finished prerequisites", list(pre))
	for _, m := range c.Comments {
		comments = append(comments, fmt.Sprintf("%s %s: %s", m.At, m.Author, m.Body))
	}
	section("Recent comments", list(comments))
	shown := map[int64]bool{}
	for _, n := range c.Notes {
		notes = append(notes, "### "+n.Title+"\n"+n.Body)
		shown[n.ID] = true
	}
	for _, n := range d.Notes {
		if !shown[n.ID] && n.Pinned && n.Audience == target {
			notes = append(notes, "### "+n.Title+"\n"+n.Body)
			shown[n.ID] = true
		}
	}
	section("Project notes", strings.Join(notes, "\n\n"))
	var rest []model.Note
	for _, n := range append(append([]model.Note(nil), d.Notes...), d.OtherNotes...) {
		if !shown[n.ID] && n.Audience.Matches(target) {
			rest = append(rest, n)
		}
	}
	section("Other project notes", noteDigest(rest, noteDigestBytes))
	return b.String()
}

// noteDigestBytes caps the brief's one-line list of the other project notes
// (PTM-336): enough for about 20 notes at a summary or title each.
const noteDigestBytes = 2048

// noteDigest lists notes one per line as "- #id summary" (the title when there is no
// summary), pinned first, then most recently updated, within budget bytes. Lines that do not
// fit are counted in a closing "- (+N more)" line, which the budget also covers.
func noteDigest(notes []model.Note, budget int) string {
	if len(notes) == 0 {
		return ""
	}
	sorted := append([]model.Note(nil), notes...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if a.UpdatedAt != b.UpdatedAt {
			return a.UpdatedAt > b.UpdatedAt
		}
		return a.ID > b.ID
	})
	lines := make([]string, len(sorted))
	for i, n := range sorted {
		text := strings.TrimSpace(n.Summary)
		if text == "" {
			text = strings.TrimSpace(n.Title)
		}
		lines[i] = fmt.Sprintf("- #%d %s", n.ID, strings.Join(strings.Fields(text), " "))
	}
	size := func(k int) int { // bytes of lines[:k] joined, plus the "more" line if any are left
		total := 0
		for _, l := range lines[:k] {
			total += len(l) + 1
		}
		if k < len(lines) {
			total += len(fmt.Sprintf("- (+%d more)", len(lines)-k)) + 1
		}
		return total - 1
	}
	k := 0
	for k < len(lines) && size(k+1) <= budget {
		k++
	}
	out := strings.Join(lines[:k], "\n")
	if k < len(lines) {
		if out != "" {
			out += "\n"
		}
		out += fmt.Sprintf("- (+%d more)", len(lines)-k)
	}
	return out
}
