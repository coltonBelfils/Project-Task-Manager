package mcp

import (
	"fmt"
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
// PTM-409), since only the worker-mode profile has ptm_finish. Notes are those sharing a file
// or tag with the task, in full; ancestors, dependents and references are left out.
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
	return b.String()
}
