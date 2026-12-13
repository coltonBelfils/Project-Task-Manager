// Package remote serves ptm over HTTP for hosted deployments (ptm mcp --http, AWS Lambda).
//
// Every request except the health check authenticates with a per-user API token
// ("Authorization: Bearer ptm_..."), checked against the database. The request then runs as
// that user: MCP tools see only that user's projects, the /v1 account API applies the
// account policy (see store.Accounts), and the database backup and restore endpoints are
// admin only.
package remote

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"ptm/internal/config"
	"ptm/internal/db"
	"ptm/internal/dispatch"
	"ptm/internal/feedback"
	"ptm/internal/mcp"
	"ptm/internal/model"
	"ptm/internal/store"
)

// dbIdentityCheckEvery rate-limits how often a request re-checks that the database file at
// DBPath is still the one this process has open (dbidentity.go). A replacement is rare, so
// one stat per interval keeps the cost negligible on a hot request path.
const dbIdentityCheckEvery = 2 * time.Second

// Bootstrap names the first admin of a hosted deployment and the SHA-256 digest of their
// token, so a new deployment is usable without a plaintext token stored anywhere on the
// server. See store.Accounts.EnsureBootstrapAdmin.
type Bootstrap struct {
	Handle      string
	TokenSHA256 string
}

// Config configures a remote App.
type Config struct {
	DBPath      string
	JournalMode string
	// FeedbackDBPath is the separate database for agent feedback about ptm; empty means
	// $PTM_FEEDBACK_DB or "<name>-feedback.db" beside DBPath (config.ResolveFeedbackDBPath).
	FeedbackDBPath string
	// Bootstrap, if set, is applied every time the database is opened.
	Bootstrap *Bootstrap
	// AllowNoAuth skips authentication and runs every request as the built-in local user:
	// only for loopback-only listeners.
	AllowNoAuth bool
	// AllowedOrigins lists browser Origins allowed to call the server. Requests without an
	// Origin header (CLIs, agents, server-side connectors) are always allowed.
	AllowedOrigins []string
	// MCP is the template for each request's MCP server. An empty ActorName defaults to the
	// authenticated user's handle.
	MCP mcp.Options
	// LinkDir holds the ptm-link programs the installer hands out (GET /link/...); empty or
	// without programs, there is no installer and agents hear nothing about ptm-link.
	LinkDir string
	// PublicURL is the canonical public base URL (http(s)://host[:port]) used for
	// /link/install.sh, the ptm-link install notice, and worker MCP URLs. When set, it
	// overrides Host and X-Forwarded-* headers.
	PublicURL string
	// TrustProxy, when true, causes X-Forwarded-Host, X-Forwarded-Proto, and
	// X-Forwarded-For headers to be honored from non-loopback peers as well as loopback
	// proxies.
	TrustProxy bool
	// Logger receives one line per request and non-fatal errors; nil disables logging.
	Logger *log.Logger
	// DispatchTick is how often RunDispatch advances waiting dispatch runs (default
	// DefaultDispatchTick). ReconnectGrace and OrphanAfter tune when runs on a machine whose
	// ptm-link went away are marked offline and orphaned (dispatch defaults when zero).
	DispatchTick   time.Duration
	ReconnectGrace time.Duration
	OrphanAfter    time.Duration
	// DispatchRequestPoll is how often RunDispatch picks up what the user asked for from the
	// web UI or CLI (dispatch_requests; default DefaultDispatchRequestPoll).
	DispatchRequestPoll time.Duration
}

