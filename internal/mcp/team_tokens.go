package mcp

import (
	"context"
	"net/url"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// The token actions of ptm_team, for servers with accounts.

// workerToken mints a worker token for one of the caller's leaf tasks (PTM-335). The reply
// carries the token once, with the MCP URL a hand-set-up worker connects to.
func (s *Server) workerToken(ctx context.Context, in teamActionInput) (any, error) {
	if s.opts.WorkerTokens == nil {
		return nil, model.NewAppError(model.ErrCodeValidation, "worker tokens need the ptm server",
			"Connect to the hosted ptm server's /mcp and ask again.")
	}
	if strings.TrimSpace(in.Task) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "task is required for worker_token", "")
	}
	project := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	_, key, err := s.store.ResolveTaskRef(ctx, project, in.Task)
	if err != nil {
		return nil, err
	}
	ttl, err := store.ParseTTL(in.TTL)
	if err != nil {
		return nil, err
	}
	tok, err := s.opts.WorkerTokens(ctx, store.WorkerTokenInput{TaskKey: key, Agent: in.Name, TTL: ttl})
	if err != nil {
		return nil, err
	}
	path := "/mcp?worker=" + url.QueryEscape(tok.WorkerTask) + "&agent=" + url.QueryEscape(tok.WorkerAgent)
	return map[string]any{
		"token":      tok.Token,
		"id":         tok.ID,
		"prefix":     tok.Prefix,
		"task":       tok.WorkerTask,
		"agent":      tok.WorkerAgent,
		"expires_at": tok.ExpiresAt,
		"mcp_url":    strings.TrimRight(s.opts.PublicURL, "/") + path,
		"note": "Shown only once. Give the worker this token as \"Authorization: Bearer <token>\" and the mcp_url: " +
			"it opens only this task's ptm_task and ptm_finish, as this agent, and stops working when it expires or the task is done, cancelled or deleted. " +
			"It is listed with your API tokens and can be revoked there by its prefix.",
	}, nil
}

// errTokensNeedServer is the reply to tokens and revoke_token where there is no account
// store (stdio): API tokens live on the ptm server.
func errTokensNeedServer() error {
	return model.NewAppError(model.ErrCodeValidation, "API tokens live on the ptm server",
		"Connect to the hosted ptm server's /mcp and ask again.")
}

// listTokens lists the caller's API tokens, worker tokens included (PTM-496).
func (s *Server) listTokens(ctx context.Context) (any, error) {
	if s.opts.ListTokens == nil {
		return nil, errTokensNeedServer()
	}
	toks, err := s.opts.ListTokens(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tokens": toks, "count": len(toks),
		"note": `Revoke one with ptm_team {action: "revoke_token", token: <id or prefix>}.`}, nil
}

// revokeToken revokes one of the caller's API tokens by ID or prefix (PTM-496).
func (s *Server) revokeToken(ctx context.Context, ref string) (any, error) {
	if s.opts.RevokeToken == nil {
		return nil, errTokensNeedServer()
	}
	if strings.TrimSpace(ref) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "token is required for revoke_token",
			`Pass the token's ID or prefix, from ptm_team {action: "tokens"}.`)
	}
	tok, err := s.opts.RevokeToken(ctx, ref)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "token": tok}, nil
}
