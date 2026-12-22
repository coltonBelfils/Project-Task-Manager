package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Dispatch over the ptm-link channel: what a machine can run, and binding the sessions that
// runner.launch starts to their pre-claimed agents. See
// docs/superpowers/specs/2026-12-10-ptm-dispatch-design.md §5.1-5.2.

// serveLinkCapabilities records the capability snapshot ptm-link reports on connect and on
// runner.probe (POST /v1/link/capabilities), and answers with the user's project roots so
// ptm-link can report which of them it has checked out.
func (a *App) serveLinkCapabilities(w http.ResponseWriter, r *http.Request) {
	var in model.MachineCapabilities
	if err := decodeLinkBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	st := store.ForUser(a.conn, principal(r.Context()).ID)
	saved, err := st.UpsertMachineCapabilities(r.Context(), in)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	out := model.LinkCapabilitiesReply{Machine: saved}
	projects, err := st.ListProjectsRaw(r.Context())
	if err != nil {
		a.writeErr(w, err)
		return
	}
	for _, p := range projects {
		if p.RootPath != "" {
			out.Projects = append(out.Projects, model.LinkProject{Key: p.Key, RootPath: p.RootPath})
		}
	}
	httpcore.WriteData(w, http.StatusOK, out)
}

// checkDispatchAllowed refuses a command that starts dispatched work on a machine whose last
// snapshot says it opted out, before the command waits in the queue. ptm-link refuses it too.
func checkDispatchAllowed(ctx context.Context, st *store.Store, machine, kind string) error {
	if !model.StartsDispatchedWork(kind) {
		return nil
	}
	machines, err := st.ListMachineCapabilities(ctx)
	if err != nil {
		return err
	}
	for _, m := range machines {
		if m.Machine == machine && !m.DispatchEnabled {
			return model.NewAppError(model.ErrCodeConflict,
				fmt.Sprintf("%s does not accept dispatched work", machine),
				"Its ptm-link was started with ~/.config/ptm/link-no-dispatch or $PTM_LINK_NO_DISPATCH; pick another machine.")
		}
	}
	return nil
}

// bindLaunchedSession runs when ptm-link reports a successful runner.launch: the new session
// (t3:<threadId>) is bound to the run's pre-claimed agent, and the run records its thread, so
// the session's first hooks join as that agent. Best effort: the launch itself succeeded.
func bindLaunchedSession(ctx context.Context, st *store.Store, cmd model.LinkCommand, res model.LinkCommandResult) error {
	if cmd.Kind != model.LinkCmdRunnerLaunch || !res.OK || len(bytes.TrimSpace(res.Result)) == 0 {
		return nil
	}
	var p model.RunnerLaunchPayload
	if err := json.Unmarshal(payloadOrEmpty(cmd.Payload), &p); err != nil {
		return nil
	}
	var h model.RunnerHandle
	if err := json.Unmarshal(res.Result, &h); err != nil || h.ExternalID == "" {
		return nil
	}
	var errs []string
	if agent := strings.TrimSpace(p.Agent); agent != "" && h.SessionKey != "" {
		thread := ""
		if strings.HasPrefix(h.SessionKey, "t3:") {
			thread = h.ExternalID
		}
		if _, err := st.BindAgentSession(ctx, model.BindSessionRequest{
			Agent: agent, SessionKey: h.SessionKey, Provider: p.Provider, Machine: cmd.Machine,
			Worktree: h.WorktreePath, Thread: thread, ThreadURL: h.ThreadURL,
		}); err != nil {
			errs = append(errs, err.Error())
		}
	}
	runID := cmd.RunID
	if runID == 0 {
		runID = p.RunID
	}
	if runID > 0 && h.Adapter == "t3" {
		patch := model.DispatchRunPatch{ThreadID: &h.ExternalID}
		if h.ThreadURL != "" {
			patch.ThreadURL = &h.ThreadURL
		}
		// Never record the main checkout or the parent branch as the run's own: merging "main"
		// into main from the main checkout is what a thread T3 ran outside its worktree looks
		// like (PTM-413).
		if h.WorktreePath != "" && h.WorktreePath != p.RepoPath {
			patch.WorktreePath = &h.WorktreePath
			if h.Branch != "" && h.Branch != p.ParentBranch {
				patch.TaskBranch = &h.Branch
			}
		}
		if _, err := st.UpdateDispatchRun(ctx, runID, patch); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("bind launched session %s: %s", h.SessionKey, strings.Join(errs, "; "))
	}
	return nil
}

func payloadOrEmpty(raw json.RawMessage) []byte {
	if t := bytes.TrimSpace(raw); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		return t
	}
	return []byte("{}")
}