// App is the HTTP application. It owns the database connection and reopens it when the file
// is replaced (by a restore here or on another instance sharing the same filesystem).
type App struct {
	cfg Config

	mu       sync.RWMutex
	conn     *sql.DB
	accounts *store.Accounts
	// identity detects a database file that was replaced under this App (dbidentity.go).
	identity *DBIdentityWatch

	feedbackMu sync.Mutex
	feedback   *feedback.Store

	// links counts the open ptm-link streams by user, computer address, and machine name.
	linksMu      sync.Mutex
	links        map[linkAddr]*linkCount
	linkMachines map[linkMachine]int
	// cmdMu coordinates instant stream wakes and command result waiters.
	cmdMu                 sync.Mutex
	cmdWake               map[linkMachine][]chan struct{}
	cmdWaiters            map[string]*linkCmdWaiter
	linkCmdRedeliverAfter time.Duration
	// builds caches the hashes of the published ptm-link programs.
	buildsMu sync.Mutex
	builds   map[string]cachedBuild
	// dispatch drives the dispatch orchestrator (orchestrator.go).
	dispatch dispatcher
	// ghWaits caches gh_pr/gh_run checks run through ptm-link (waits.go).
	ghWaits ghWaitCache
}

// SplitList splits a comma- or whitespace-separated list, dropping empty entries.
func SplitList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == '\r'
	})
}

// New validates cfg and opens the database.
func New(cfg Config) (*App, error) {
	if cfg.MCP.SeenNotes == nil {
		cfg.MCP.SeenNotes = mcp.NewSeenNotes()
	}
	if strings.TrimSpace(cfg.DBPath) == "" {
		return nil, errors.New("remote: DBPath is required")
	}
	pubURL, err := NormalizePublicURL(cfg.PublicURL)
	if err != nil {
		return nil, fmt.Errorf("remote: public URL: %w", err)
	}
	cfg.PublicURL = pubURL
	if b := cfg.Bootstrap; b != nil {
		h, err := store.NormalizeHandle(b.Handle)
		if err != nil {
			return nil, fmt.Errorf("remote: bootstrap admin: %w", err)
		}
		sum := strings.ToLower(strings.TrimSpace(b.TokenSHA256))
		if !store.ValidTokenHash(sum) {
			return nil, errors.New("remote: the bootstrap token digest must be 64 hex characters (the SHA-256 of the token)")
		}
		cfg.Bootstrap = &Bootstrap{Handle: h, TokenSHA256: sum}
	}
	if strings.TrimSpace(cfg.FeedbackDBPath) == "" {
		p, err := config.ResolveFeedbackDBPath(cfg.DBPath)
		if err != nil {
			return nil, fmt.Errorf("remote: feedback database path: %w", err)
		}
		cfg.FeedbackDBPath = p
	}
	a := &App{cfg: cfg}
	if err := a.open(); err != nil {
		return nil, err
	}
	return a, nil
}

// open opens the database at DBPath and applies the bootstrap. The caller holds mu (or is New).
func (a *App) open() error {
	conn, err := db.OpenWithOptions(a.cfg.DBPath, db.Options{JournalMode: a.cfg.JournalMode})
	if err != nil {
		return fmt.Errorf("open database %s: %w", a.cfg.DBPath, err)
	}
	handle, err := os.Open(a.cfg.DBPath)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("open database handle %s: %w", a.cfg.DBPath, err)
	}
	accounts := store.NewAccounts(conn)
	if err := applyBootstrap(context.Background(), accounts, a.cfg.Bootstrap); err != nil {
		_ = conn.Close()
		_ = handle.Close()
		return err
	}
	a.identity = NewDBIdentityWatch(a.cfg.DBPath, handle, dbIdentityCheckEvery, nil)
	a.conn, a.accounts = conn, accounts
	return nil
}

func applyBootstrap(ctx context.Context, accounts *store.Accounts, b *Bootstrap) error {
	if b == nil {
		return nil
	}
	if _, err := accounts.EnsureBootstrapAdmin(ctx, b.Handle, b.TokenSHA256); err != nil {
		return fmt.Errorf("bootstrap admin %q: %w", b.Handle, err)
	}
	return nil
}

// Close closes the database connections.
func (a *App) Close() error {
	a.stopDispatch()
	a.feedbackMu.Lock()
	if a.feedback != nil {
		_ = a.feedback.Close()
		a.feedback = nil
	}
	a.feedbackMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closeIdentityHandle()
	if a.conn == nil {
		return nil
	}
	err := a.conn.Close()
	a.conn = nil
	return err
}

