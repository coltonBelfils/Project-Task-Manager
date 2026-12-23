package mcp

import (
	"ptm/internal/dossier"
	"ptm/internal/model"
)

const workerStop = "Change only what the file refs cover. Run the verify commands. Then call ptm_finish once with outcome \"done\", " +
	"or \"escalate\" if you cannot complete it, and stop. Do not commit, merge or start other work."

// WorkerPacket is what ptm_task returns to a worker on the worker-mode MCP profile: the
// dossier.WorkerBrief and a stop section naming that profile's ptm_finish.
func WorkerPacket(d model.ContextDossier) string {
	return dossier.WorkerBrief(d) + "\n## When finished\n" + workerStop + "\n"
}
