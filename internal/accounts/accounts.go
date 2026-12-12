// Package accounts is the client-side view of ptm's user and token management: one Service
// interface with a local implementation (the CLI's own database, acting as the built-in local
// user) and an HTTP implementation for a hosted server's /v1 API. Policy is always enforced
// where the data lives, by store.Accounts.
package accounts

import (
	"context"
	"database/sql"

	"ptm/internal/model"
	"ptm/internal/store"
)

// CreateUserRequest is the body of POST /v1/users.
type CreateUserRequest struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name,omitempty"`
	Admin       bool   `json:"admin,omitempty"`
}

// UpdateUserRequest is the body of PATCH /v1/users/{user}; omitted fields are unchanged.
type UpdateUserRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	Admin       *bool   `json:"admin,omitempty"`
	Disabled    *bool   `json:"disabled,omitempty"`
}

// CreateTokenRequest is the body of POST /v1/users/{user}/tokens. TTL is "30d", "720h" or
// empty for a token that does not expire.
//
// WorkerTask makes a worker token (PTM-335) for that task of the caller's: it opens only
// /mcp?worker=<task>, as Agent (default worker-<task>), and lives 24h by default, 7d at most.
type CreateTokenRequest struct {
	Name       string `json:"name,omitempty"`
	TTL        string `json:"ttl,omitempty"`
	WorkerTask string `json:"worker_task,omitempty"`
	Agent      string `json:"agent,omitempty"`
}

// Service manages users and tokens as some acting user. A handle of "" or "me" means the
// acting user.
type Service interface {
	Me(ctx context.Context) (model.User, error)
	ListUsers(ctx context.Context) ([]model.User, error)
	GetUser(ctx context.Context, handle string) (model.User, error)
	CreateUser(ctx context.Context, in CreateUserRequest) (model.User, error)
	UpdateUser(ctx context.Context, handle string, in UpdateUserRequest) (model.User, error)
	ListTokens(ctx context.Context, handle string) ([]model.APIToken, error)
	CreateToken(ctx context.Context, handle string, in CreateTokenRequest) (model.NewAPIToken, error)
	RevokeToken(ctx context.Context, handle, ref string) (model.APIToken, error)
}

// Local is the Service over a local database, acting as the given user (normally the
// built-in local user, an admin).
type Local struct {
	acc     *store.Accounts
	actorID int64
}

// NewLocal returns a Service over conn acting as the user with actorID.
func NewLocal(conn *sql.DB, actorID int64) *Local {
	return &Local{acc: store.NewAccounts(conn), actorID: actorID}
}

// actor reloads the acting user so policy decisions use current flags.
func (l *Local) actor(ctx context.Context) (model.User, error) {
	return l.acc.UserByID(ctx, l.actorID)
}

func (l *Local) Me(ctx context.Context) (model.User, error) { return l.actor(ctx) }

func (l *Local) ListUsers(ctx context.Context) ([]model.User, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return nil, err
	}
	return l.acc.ListUsers(ctx, actor)
}

func (l *Local) GetUser(ctx context.Context, handle string) (model.User, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return model.User{}, err
	}
	return l.acc.GetUser(ctx, actor, handle)
}

func (l *Local) CreateUser(ctx context.Context, in CreateUserRequest) (model.User, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return model.User{}, err
	}
	return l.acc.CreateUser(ctx, actor, store.CreateUserInput{Handle: in.Handle, DisplayName: in.DisplayName, Admin: in.Admin})
}

func (l *Local) UpdateUser(ctx context.Context, handle string, in UpdateUserRequest) (model.User, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return model.User{}, err
	}
	return l.acc.UpdateUser(ctx, actor, handle, store.UpdateUserInput{DisplayName: in.DisplayName, Admin: in.Admin, Disabled: in.Disabled})
}

func (l *Local) ListTokens(ctx context.Context, handle string) ([]model.APIToken, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return nil, err
	}
	return l.acc.ListTokens(ctx, actor, handle)
}

func (l *Local) CreateToken(ctx context.Context, handle string, in CreateTokenRequest) (model.NewAPIToken, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return model.NewAPIToken{}, err
	}
	ttl, err := store.ParseTTL(in.TTL)
	if err != nil {
		return model.NewAPIToken{}, err
	}
	return l.acc.CreateToken(ctx, actor, handle, store.CreateTokenInput{Name: in.Name, TTL: ttl, WorkerTask: in.WorkerTask, WorkerAgent: in.Agent})
}

func (l *Local) RevokeToken(ctx context.Context, handle, ref string) (model.APIToken, error) {
	actor, err := l.actor(ctx)
	if err != nil {
		return model.APIToken{}, err
	}
	return l.acc.RevokeToken(ctx, actor, handle, ref)
}