// closeIdentityHandle closes the read-only handle the identity watcher compares against and
// detaches it, so a later open starts from a fresh identity. The caller holds mu.
func (a *App) closeIdentityHandle() {
	if a.identity == nil || a.identity.openFile == nil {
		return
	}
	_ = a.identity.openFile.Close()
	a.identity.openFile = nil
}

// refreshIfReplaced reopens the database when the file at DBPath is no longer the one this
// App has open, so a warm instance never keeps serving a database another instance replaced.
func (a *App) refreshIfReplaced() error {
	a.mu.RLock()
	identity := a.identity
	a.mu.RUnlock()
	if identity != nil && !identity.Replaced() {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.identity != nil && !a.identity.Replaced() {
		return nil
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
	a.closeIdentityHandle()
	return a.open()
}

// Handler returns the HTTP routes:
//
//	GET    /healthz                         liveness check (no auth)
//	POST   /mcp                             MCP Streamable HTTP endpoint
//	GET    /v1/me                           the authenticated user
//	GET    /v1/users                        list users (admin)
//	POST   /v1/users                        create a user (admin)
//	GET    /v1/users/{user}                 show a user ("me" for yourself)
//	PATCH  /v1/users/{user}                 update a user
//	GET    /v1/users/{user}/tokens          list a user's tokens
//	POST   /v1/users/{user}/tokens          create a token (the secret is returned once)
//	DELETE /v1/users/{user}/tokens/{token}  revoke a token by ID or prefix
//	GET    /link/install.sh                 the ptm-link installer (no auth)
//	GET    /link/ptm-link-{os}-{arch}       the ptm-link program (no auth)
//	GET    /v1/team/stream                  agents and messages for ?machine=, pushed as NDJSON
//	POST   /v1/team/join, event, wake       what ptm-link reports and asks
//	POST   /v1/link/command-result          a finished link command (git.*, verify.run, wait.gh, script.run, runner.*)
//	POST   /v1/link/capabilities            a ptm-link machine's adapters, repos and dispatch opt-out
//	GET    /v1/feedback                     agent feedback (admins: everyone's; ?status=all|open|...)
//	GET    /v1/feedback/{id}                one piece of feedback
//	PATCH  /v1/feedback/{id}                triage: status, triage_note, task_ref, duplicate_of
//	GET    /v1/admin/feedback-db            gzip snapshot of the separate feedback database (admin)
//	GET    /v1/admin/db                     gzip snapshot of the whole database (admin)
//	PUT    /v1/admin/db                     replace the whole database (admin; ?replace=1
//	                                        when the current one has data)
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /link/install.sh", a.serveInstallScript)
	mux.HandleFunc("GET /link/{file}", a.serveLinkBinary)
	mux.Handle("/mcp", a.guardScoped(false, true, a.serveMCP))
	mux.Handle("GET /v1/me", a.guard(false, a.serveMe))
	mux.Handle("GET /v1/users", a.guard(false, a.serveListUsers))
	mux.Handle("POST /v1/users", a.guard(false, a.serveCreateUser))
	mux.Handle("GET /v1/users/{user}", a.guard(false, a.serveGetUser))
	mux.Handle("PATCH /v1/users/{user}", a.guard(false, a.serveUpdateUser))
	mux.Handle("GET /v1/users/{user}/tokens", a.guard(false, a.serveListTokens))
	mux.Handle("POST /v1/users/{user}/tokens", a.guard(false, a.serveCreateToken))
	mux.Handle("DELETE /v1/users/{user}/tokens/{token}", a.guard(false, a.serveRevokeToken))
	mux.Handle("GET /v1/projects/{project}/export", a.guard(false, a.serveExportProject))
	mux.Handle("POST /v1/projects/import", a.guard(false, a.serveImportProject))
	mux.Handle("POST /v1/projects/import/preview", a.guard(false, a.serveImportProject))
	mux.Handle("GET /v1/team/stream", a.guard(true, a.serveTeamStream))
	mux.Handle("POST /v1/team/join", a.guard(false, teamCall(a, teamJoin)))
	mux.Handle("POST /v1/team/event", a.guard(false, teamCall(a, a.teamEvent)))
	mux.Handle("POST /v1/team/wake", a.guard(false, teamCall(a, teamWake)))
	mux.Handle("POST /v1/team/verify-spec", a.guard(false, teamCall(a, teamVerifySpec)))
	mux.Handle("POST /v1/team/verify-report", a.guard(false, teamCall(a, teamVerifyReport)))
	mux.Handle("POST /v1/team/merge-start", a.guard(false, teamCall(a, teamMergeStart)))
	mux.Handle("POST /v1/team/merge-done", a.guard(false, teamCall(a, teamMergeDone)))
	mux.Handle("POST /v1/team/task-resolutions", a.guard(false, teamCall(a, teamTaskResolutions)))
	mux.Handle("POST /v1/link/command-result", a.guard(false, a.serveLinkCommandResult))
	mux.Handle("POST /v1/link/capabilities", a.guard(false, a.serveLinkCapabilities))
	mux.Handle("GET /v1/feedback", a.guard(false, a.serveListFeedback))
	mux.Handle("GET /v1/feedback/{id}", a.guard(false, a.serveGetFeedback))
	mux.Handle("PATCH /v1/feedback/{id}", a.guard(false, a.serveTriageFeedback))
	mux.Handle("GET /v1/admin/feedback-db", a.guard(false, a.serveFeedbackBackup))
	mux.Handle("GET /v1/admin/db", a.guard(false, a.serveBackup))
	// Restore swaps the database file, so it takes the locks it needs itself.
	mux.Handle("PUT /v1/admin/db", a.guard(true, a.serveRestore))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, model.NewAppError(model.ErrCodeNotFound,
			fmt.Sprintf("no route for %s %s", r.Method, r.URL.Path), "the MCP endpoint is POST /mcp"))
	})
	return a.logRequests(mux)
}

