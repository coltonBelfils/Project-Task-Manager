package api

import (
	"context"
	"net/http"
	"strings"

	"ptm/internal/httpcore"
	"ptm/internal/store"
)

const (
	sessionCookie       = "ptm_token"
	sessionCookieMaxAge = 90 * 24 * 60 * 60 // seconds
)

type storeKey struct{}

// st returns the store scoped to the user who sent r.
func (s *Server) st(r *http.Request) *store.Store {
	if st, ok := r.Context().Value(storeKey{}).(*store.Store); ok {
		return st
	}
	if s.noAuth {
		return s.store
	}
	panic("api: request reached a handler without authentication")
}

// authGuard requires a valid API token for everything under /api/ except login and logout,
// and runs the request as that token's user. The static page itself holds no data.
func (s *Server) authGuard(next http.Handler) http.Handler {
	authed := s.auth.Require(false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, user := s.store, httpcore.PrincipalOf(r.Context()).User
		if user.ID != st.UserID() {
			st = store.ForUser(st.DB(), user.ID)
			st.SetWaitChecker(store.DateOnlyWaitChecker{})
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), storeKey{}, st)))
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.noAuth || !strings.HasPrefix(r.URL.Path, "/api/") ||
			r.URL.Path == "/api/v1/login" || r.URL.Path == "/api/v1/logout" {
			next.ServeHTTP(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
}

// handleLogin checks an API token and keeps it in a cookie that page scripts cannot read.
// Revoking the token (ptm token revoke) ends the session.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	token := strings.TrimSpace(body.Token)
	user, err := s.auth.Accounts.Authenticate(r.Context(), token)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.setSessionCookie(w, r, token, sessionCookieMaxAge)
	httpcore.WriteData(w, http.StatusOK, user)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.setSessionCookie(w, r, "", -1)
	httpcore.WriteData(w, http.StatusOK, map[string]any{"logged_out": true})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.proxy.IsHTTPS(r),
	})
}
