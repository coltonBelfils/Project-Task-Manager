package api

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strings"
	"syscall"

	"ptm/internal/config"
	"ptm/internal/httpcore"
	"ptm/internal/listen"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Server exposes the /api/v1 REST endpoints, SSE stream, and static Web UI assets.
type Server struct {
	store       *store.Store
	broadcaster *Broadcaster
	webFS       fs.FS
	mux         *http.ServeMux
	anyHost     bool
	auth        httpcore.Auth
	proxy       httpcore.Proxy
	noAuth      bool // tests only: run every request as store's user
}

// NewServer constructs an HTTP Server without starting a background listener.
func NewServer(st *store.Store, webFS fs.FS) *Server {
	s := &Server{
		store:       st,
		broadcaster: NewBroadcaster(),
		webFS:       webFS,
		mux:         http.NewServeMux(),
		auth:        httpcore.Auth{Accounts: store.NewAccounts(st.DB()), Cookie: sessionCookie, Logf: log.Printf},
	}
	s.registerRoutes()
	return s
}

// Handler returns the HTTP handler for testing or serving.
func (s *Server) Handler() http.Handler {
	return httpcore.SecurityHeaders(s.originGuard(s.authGuard(actorGuard(s.mux))))
}

// actorGuard rejects an X-PTM-Actor header other than agent or user (PTM-64); without it a
// typo silently ran the request as the user, bypassing agent guardrails.
func actorGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-PTM-Actor"))); v != "" && v != string(model.OwnerAgent) && v != string(model.OwnerUser) {
			badRequest(w, fmt.Sprintf("invalid X-PTM-Actor %q", r.Header.Get("X-PTM-Actor")), "Valid values: agent, user.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// AllowAnyHost disables the loopback Host check. Serve uses it only when the user explicitly
// binds to a non-loopback address; the Origin and Content-Type checks still apply.
func (s *Server) AllowAnyHost() {
	s.anyHost = true
}

// originGuard refuses requests that pages of other sites send, and API writes that are not JSON.
func (s *Server) originGuard(next http.Handler) http.Handler {
	origins := httpcore.Guard{SameOrigin: true, LoopbackOnly: !s.anyHost}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := origins.Check(r); err != nil {
			writeAppError(w, err)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if err := httpcore.CheckJSONBody(r); err != nil {
				httpcore.WriteErrorStatus(w, http.StatusUnsupportedMediaType, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// TrustProxy believes the X-Forwarded-* headers of any peer, not only of proxies on this
// computer.
func (s *Server) TrustProxy(trust bool) { s.proxy.Trust = trust }

// Broadcaster returns the SSE broadcaster.
func (s *Server) Broadcaster() *Broadcaster {
	return s.broadcaster
}

// Serve runs the HTTP server with SSE background polling and graceful SIGINT/SIGTERM shutdown.
func Serve(ctx context.Context, st *store.Store, embeddedFS fs.FS, host string, port int, webDir string, openBrowser bool) error {
	var assets fs.FS = embeddedFS
	if strings.TrimSpace(webDir) != "" {
		assets = os.DirFS(webDir)
	}

	srv := NewServer(st, assets)
	if !httpcore.IsLoopbackHost(strings.Trim(host, "[]")) {
		srv.AllowAnyHost()
	}
	trust, err := config.ParseBoolEnv(config.EnvTrustProxy)
	if err != nil {
		return err
	}
	srv.TrustProxy(trust)
	fmt.Fprintln(os.Stderr, "Sign in with an API token; create one with `ptm token create --name web`.")
	pollCtx, cancelPoll := context.WithCancel(ctx)
	defer cancelPoll()
	StartDataVersionPoller(pollCtx, st, srv.broadcaster)

	addr := net.JoinHostPort(strings.Trim(host, "[]"), fmt.Sprint(port))
	ln, err := listen.TCP(ctx, addr, func(format string, args ...any) { fmt.Fprintf(os.Stderr, "ptm serve: "+format+"\n", args...) })
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	displayURL := formatServeURL(ln.Addr().String())
	fmt.Printf("Starting ptm web server at %s\n", displayURL)

	httpSrv := &http.Server{Handler: srv.Handler()}
	httpSrv.RegisterOnShutdown(srv.broadcaster.Close) // open event streams would hold up the shutdown

	if openBrowser {
		openURL(displayURL)
	}

	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	return httpcore.Serve(sigCtx, ln, httpSrv)
}

func formatServeURL(boundAddr string) string {
	h, p, err := net.SplitHostPort(boundAddr)
	if err != nil {
		return "http://" + boundAddr
	}
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	} else if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	return fmt.Sprintf("http://%s:%s", h, p)
}

func openURL(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", url)
	default:
		return
	}
	_ = cmd.Start()
}

func (s *Server) registerRoutes() {
	// Sign-in (the only API routes that work without a token)
	s.mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/logout", s.handleLogout)

	// Projects
	s.mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/v1/projects", s.handleCreateProject)
	s.mux.HandleFunc("GET /api/v1/projects/{key}", s.handleGetProject)
	s.mux.HandleFunc("PATCH /api/v1/projects/{key}", s.handleUpdateProject)

	// Project-scoped queries & task creation
	s.mux.HandleFunc("GET /api/v1/projects/{key}/tasks", s.handleListProjectTasks)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/tasks", s.handleCreateTask)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/tasks/batch", s.handleBatchCreateTasks)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/tree", s.handleGetProjectTree)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/graph", s.handleGetProjectGraph)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/next", s.handleGetProjectNext)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/stale", s.handleGetProjectStale)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/lint", s.handleGetProjectLint)

	// Project notes
	s.mux.HandleFunc("GET /api/v1/projects/{key}/notes", s.handleListNotes)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes", s.handleAddNote)
	s.mux.HandleFunc("PATCH /api/v1/projects/{key}/notes/{id}", s.handleUpdateNote)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes/{id}/archive", s.handleArchiveNote(true))
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes/{id}/restore", s.handleArchiveNote(false))
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes/{id}/mute", s.handleMuteGlobalNote(true))
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes/{id}/unmute", s.handleMuteGlobalNote(false))

	// Global (owner-scoped) notes
	s.mux.HandleFunc("GET /api/v1/notes", s.handleListGlobalNotes)
	s.mux.HandleFunc("POST /api/v1/notes", s.handleAddGlobalNote)
	s.mux.HandleFunc("PATCH /api/v1/notes/{id}", s.handleUpdateGlobalNote)
	s.mux.HandleFunc("POST /api/v1/notes/{id}/archive", s.handleArchiveGlobalNote(true))
	s.mux.HandleFunc("POST /api/v1/notes/{id}/restore", s.handleArchiveGlobalNote(false))
	s.mux.HandleFunc("POST /api/v1/notes/{id}/reset", s.handleResetBuiltinNote)

	// Tasks
	s.mux.HandleFunc("GET /api/v1/tasks/{key}", s.handleGetTask)
	s.mux.HandleFunc("PATCH /api/v1/tasks/{key}", s.handleUpdateTask)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{key}", s.handleDeleteTask)
	s.mux.HandleFunc("GET /api/v1/tasks/{key}/context", s.handleGetTaskContext)
	s.mux.HandleFunc("GET /api/v1/tasks/{key}/why-blocked", s.handleWhyBlocked)

	// Task actions
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/start", s.handleStartTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/done", s.handleDoneTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/resolve", s.handleResolveTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/block", s.handleBlockTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/unblock", s.handleUnblockTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/cancel", s.handleCancelTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/reopen", s.handleReopenTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/review", s.handleReviewTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/move", s.handleMoveTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/split", s.handleSplitTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/comments", s.handleAddComment)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/flag-update", s.handleFlagUpdate)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/clear-update", s.handleClearUpdate)

	// Relations
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/dependencies", s.handleAddDependency)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{key}/dependencies/{depKey}", s.handleRemoveDependency)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/references", s.handleAddReference)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{key}/references", s.handleRemoveReference)
	s.mux.HandleFunc("GET /api/v1/tasks/{key}/invalidation-rules", s.handleListRules)
	s.mux.HandleFunc("POST /api/v1/tasks/{key}/invalidation-rules", s.handleAddRule)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{key}/invalidation-rules/{whenKey}", s.handleRemoveRule)

	// Global queues, search, activity, SSE
	s.mux.HandleFunc("GET /api/v1/user-queue", s.handleUserQueue)
	s.mux.HandleFunc("GET /api/v1/stale", s.handleGlobalStale)
	s.mux.HandleFunc("GET /api/v1/search", s.handleSearch)
	s.mux.HandleFunc("GET /api/v1/activity", s.handleActivity)
	s.mux.HandleFunc("GET /api/v1/efficiency", s.handleEfficiency)
	s.mux.HandleFunc("GET /api/v1/cost", s.handleCostReport)
	s.mux.HandleFunc("GET /api/v1/model-prices", s.handleModelPrices)
	s.mux.HandleFunc("PUT /api/v1/model-prices", s.handleSaveModelPrice)
	s.mux.HandleFunc("DELETE /api/v1/model-prices", s.handleDeleteModelPrice)
	s.mux.HandleFunc("GET /api/v1/expense-tier-changes", s.handleExpenseTierChanges)
	s.mux.HandleFunc("GET /api/v1/band-changes", s.handleBandChanges)
	s.mux.HandleFunc("GET /api/v1/ladder-changes", s.handleLadderChanges)
	s.mux.HandleFunc("POST /api/v1/band-changes/recalibrate", s.handleRecalibrateBands)
	s.mux.HandleFunc("POST /api/v1/expense-tier-changes/recalibrate", s.handleRecalibrateExpenseTiers)
	s.mux.HandleFunc("POST /api/v1/expense-tier-changes/{id}/decision", s.handleDecideExpenseTierChange)
	s.mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// Dispatch (spec §5.8): writes are the user's and become dispatch requests the MCP server runs
	s.mux.HandleFunc("GET /api/v1/projects/{key}/dispatch/info", s.handleDispatchInfo)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/dispatch/plan", s.handleDispatchPlan)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/dispatch/runs", s.handleListDispatchRuns)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/dispatch/runs", s.handleCreateDispatchRuns)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/dispatch/requests", s.handleListDispatchRequests)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/dispatch/settings", s.handleGetDispatchSettings)
	s.mux.HandleFunc("PATCH /api/v1/projects/{key}/dispatch/settings", s.handlePatchDispatchSettings)
	s.mux.HandleFunc("GET /api/v1/dispatch/runs", s.handleListDispatchRuns)
	s.mux.HandleFunc("GET /api/v1/dispatch/runs/{id}", s.handleGetDispatchRun)
	s.mux.HandleFunc("POST /api/v1/dispatch/runs/{id}/{action}", s.handleDispatchRunAction)
	s.mux.HandleFunc("GET /api/v1/dispatch/machines", s.handleDispatchMachines)
	s.mux.HandleFunc("GET /api/v1/dispatch/models", s.handleDispatchModels)
	s.mux.HandleFunc("PUT /api/v1/dispatch/models", s.handleSaveDispatchModel)
	s.mux.HandleFunc("DELETE /api/v1/dispatch/models/{id}", s.handleDeleteDispatchModel)

	// Agents working together in a project
	s.mux.HandleFunc("GET /api/v1/projects/{key}/team", s.handleGetTeam)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/team/{action}", s.handleTeamAction)

	// Agent feedback about ptm that waits for review
	s.mux.HandleFunc("GET /api/v1/feedback", s.handleListFeedback)

	// Static Web UI + SPA fallback (and JSON 404 for unknown /api/ paths across all methods)
	s.mux.HandleFunc("/", s.handleStatic)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeAppError(w, model.NewAppError(model.ErrCodeNotFound, "API endpoint not found", ""))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.webFS == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body><h1>ptm API running</h1></body></html>"))
		return
	}

	reqPath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if reqPath == "" || reqPath == "." {
		reqPath = "index.html"
	}

	f, err := s.webFS.Open(reqPath)
	if err != nil {
		// SPA fallback to index.html for unknown client routes.
		if !strings.Contains(path.Base(reqPath), ".") {
			reqPath = "index.html"
			f, err = s.webFS.Open(reqPath)
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	rs, ok := f.(io.ReadSeeker)
	if ok {
		http.ServeContent(w, r, path.Base(reqPath), info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "read asset failed", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(data)
}

func actorFromRequest(r *http.Request) (model.OwnerRole, string) {
	role := model.OwnerUser
	if hdr := strings.ToLower(strings.TrimSpace(r.Header.Get("X-PTM-Actor"))); hdr == string(model.OwnerAgent) {
		role = model.OwnerAgent
	}
	name := strings.TrimSpace(r.Header.Get("X-PTM-Actor-Name"))
	return role, name
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	return httpcore.DecodeJSON(w, r, dst, httpcore.MaxBodyBytes, false)
}

// writeAppError answers with err. The details of an internal one go only to the log.
func writeAppError(w http.ResponseWriter, err error) { httpcore.WriteError(w, err, log.Printf) }

func badRequest(w http.ResponseWriter, msg, hint string) {
	writeAppError(w, model.NewAppError(model.ErrCodeValidation, msg, hint))
}
