package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"ptm/internal/landing"
	"ptm/internal/store"
)

// landAfterDone hands each task a successful ptm_done completed to the Lander, which lands
// the integration branches of the parents it closed (PTM-533). It needs the caller's agent
// name, for the ptm-link machine that does the git work, and runs in the background.
func (s *Server) landAfterDone(ctx context.Context, name string, args json.RawMessage, rec callRecord) {
	if s.opts.Lander == nil || !rec.OK {
		return
	}
	tool := name
	if repl, ok := s.replacedBy[name]; ok {
		tool = repl
	}
	if tool != "ptm_done" {
		return
	}
	var in struct {
		Task  string `json:"task"`
		Items []struct {
			Task string `json:"task"`
		} `json:"items"`
	}
	_ = json.Unmarshal(args, &in)
	agent := strings.TrimSpace(store.AgentFrom(ctx)) // takeAgent moved it out of args
	if agent == "" {
		return
	}
	ag, err := s.store.GetAgent(ctx, agent)
	if err != nil || ag.Machine == "" || (s.opts.MachineLinked != nil && !s.opts.MachineLinked(ag.Machine)) {
		return
	}
	repo := ""
	if p, err := s.store.GetProject(ctx, ag.ProjectKey); err == nil {
		repo = p.RootPath
	}
	keys := []string{in.Task}
	for _, it := range in.Items {
		keys = append(keys, it.Task)
	}
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			s.opts.Lander.Go(landing.Request{Project: ag.ProjectKey, Task: k, Machine: ag.Machine, Agent: ag.Name, RepoDir: repo})
		}
	}
}