type principalKey struct{}

type workerScopeKey struct{}

// workerScope returns the scope of the worker token a guarded request authenticated with,
// or nil for a user token.
func workerScope(ctx context.Context) *store.WorkerScope {
	s, _ := ctx.Value(workerScopeKey{}).(*store.WorkerScope)
	return s
}

func errWorkerTokenScope(msg string) error {
	return model.NewAppError(model.ErrCodeAccessDenied, msg,
		"A worker token opens only /mcp?worker=<its task>, as its own agent; use your own token for anything else.")
}

// principal returns the user a guarded request runs as.
func principal(ctx context.Context) model.User {
	u, _ := ctx.Value(principalKey{}).(model.User)
	return u
}

// bearerToken extracts the token from "Authorization: Bearer <token>".
func bearerToken(r *http.Request) string {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}

// guard enforces the Origin allowlist, makes sure the current database is open, and
// authenticates the caller. Unless exclusive, it holds the read lock while next runs, so a
// request uses the same database it authenticated against; an exclusive handler (the
// restore, the team stream) takes the locks it needs itself.
//
// A worker token (PTM-335) is refused on every route; guardScoped lets one through where
// the handler enforces its scope itself (only /mcp).
func (a *App) guard(exclusive bool, next http.HandlerFunc) http.Handler {
	return a.guardScoped(exclusive, false, next)
}

