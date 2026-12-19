package api

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/remote"
	"ptm/internal/store"
)

// Server exposes the /api/v1 REST endpoints, SSE stream, and static Web UI assets.
type Server struct {
	store       *store.Store
	broadcaster *Broadcaster
	webFS       fs.FS
	mux         *http.ServeMux
	anyHost     bool
	noAuth      bool // tests only: run every request as store's user
	feedback    feedback.Opener
	// identity detects the database file being replaced underneath the server (a restore by
	// another ptm process renaming a new file over it). Nil means never check.
	identity   *remote.DBIdentityWatch
	identityMu sync.Mutex
}

// dbIdentityCheckEvery rate-limits the os.Stat behind the database replacement check.
const dbIdentityCheckEvery = 2 * time.Second

// watchDBFile makes the server reopen its database when the file behind it is replaced, so a
// PUT /v1/admin/db restore by another process cannot leave it writing into an unlinked inode.
// It does nothing for in-memory stores. Call it before serving; close releases the handle.
func (s *Server) watchDBFile(ctx context.Context, checkEvery time.Duration) (close func(), err error) {
	var path string
	if err := s.store.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		return nil, fmt.Errorf("find database file: %w", err)
	}
	if path == "" {
		return func() {}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open database handle %s: %w", path, err)
	}
	s.identity = remote.NewDBIdentityWatch(path, f, checkEvery, nil)
	return func() {
		s.identityMu.Lock()
		defer s.identityMu.Unlock()
		s.identity.Close()
	}, nil
}

// dbReopenWait bounds how long a request waits for the busy pooled connection to come back
// so it can be dropped; past it the request goes on and the next one tries again.
const dbReopenWait = 5 * time.Second

// reopenIfReplaced drops the pooled connection when the database file was replaced, so the
// next query opens the new file. Every Store on the same *sql.DB follows.
//
// The pool has one connection (db.Open). It may be busy, held by another request or the
// data_version poller, so taking it with Conn waits for it, and returning it as
// driver.ErrBadConn makes database/sql close it rather than pool it again. Only then does
// the watch adopt the new file: a connection still bound to the old one must never be marked
// current, or the server would serve the replaced database for good.
func (s *Server) reopenIfReplaced(ctx context.Context) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if s.identity == nil || !s.identity.Replaced() {
		return
	}
	// Reopen only once the new file is there; opening a missing path would create an empty one.
	if !s.identity.Exists() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dbReopenWait)
	defer cancel()
	c, err := s.store.DB().Conn(ctx)
	if err != nil {
		return // the connection stayed busy, or the request ended: the next request retries
	}
	_ = c.Raw(func(any) error { return driver.ErrBadConn })
	_ = c.Close()
	if !s.identity.Rebind() {
		return
	}
	s.broadcaster.Publish(ChangeEvent{Source: "external", Action: "db_sync"})
}

// SetFeedback wires the separate feedback database behind /api/v1/feedback.
func (s *Server) SetFeedback(fb feedback.Opener) {
	s.feedback = fb
}

