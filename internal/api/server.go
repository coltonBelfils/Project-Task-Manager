package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strings"
	"syscall"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Server exposes the /api/v1 REST endpoints, SSE stream, and static Web UI assets.
type Server struct {
	store       *store.Store
	broadcaster *Broadcaster
	webFS       fs.FS
	mux         *http.ServeMux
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
	return s.mux
}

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
	pollCtx, cancelPoll := context.WithCancel(ctx)
	defer cancelPoll()
	StartDataVersionPoller(pollCtx, st, srv.broadcaster)

	addr := fmt.Sprintf("%s:%d", host, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if openBrowser {
		openURL(fmt.Sprintf("http://%s", addr))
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
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	}
}

func openURL(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	default:
		return
	}
	_ = cmd.Start()
}

func (s *Server) registerRoutes() {
	// Projects
	s.mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/v1/projects", s.handleCreateProject)
	s.mux.HandleFunc("GET /api/v1/projects/{key}", s.handleGetProject)
	s.mux.HandleFunc("PATCH /api/v1/projects/{key}", s.handleUpdateProject)

	// Project-scoped queries & task creation
	s.mux.HandleFunc("GET /api/v1/projects/{key}/tasks", s.handleListProjectTasks)
	s.mux.HandleFunc("POST /api/v1/projects/{key}/tasks", s.handleCreateTask)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/tree", s.handleGetProjectTree)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/graph", s.handleGetProjectGraph)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/next", s.handleGetProjectNext)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/stale", s.handleGetProjectStale)
	s.mux.HandleFunc("GET /api/v1/projects/{key}/lint", s.handleGetProjectLint)

	// Tasks
	s.mux.HandleFunc("GET /api/v1/tasks/{key}", s.handleGetTask)
	s.mux.HandleFunc("PATCH /api/v1/tasks/{key}", s.handleUpdateTask)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{key}", s.handleDeleteTask)
	s.mux.HandleFunc("GET /api/v1/tasks/{key}/context", s.handleGetTaskContext)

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

	// Global queues, search, activity, SSE
	s.mux.HandleFunc("GET /api/v1/user-queue", s.handleUserQueue)
	s.mux.HandleFunc("GET /api/v1/stale", s.handleGlobalStale)
	s.mux.HandleFunc("GET /api/v1/search", s.handleSearch)
	s.mux.HandleFunc("GET /api/v1/activity", s.handleActivity)
	s.mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// Static Web UI + SPA fallback
	s.mux.HandleFunc("GET /", s.handleStatic)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, model.ErrCodeNotFound, "API endpoint not found", "")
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
