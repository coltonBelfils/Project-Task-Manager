package remote

import (
	"net/http"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) originOnly(next http.HandlerFunc) http.Handler {
	origins := httpcore.Guard{AllowedOrigins: a.cfg.AllowedOrigins}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := origins.Check(r); err != nil {
			a.writeErr(w, err)
			return
		}
		next(w, r)
	})
}

// serveStartEnrollment handles POST /v1/link/enroll (unauthenticated, rate-limited).
func (a *App) serveStartEnrollment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Machine string `json:"machine"`
		OS      string `json:"os"`
		Arch    string `json:"arch"`
	}
	if err := decodeBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	res, err := a.accounts.CreateEnrollment(r.Context(), store.CreateEnrollmentInput{
		Machine:    in.Machine,
		OS:         in.OS,
		Arch:       in.Arch,
		ClientAddr: a.proxy().ClientAddr(r),
	})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if a.cfg.WebURL != "" {
		res.ApproveURL = a.cfg.WebURL + "/inbox?enroll=" + res.UserCode
	}
	httpcore.WriteData(w, http.StatusCreated, res)
}

// servePollEnrollment handles POST /v1/link/enroll/poll (unauthenticated; poll_token in body).
func (a *App) servePollEnrollment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PollToken string `json:"poll_token"`
	}
	if err := decodeBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	res, err := a.accounts.PollAndClaimEnrollment(r.Context(), in.PollToken)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, res)
}

// serveListEnrollments handles GET /v1/link/enrollments (admin only).
func (a *App) serveListEnrollments(w http.ResponseWriter, r *http.Request) {
	list, err := a.accounts.ListPendingEnrollments(r.Context(), principal(r.Context()))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, list)
}

// serveApproveEnrollment handles POST /v1/link/enrollments/{ref}/approve (admin only).
func (a *App) serveApproveEnrollment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TokenName string `json:"token_name"`
		User      string `json:"user"`
	}
	if r.ContentLength != 0 {
		if err := decodeBody(w, r, &in); err != nil {
			a.writeErr(w, err)
			return
		}
	}
	e, err := a.accounts.ApproveEnrollment(r.Context(), principal(r.Context()), r.PathValue("ref"), in.TokenName, in.User)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, e)
}

// serveDenyEnrollment handles POST /v1/link/enrollments/{ref}/deny (admin only).
func (a *App) serveDenyEnrollment(w http.ResponseWriter, r *http.Request) {
	e, err := a.accounts.DenyEnrollment(r.Context(), principal(r.Context()), r.PathValue("ref"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, e)
}

// Keep unused import check clean if model is referenced only by docs.
var _ = model.EnrollPending