func (a *App) guardScoped(exclusive, allowWorker bool, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(a.cfg.AllowedOrigins, origin) {
			writeError(w, model.NewAppError(model.ErrCodeAccessDenied, fmt.Sprintf("origin %q is not allowed", origin), ""))
			return
		}
		if err := a.refreshIfReplaced(); err != nil {
			a.logf("database unavailable: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, errorBody(model.NewAppError(model.ErrCodeGeneral, "database unavailable", "")))
			return
		}
		a.mu.RLock()
		locked := true
		defer func() {
			if locked {
				a.mu.RUnlock()
			}
		}()
		user, scope, err := a.authenticate(r)
		if err != nil {
			if isCode(err, model.ErrCodeUnauthorized) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="ptm"`)
			}
			a.writeErr(w, err)
			return
		}
		if scope != nil && !allowWorker {
			a.writeErr(w, errWorkerTokenScope("worker tokens can only open their task's worker profile"))
			return
		}
		if who, ok := r.Context().Value(logWhoKey{}).(*string); ok {
			*who = user.Handle
		}
		ctx := context.WithValue(r.Context(), principalKey{}, user)
		if scope != nil {
			ctx = context.WithValue(ctx, workerScopeKey{}, scope)
		}
		r = r.WithContext(ctx)
		if exclusive {
			a.mu.RUnlock()
			locked = false
		}
		next(w, r)
	})
}

// authenticate returns the caller and, for a worker token, its scope.
func (a *App) authenticate(r *http.Request) (model.User, *store.WorkerScope, error) {
	if a.cfg.AllowNoAuth {
		u, err := a.accounts.UserByID(r.Context(), store.LocalUserID)
		return u, nil, err
	}
	tok := bearerToken(r)
	if tok == "" {
		return model.User{}, nil, model.NewAppError(model.ErrCodeUnauthorized, "missing bearer token",
			`send "Authorization: Bearer ptm_..."`)
	}
	return a.accounts.AuthenticateScoped(r.Context(), tok)
}

// serveMCP runs the MCP request as the authenticated user, with a server scoped to them.
func (a *App) serveMCP(w http.ResponseWriter, r *http.Request) {
	user := principal(r.Context())
	opts := a.cfg.MCP
	if strings.TrimSpace(opts.ActorName) == "" {
		opts.ActorName = user.Handle
	}
	// ?worker=KEY&agent=NAME serves the narrow worker profile for one task (PTM-255). A
	// worker token (PTM-335) gets only its own task's profile, as its own agent.
	opts.WorkerTask = strings.TrimSpace(r.URL.Query().Get("worker"))
	opts.WorkerAgent = strings.TrimSpace(r.URL.Query().Get("agent"))
	if scope := workerScope(r.Context()); scope != nil {
		if !strings.EqualFold(opts.WorkerTask, scope.TaskKey) {
			a.writeErr(w, errWorkerTokenScope(fmt.Sprintf("this worker token opens only /mcp?worker=%s", scope.TaskKey)))
			return
		}
		if opts.WorkerAgent != "" && !strings.EqualFold(opts.WorkerAgent, scope.Agent) {
			a.writeErr(w, errWorkerTokenScope(fmt.Sprintf("this worker token acts only as agent %q", scope.Agent)))
			return
		}
		opts.WorkerTask, opts.WorkerAgent = scope.TaskKey, scope.Agent
	}
	opts.DefaultCWD = ""
	opts.NoWorkingDirFallback = true
	opts.Feedback = a.feedbackStore
	opts.ClientAddr = a.clientAddr(r)
	addr := opts.ClientAddr
	opts.LinkState = func() (bool, bool) { return a.linkState(user.ID, addr) }
	opts.MachineLinked = func(machine string) bool { return a.machineLinked(user.ID, machine) }
	rc := http.NewResponseController(w)
	opts.RunLinkCommand = func(callCtx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
		timeoutSec := cmd.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = defaultLinkCommandTimeoutSec(cmd.Kind)
		}
		if timeoutSec > maxLinkCmdTimeoutSec {
			timeoutSec = maxLinkCmdTimeoutSec
		}
		_ = rc.SetWriteDeadline(time.Now().Add(time.Duration(timeoutSec+30) * time.Second))
		return a.RunLinkCommand(callCtx, user.ID, machine, cmd)
	}
	opts.WorkerFinished = func(runID int64, rep dispatch.Report) { a.workerFinished(user.ID, runID, rep) }
	opts.LinkInstall = a.installCommand(r)
	opts.PublicURL = a.publicURL(r)
	if workerScope(r.Context()) == nil { // a worker token never mints one
		opts.WorkerTokens = func(ctx context.Context, in store.WorkerTokenInput) (model.NewAPIToken, error) {
			return a.accounts.CreateWorkerToken(ctx, user, in)
		}
		opts.ListTokens = func(ctx context.Context) ([]model.APIToken, error) {
			return a.accounts.ListTokens(ctx, user, store.MeHandle)
		}
		opts.RevokeToken = func(ctx context.Context, ref string) (model.APIToken, error) {
			return a.accounts.RevokeToken(ctx, user, store.MeHandle, ref)
		}
	}
	opts.GHWaitsChecked = func() bool { return len(a.linkedMachines(user.ID)) > 0 }
	st := store.ForUser(a.conn, user.ID)
	st.SetWaitChecker(a.waitChecker(user.ID))
	mcp.NewServer(st, opts).HTTPHandler().ServeHTTP(w, r)
}

func (a *App) serveExportProject(w http.ResponseWriter, r *http.Request) {
	user := principal(r.Context())
	st := store.ForUser(a.conn, user.ID)
	exp, err := st.ExportProject(r.Context(), r.PathValue("project"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, exp)
}

func (a *App) serveImportProject(w http.ResponseWriter, r *http.Request) {
	user := principal(r.Context())
	var body struct {
		Export   model.ProjectExport `json:"export"`
		Force    bool                `json:"force"`
		RootPath *string             `json:"root_path,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid JSON body: %v", err), ""))
		return
	}
	st := store.ForUser(a.conn, user.ID)
	res, err := st.ImportProject(r.Context(), body.Export, store.ImportOptions{
		Force:    body.Force,
		RootPath: body.RootPath,
		DryRun:   strings.HasSuffix(r.URL.Path, "/preview"),
	})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeData(w, http.StatusOK, res)
}

