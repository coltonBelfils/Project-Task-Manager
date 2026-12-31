package dispatch

import (
	"fmt"

	"ptm/internal/model"
)

const (
	// optFinish and finishReview are the openai_compat runner's OptFinish option and its review
	// value (internal/link/runner): a reviewer's finish tool takes verdict, reasons and changes.
	optFinish    = "finish"
	finishReview = "review"
)

// WorkerStop is the "When finished" section of a dispatched worker's launch prompt: how a worker
// on adapter ends its run, naming only tools that worker has (PTM-409).
//
//   - openai_compat: ptm-link's tool loop gives the model a finish tool.
//   - every other adapter (t3 and the harness CLIs) runs a normal agent session with the full
//     ptm MCP and ptm-link hooks: there is no ptm_finish, and the turn ending is the report
//     (ptm-link's Stop hook → WorkerFinished), so the worker stops; to give up it escalates
//     with ptm_update, which ptm routes to the run. ptm_done on a dispatched task is refused.
func WorkerStop(adapter, task string) string {
	if adapter == model.AdapterOpenAICompat {
		return "Change only what the file refs cover. Run the verify commands. Then call finish once with outcome \"done\" and a short report, " +
			"or \"escalate\" if you cannot complete it. Do not commit, merge or start other work."
	}
	return fmt.Sprintf("Change only what the file refs cover. Run the verify commands. Then end your turn with a short report of what you changed "+
		"and how you checked it: ptm verifies, commits, merges and completes the task. Do not call ptm_done, commit, merge or start other work. "+
		"If you cannot complete it, call ptm_update {task: %q, action: \"escalate\", reason} and stop.", task)
}

// WorkerStopReadOnly is the "When finished" section for a read-only verification run.
func WorkerStopReadOnly(adapter, task string) string {
	if adapter == model.AdapterOpenAICompat {
		return "Do not edit, create, delete, commit, or merge any files. Inspect the code and run read-only checks. " +
			"Then call finish once with outcome \"done\" and your detailed findings, or \"escalate\" if you cannot complete the check."
	}
	return fmt.Sprintf("Do not edit, create, delete, commit, or merge any files. Inspect the code and run read-only checks. "+
		"Then end your turn with your detailed findings (which ptm records on the task resolution). Do not call ptm_done or start other work. "+
		"If you cannot complete the check, call ptm_update {task: %q, action: \"escalate\", reason} and stop.", task)
}

// consultStop tells a read-only consult how to hand in its report.
func consultStop(adapter string) string {
	if adapter == model.AdapterOpenAICompat {
		return "Finish with finish (outcome done)."
	}
	return "Finish by ending your turn; do not call ptm_done or ptm_update."
}
