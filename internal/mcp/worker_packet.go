package mcp

import (
	"fmt"
	"sort"
	"strings"

	"ptm/internal/model"
)

const workerStop = "Change only what the file refs cover. Run the verify commands. Then call ptm_finish once with outcome \"done\", " +
	"or \"escalate\" if you cannot complete it, and stop. Do not commit, merge or start other work."

// WorkerPacket is what ptm_task returns to a worker on the worker-mode MCP profile: the
// WorkerBrief and a stop section naming that profile's ptm_finish.
func WorkerPacket(d model.ContextDossier) string {
	return WorkerBrief(d) + "\n## When finished\n" + workerStop + "\n"
}

// WorkerBrief renders the self-contained brief for one leaf task (PTM-255), without a stop
// section: a dispatched run's launch prompt adds the one for its adapter (dispatch.WorkerStop,
// PTM-409), since only the worker-mode profile has ptm_finish. Notes sharing a file or tag
// with the task come in full; every other active note gets one line (noteDigest).
// Ancestors, dependents and references are left out.
func WorkerBrief(d model.ContextDossier) string {
	c := shapeCompactContext(d, true, noteSeer{})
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
	for _, n := range c.Notes {
		notes = append(notes, "### "+n.Title+"\n"+n.Body)
	}
	section("Project notes", strings.Join(notes, "\n\n"))
	shown := map[int64]bool{}
	for _, n := range c.Notes {
		shown[n.ID] = true
	}
	var rest []model.Note
	for _, n := range append(append([]model.Note(nil), d.Notes...), d.OtherNotes...) {
		if !shown[n.ID] {
			rest = append(rest, n)
		}
	}
	section("Other project notes", noteDigest(rest, workerNoteDigestBytes))
	return b.String()
}

// workerNoteDigestBytes caps the worker packet's one-line list of the other project notes
// (PTM-336): enough for about 20 notes at a summary or title each.
const workerNoteDigestBytes = 2048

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