func isCode(err error, code string) bool {
	var appErr *model.AppError
	return errors.As(err, &appErr) && appErr.Code == code
}

func (a *App) logf(format string, args ...any) {
	if a.cfg.Logger != nil {
		a.cfg.Logger.Printf(format, args...)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// logWhoKey carries a slot that guard fills with the authenticated handle for the access log.
type logWhoKey struct{}

func (a *App) logRequests(next http.Handler) http.Handler {
	if a.cfg.Logger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		who := "-"
		r = r.WithContext(context.WithValue(r.Context(), logWhoKey{}, &who))
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		a.cfg.Logger.Printf("%s %s %d %s user=%s", r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond), who)
	})
}

// writeJSON writes v as the response body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeData writes the CLI-style success envelope {"ok": true, "data": ...}.
func writeData(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, map[string]any{"ok": true, "data": data})
}

func errorBody(appErr *model.AppError) map[string]any {
	return map[string]any{"ok": false, "error": appErr}
}

// writeError writes the CLI-style error envelope with the HTTP status for err's code.
// Errors that are not AppErrors are reported as a generic internal error.
func writeError(w http.ResponseWriter, err error) {
	var appErr *model.AppError
	if !errors.As(err, &appErr) {
		appErr = model.NewAppError(model.ErrCodeGeneral, "internal error", "")
	}
	writeJSON(w, model.HTTPStatusFor(appErr), errorBody(appErr))
}

// writeErr is writeError that also logs internal errors, whose details are not returned.
func (a *App) writeErr(w http.ResponseWriter, err error) {
	var appErr *model.AppError
	if !errors.As(err, &appErr) {
		a.logf("internal error: %v", err)
	}
	writeError(w, err)
}

// ActiveTokenCount returns how many unrevoked, unexpired tokens of enabled users exist, so
// callers can warn when nobody could authenticate.
func (a *App) ActiveTokenCount(ctx context.Context) (int, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var n int
	err := a.conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.revoked_at IS NULL AND u.disabled_at IS NULL
		  AND (t.expires_at IS NULL OR julianday(t.expires_at) > julianday('now'))`).Scan(&n)
	return n, err
}
