package httpcore

import (
	"context"
	"net/http"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Auth finds out who a request runs as.
type Auth struct {
	Accounts *store.Accounts
	// Cookie names the login cookie of a server with pages; "" accepts only a bearer token.
	Cookie string
	// AllowNoAuth runs every request as the local user: only for loopback-only listeners.
	AllowNoAuth bool
	// Logf gets internal errors, whose details the client does not.
	Logf func(string, ...any)
}

// Principal is who a request runs as: a user, and for a worker token the one task it is for.
type Principal struct {
	User   model.User
	Worker *store.WorkerScope
}

type principalKey struct{}

// PrincipalOf returns who a request that passed Require runs as.
func PrincipalOf(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}

// BearerToken returns the token of an "Authorization: Bearer <token>" header (the scheme is
// case-insensitive), or "" if the header is missing or uses another scheme.
func BearerToken(r *http.Request) string {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}

// token returns the request's API token. A request that sends an Authorization header is judged
// by it alone.
func (a Auth) token(r *http.Request) string {
	if a.Cookie != "" && strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		if c, err := r.Cookie(a.Cookie); err == nil {
			return c.Value
		}
	}
	return BearerToken(r)
}

// Authenticate returns who r runs as.
func (a Auth) Authenticate(r *http.Request) (p Principal, err error) {
	if a.AllowNoAuth {
		p.User, err = a.Accounts.UserByID(r.Context(), store.LocalUserID)
		return p, err
	}
	tok := a.token(r)
	if tok == "" {
		return p, model.NewAppError(model.ErrCodeUnauthorized, "missing API token", `Send "Authorization: Bearer ptm_...".`)
	}
	p.User, p.Worker, err = a.Accounts.AuthenticateScoped(r.Context(), tok)
	return p, err
}

// ErrWorkerScope refuses a worker token (PTM-335) something outside its task.
func ErrWorkerScope(msg string) error {
	return model.NewAppError(model.ErrCodeAccessDenied, msg,
		"A worker token opens only /mcp?worker=<its task>, as its own agent; use your own token for anything else.")
}

// Require runs next as the user whose token the request carries (PrincipalOf). A worker token is
// refused unless allowWorker, for a handler that enforces the token's scope itself.
func (a Auth) Require(allowWorker bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Authenticate(r)
		if err == nil && p.Worker != nil && !allowWorker {
			err = ErrWorkerScope("worker tokens can only open their task's worker profile")
		}
		if err != nil {
			if model.HTTPStatusFor(err) == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="ptm"`)
			}
			WriteError(w, err, a.Logf)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}
