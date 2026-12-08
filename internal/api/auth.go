package api

import (
	"context"
	"net/http"
	"strings"

	"ptm/internal/model"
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

// requestToken returns the API token from the Authorization header, or else the login cookie.
func requestToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		scheme, tok, _ := strings.Cut(h, " ")
		if !strings.EqualFold(scheme, "Bearer") {
			return ""
		}
		return strings.TrimSpace(tok)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		return c.Value
	}
	return ""
}

func (s *Server) authenticate(r *http.Request, token string) (model.User, error) {
	return store.NewAccounts(s.store.DB()).Authenticate(r.Context(), token)
}

// authGuard requires a valid API token for everything under /api/ except login and logout,
// and runs the request as that token's user. The static page itself holds no data.
func (s *Server) authGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.noAuth || !strings.HasPrefix(r.URL.Path, "/api/") ||
			r.URL.Path == "/api/v1/login" || r.URL.Path == "/api/v1/logout" {
			next.ServeHTTP(w, r)
			return
		}
		user, err := s.authenticate(r, requestToken(r))
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ptm"`)
			writeAppError(w, err)
			return
		}
		st := s.store
		if user.ID != st.UserID() {
			st = store.ForUser(st.DB(), user.ID)
			st.SetWaitChecker(store.DateOnlyWaitChecker{})
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), storeKey{}, st)))
	})
}

// handleLogin checks an API token and keeps it in a cookie that page scripts cannot read.
// Revoking the token (ptm token revoke) ends the session.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	token := strings.TrimSpace(body.Token)
	user, err := s.authenticate(r, token)
	if err != nil {
		writeAppError(w, err)
		return
	}
	setSessionCookie(w, r, token, sessionCookieMaxAge)
	writeJSON(w, http.StatusOK, user)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	setSessionCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{"logged_out": true})
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// Behind an HTTPS proxy such as Tailscale Serve the request itself is plain HTTP.
		Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
}