// NewServer constructs an HTTP Server without starting a background listener.
func NewServer(st *store.Store, webFS fs.FS) *Server {
	s := &Server{
		store:       st,
		broadcaster: NewBroadcaster(),
		webFS:       webFS,
		mux:         http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// Handler returns the HTTP handler for testing or serving.
func (s *Server) Handler() http.Handler {
	h := s.hostGuard(csrfMiddleware(s.authGuard(actorGuard(s.mux))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reopenIfReplaced(r.Context())
		h.ServeHTTP(w, r)
	})
}

// actorGuard rejects an X-PTM-Actor header other than agent or user (PTM-64); without it a
// typo silently ran the request as the user, bypassing agent guardrails.
func actorGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-PTM-Actor"))); v != "" && v != string(model.OwnerAgent) && v != string(model.OwnerUser) {
			writeError(w, http.StatusBadRequest, model.ErrCodeValidation, fmt.Sprintf("invalid X-PTM-Actor %q", r.Header.Get("X-PTM-Actor")), "Valid values: agent, user.")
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

// hostGuard rejects requests whose Host header is not a loopback name. Without it a web page
// can use DNS rebinding to point its own hostname at 127.0.0.1 and read or write the API
// as a same-origin page, which the Origin/Sec-Fetch-Site checks cannot catch.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.anyHost && !isLoopbackHost(hostOnly(r.Host)) {
			writeError(w, http.StatusForbidden, model.ErrCodeForbidden, "request Host is not a loopback address", "Open the UI via http://127.0.0.1:<port> or http://localhost:<port>.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// Broadcaster returns the SSE broadcaster.
func (s *Server) Broadcaster() *Broadcaster {
	return s.broadcaster
}

// Serve runs the HTTP server with SSE background polling and graceful SIGINT/SIGTERM shutdown.
func Serve(ctx context.Context, st *store.Store, fb feedback.Opener, embeddedFS fs.FS, host string, port int, webDir string, openBrowser bool) error {
	var assets fs.FS = embeddedFS
	if strings.TrimSpace(webDir) != "" {
		assets = os.DirFS(webDir)
	}

	srv := NewServer(st, assets)
	srv.SetFeedback(fb)
	if !isLoopbackHost(host) {
		srv.AllowAnyHost()
	}
	fmt.Fprintln(os.Stderr, "Sign in with an API token; create one with `ptm token create --name web`.")
	closeWatch, err := srv.watchDBFile(ctx, dbIdentityCheckEvery)
	if err != nil {
		return err
	}
	defer closeWatch()
	pollCtx, cancelPoll := context.WithCancel(ctx)
	defer cancelPoll()
	StartDataVersionPoller(pollCtx, st, srv.broadcaster)

	addr := net.JoinHostPort(strings.Trim(host, "[]"), fmt.Sprint(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	displayURL := formatServeURL(ln.Addr().String())
	fmt.Printf("Starting ptm web server at %s\n", displayURL)

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if openBrowser {
		openURL(displayURL)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	select {
	case err := <-errCh:
		return err
	case <-sigCtx.Done():
		cancelPoll()
		srv.broadcaster.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	}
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
	s.mux.HandleFunc("POST /api/v1/projects/{key}/notes/{id}/archive", s.handleArchiveNote)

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
	s.mux.HandleFunc("POST /api/v1/band-changes/recalibrate", s.handleRecalibrateBands)
	s.mux.HandleFunc("POST /api/v1/expense-tier-changes/recalibrate", s.handleRecalibrateExpenseTiers)
	s.mux.HandleFunc("POST /api/v1/expense-tier-changes/{id}/decision", s.handleDecideExpenseTierChange)
	s.mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// Dispatch (spec §5.8): writes are the user's and become dispatch requests the MCP server runs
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

	// Agent feedback about ptm (separate database)
	s.mux.HandleFunc("GET /api/v1/feedback", s.handleListFeedback)
	s.mux.HandleFunc("POST /api/v1/feedback", s.handleAddFeedback)
	s.mux.HandleFunc("POST /api/v1/feedback/promote", s.handlePromoteFeedback)
	s.mux.HandleFunc("GET /api/v1/feedback/{id}", s.handleGetFeedback)
	s.mux.HandleFunc("PATCH /api/v1/feedback/{id}", s.handleTriageFeedback)

	// Static Web UI + SPA fallback (and JSON 404 for unknown /api/ paths across all methods)
	s.mux.HandleFunc("/", s.handleStatic)
}

func csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") &&
			r.Method != http.MethodGet &&
			r.Method != http.MethodHead &&
			r.Method != http.MethodOptions {
			if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
				if !strings.EqualFold(sfs, "same-origin") && !strings.EqualFold(sfs, "none") {
					writeError(w, http.StatusForbidden, model.ErrCodeForbidden, "cross-origin API request rejected", "")
					return
				}
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				if !isSameOrigin(origin, r.Host) {
					writeError(w, http.StatusForbidden, model.ErrCodeForbidden, "cross-origin API request rejected", "")
					return
				}
			}
			ct := strings.TrimSpace(r.Header.Get("Content-Type"))
			if r.ContentLength > 0 || len(r.TransferEncoding) > 0 || ct != "" {
				mediaType, _, err := mime.ParseMediaType(ct)
				if err != nil || mediaType != "application/json" {
					writeError(w, http.StatusUnsupportedMediaType, model.ErrCodeValidation, "Content-Type must be application/json", "")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isSameOrigin(origin, reqHost string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, reqHost) {
		return true
	}
	oHost, oPort := splitHostPortDefault(u.Host, u.Scheme)
	rHost, rPort := splitHostPortDefault(reqHost, u.Scheme)
	if oPort != rPort {
		return false
	}
	return isLoopbackHost(oHost) && isLoopbackHost(rHost)
}

func splitHostPortDefault(hostport, scheme string) (string, string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	if strings.EqualFold(scheme, "https") {
		return hostport, "443"
	}
	return hostport, "80"
}

func isLoopbackHost(h string) bool {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, model.ErrCodeNotFound, "API endpoint not found", "")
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

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return model.NewAppError(model.ErrCodeValidation, "invalid JSON request body: "+err.Error(), "")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"data": data,
	})
}

func writeError(w http.ResponseWriter, status int, code, msg, hint string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"hint":    hint,
		},
	})
}

func writeAppError(w http.ResponseWriter, err error) {
	var appErr *model.AppError
	if errors.As(err, &appErr) {
		writeError(w, model.HTTPStatusFor(err), appErr.Code, appErr.Message, appErr.Hint)
		return
	}
	writeError(w, http.StatusInternalServerError, model.ErrCodeGeneral, err.Error(), "")
}
