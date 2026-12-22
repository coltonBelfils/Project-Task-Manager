package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"ptm/internal/accounts"
	"ptm/internal/model"
	"ptm/internal/store"
)

// maxAPIBodyBytes caps /v1 JSON request bodies.
const maxAPIBodyBytes = 64 << 10

// maxLinkBodyBytes caps what ptm-link sends: command results, capabilities and team calls,
// which may name every file of a large merge.
const maxLinkBodyBytes = model.MaxLinkResultBytes + 1<<20

// decodeBody reads a JSON object from the request into v, rejecting unknown fields.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeBodyMax(w, r, v, maxAPIBodyBytes)
}

// decodeLinkBody is decodeBody for the endpoints ptm-link calls.
func decodeLinkBody(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeBodyMax(w, r, v, maxLinkBodyBytes)
}

func decodeBodyMax(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid JSON body: %v", err), "")
	}
	if dec.More() {
		return model.NewAppError(model.ErrCodeValidation, "invalid JSON body: trailing data", "")
	}
	return nil
}

func (a *App) serveMe(w http.ResponseWriter, r *http.Request) {
	writeData(w, http.StatusOK, principal(r.Context()))
}

func (a *App) serveListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := a.accounts.ListUsers(r.Context(), principal(r.Context()))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, users)
}

func (a *App) serveCreateUser(w http.ResponseWriter, r *http.Request) {
	var in accounts.CreateUserRequest
	if err := decodeBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	u, err := a.accounts.CreateUser(r.Context(), principal(r.Context()),
		store.CreateUserInput{Handle: in.Handle, DisplayName: in.DisplayName, Admin: in.Admin})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusCreated, u)
}

func (a *App) serveGetUser(w http.ResponseWriter, r *http.Request) {
	u, err := a.accounts.GetUser(r.Context(), principal(r.Context()), r.PathValue("user"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, u)
}

func (a *App) serveUpdateUser(w http.ResponseWriter, r *http.Request) {
	var in accounts.UpdateUserRequest
	if err := decodeBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	u, err := a.accounts.UpdateUser(r.Context(), principal(r.Context()), r.PathValue("user"),
		store.UpdateUserInput{DisplayName: in.DisplayName, Admin: in.Admin, Disabled: in.Disabled})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, u)
}

func (a *App) serveListTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := a.accounts.ListTokens(r.Context(), principal(r.Context()), r.PathValue("user"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, tokens)
}

func (a *App) serveCreateToken(w http.ResponseWriter, r *http.Request) {
	var in accounts.CreateTokenRequest
	if err := decodeBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	ttl, err := store.ParseTTL(in.TTL)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	tok, err := a.accounts.CreateToken(r.Context(), principal(r.Context()), r.PathValue("user"),
		store.CreateTokenInput{Name: in.Name, TTL: ttl, WorkerTask: in.WorkerTask, WorkerAgent: in.Agent})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusCreated, tok)
}

func (a *App) serveRevokeToken(w http.ResponseWriter, r *http.Request) {
	tok, err := a.accounts.RevokeToken(r.Context(), principal(r.Context()), r.PathValue("user"), r.PathValue("token"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, tok)
}
