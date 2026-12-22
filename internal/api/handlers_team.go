package api

import (
	"net/http"
	"strings"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

// teamPageMessages is how much chat the team page shows.
const teamPageMessages = 200

func (s *Server) handleGetTeam(w http.ResponseWriter, r *http.Request) {
	st, err := s.st(r).TeamStatus(r.Context(), r.PathValue("key"))
	if err != nil {
		writeAppError(w, err)
		return
	}
	msgs, err := s.st(r).TeamMessages(r.Context(), r.PathValue("key"), 0, teamPageMessages)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, map[string]any{"status": st, "messages": msgs})
}

// handleTeamAction runs one of the user's controls. They act with the user's authority, so
// agents are refused.
func (s *Server) handleTeamAction(w http.ResponseWriter, r *http.Request) {
	var in struct {
		To         string `json:"to"`
		Message    string `json:"message"`
		Agent      string `json:"agent"`
		Branch     string `json:"branch"`
		Task       string `json:"task"`
		WakePaused *bool  `json:"wake_paused"`
		GitFlow    *bool  `json:"git_flow"`
		// MergeStrategy is direct or pr (PTM-472).
		MergeStrategy *string `json:"merge_strategy"`
	}
	err := decodeJSON(w, r, &in)
	if role, _ := actorFromRequest(r); err == nil && role == model.OwnerAgent {
		err = model.NewAppError(model.ErrCodeForbidden, "only the user can do this", "Agents use ptm_team.")
	}
	st, project, action := s.st(r), r.PathValue("key"), r.PathValue("action")
	if err == nil {
		_, err = st.GetProject(r.Context(), project)
	}
	if err == nil {
		switch action {
		case "send":
			_, err = st.SendTeamMessage(r.Context(), store.SendInput{Project: project, To: in.To, Body: in.Message})
		case "settings":
			role, name := actorFromRequest(r)
			err = st.SetTeamSettings(r.Context(), project, in.WakePaused, in.GitFlow, in.MergeStrategy, role, name)
		case "resume":
			err = st.ResumeWaking(r.Context(), in.Agent)
		case "remove":
			err = st.LeaveTeam(r.Context(), in.Agent)
		case "release-task":
			if err = st.RefuseActiveDispatch(r.Context(), project, in.Task, false); err == nil {
				err = st.ReleaseClaim(r.Context(), project, in.Task)
			}
		case "release-turn":
			err = st.ReleaseMergeTurn(r.Context(), in.Agent, in.Branch)
		default:
			err = model.NewAppError(model.ErrCodeNotFound, "unknown team action "+action, "")
		}
	}
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "team_" + action, Key: strings.ToUpper(project)})
	httpcore.WriteData(w, http.StatusOK, map[string]any{"ok": true})
}
