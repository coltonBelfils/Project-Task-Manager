package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/db"
	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
)

// ServeFunc launches the local HTTP server and Web UI. Wired by cmd/ptm or tests.
// fb opens the separate feedback database on first use.
type ServeFunc func(ctx context.Context, st *store.Store, fb feedback.Opener, host string, port int, webDir string, openBrowser bool) error

// App holds shared CLI runtime state across commands.
type App struct {
	In          io.Reader
	Out         io.Writer
	ErrOut      io.Writer
	DBPathFlag  string
	ProjectFlag string
	AllProjects bool
	JSONOutput  bool
	ActorFlag   string
	ActorName   string
	Quiet       bool
	ServeFn     ServeFunc

	conn  *sql.DB
	store *store.Store

	feedbackMu sync.Mutex
	feedback   *feedback.Store
}

// NewApp constructs a CLI App with standard output/error streams.
func NewApp(out, errOut io.Writer, serveFn ServeFunc) *App {
	return &App{
		Out:     out,
		ErrOut:  errOut,
		ServeFn: serveFn,
	}
}

// Execute runs the CLI with os.Args[1:] and returns a deterministic exit code.
func Execute(args []string, out, errOut io.Writer, serveFn ServeFunc) int {
	app := NewApp(out, errOut, serveFn)
	defer app.Close()

	root := app.NewRootCmd()
	root.SetArgs(args)
	// Send help and usage to the caller's writers, not straight to os.Stdout/os.Stderr.
	root.SetOut(out)
	root.SetErr(errOut)
	root.SilenceErrors = true
	root.SilenceUsage = true

	if err := root.Execute(); err != nil {
		if !app.JSONOutput && hasJSONFlag(args) {
			app.JSONOutput = true
		}
		appErr := normalizeCLIError(err)
		app.printError(appErr)
		return model.ExitCodeFor(appErr)
	}
	return model.ExitOK
}

// Close closes the underlying SQLite connection if opened.
func (a *App) Close() {
	a.feedbackMu.Lock()
	if a.feedback != nil {
		_ = a.feedback.Close()
		a.feedback = nil
	}
	a.feedbackMu.Unlock()
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
		a.store = nil
	}
}

// ensureFeedback opens the separate feedback database (beside the main one, or
// $PTM_FEEDBACK_DB) on first use, so commands that never touch feedback never create it.
func (a *App) ensureFeedback() (*feedback.Store, error) {
	a.feedbackMu.Lock()
	defer a.feedbackMu.Unlock()
	if a.feedback != nil {
		return a.feedback, nil
	}
	mainPath, err := config.ResolveDBPath(a.DBPathFlag)
	if err != nil {
		return nil, err
	}
	path, err := config.ResolveFeedbackDBPath(mainPath)
	if err != nil {
		return nil, err
	}
	fb, err := feedback.Open(path, db.AllowNewerSchema(config.AllowNewerSchema()))
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, model.NewAppError(model.ErrCodeForbidden, err.Error(),
				fmt.Sprintf("Grant read/write access to %s, or set $%s to an accessible path.", filepath.Dir(path), config.FeedbackDBEnv))
		}
		return nil, err
	}
	a.feedback = fb
	return fb, nil
}

func (a *App) ensureStore() (*store.Store, error) {
	if a.store != nil {
		return a.store, nil
	}
	dbPath, err := config.ResolveDBPath(a.DBPathFlag)
	if err != nil {
		return nil, err
	}
	conn, err := db.Open(dbPath, db.AllowNewerSchema(config.AllowNewerSchema()))
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, model.NewAppError(
				model.ErrCodeForbidden,
				err.Error(),
				fmt.Sprintf("Grant read/write access to %s (or run outside the sandbox), or set --db / $PTM_DB to an accessible path.", filepath.Dir(dbPath)),
			)
		}
		return nil, err
	}
	a.conn = conn
	a.store = store.NewLocal(conn)
	return a.store, nil
}

func (a *App) actor() (model.OwnerRole, string, error) {
	return config.ResolveActor(a.ActorFlag, a.ActorName)
}

// resolveProjectKey returns the explicit -p project, or auto-detects from cwd.
func (a *App) resolveProjectKey(ctx context.Context) (string, error) {
	if strings.TrimSpace(a.ProjectFlag) != "" {
		return strings.TrimSpace(a.ProjectFlag), nil
	}
	st, err := a.ensureStore()
	if err != nil {
		return "", err
	}
	cwd, err := os.Getwd()
	if err == nil {
		if p, err := st.DetectProject(ctx, cwd); err == nil && p != nil {
			return p.Key, nil
		}
	}
	return "", model.NewAppError(
		model.ErrCodeValidation,
		"no active project specified or detected from current directory",
		"Pass -p <KEY> (or --all-projects where supported), or register this directory with `ptm project create <Name> --key <KEY> --path .`.",
	)
}

// NewRootCmd builds the Cobra command tree.
func (a *App) NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "ptm",
		Short: "Project Todo Manager: run and administer the ptm server",
		Long: `ptm keeps tasks, dependencies, project notes and user decisions for AI agents and people in one
SQLite database.

These commands run the server and administer it. The work itself happens elsewhere: agents use the
ptm MCP tools (start with ptm_next and ptm_guide), people the web UI.`,
		Example: `  # Serve the web UI and the MCP endpoint
  ptm serve
  ptm mcp --http 127.0.0.1:8080

  # Register the current directory as a project
  ptm project create "Lowlight" --key LOW --path .`,
		// Validate --actor / $PTM_ACTOR for every command, reads included, so a typo is
		// reported at once instead of at the first write (PTM-64).
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			_, _, err := a.actor()
			return err
		},
	}

	pf := root.PersistentFlags()
	pf.StringVarP(&a.ProjectFlag, "project", "p", "", "Target project key or slug (auto-detected from cwd if omitted)")
	pf.BoolVar(&a.AllProjects, "all-projects", false, "Query across all non-archived projects")
	pf.StringVar(&a.DBPathFlag, "db", "", "Path to SQLite database (default ~/.local/share/ptm/ptm.db or $PTM_DB)")
	pf.BoolVar(&a.JSONOutput, "json", false, "Emit machine-readable JSON envelope")
	pf.StringVar(&a.ActorFlag, "actor", "", "Actor role for audit log & guardrails: agent|user (default $PTM_ACTOR or agent)")
	pf.StringVar(&a.ActorName, "actor-name", "", "Actor display name for comments/activity log (default $PTM_ACTOR_NAME)")
	pf.BoolVarP(&a.Quiet, "quiet", "q", false, "Minimize non-essential output")

	root.AddCommand(
		a.newServeCmd(),
		a.newMCPCmd(),
		a.newUserCmd(),
		a.newTokenCmd(),
		a.newProjectCmd(),
		a.newExportCmd(),
		a.newImportCmd(),
		a.newDispatchCmd(),
		a.newFeedbackCmd(),
		a.newPrimeCmd(), // retired and hidden
	)

	// Map unknown command / flag errors to exit code 2 cleanly.
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return model.NewAppError(model.ErrCodeValidation, err.Error(), fmt.Sprintf("Run `%s --help` for usage.", cmd.CommandPath()))
	})

	return root
}

func (a *App) printJSON(data any, warnings ...string) error {
	env := struct {
		OK       bool     `json:"ok"`
		Data     any      `json:"data"`
		Warnings []string `json:"warnings,omitempty"`
	}{
		OK:       true,
		Data:     data,
		Warnings: warnings,
	}
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(env)
}

func normalizeCLIError(err error) *model.AppError {
	var appErr *model.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	msg := err.Error()
	code := model.ErrCodeGeneral
	if strings.Contains(msg, "unknown command") || strings.Contains(msg, "accepts ") || strings.Contains(msg, "requires at least") || strings.Contains(msg, "required flag") {
		code = model.ErrCodeValidation
	}
	hint := ""
	if strings.Contains(msg, "unknown command") {
		hint = "Work on tasks, notes and plans with the ptm MCP tools (such as ptm_next and ptm_add) or in the web UI; `ptm --help` lists the server's commands."
	}
	return model.NewAppError(code, msg, hint)
}

func hasJSONFlag(args []string) bool {
	jsonOut := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch arg {
		case "--json", "--json=true":
			jsonOut = true
		case "--json=false":
			jsonOut = false
		}
	}
	return jsonOut
}

func (a *App) printError(err error) {
	appErr := normalizeCLIError(err)

	if a.JSONOutput {
		env := struct {
			OK    bool            `json:"ok"`
			Error *model.AppError `json:"error"`
		}{
			OK:    false,
			Error: appErr,
		}
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(env)
		return
	}

	fmt.Fprintf(a.ErrOut, "Error [%s]: %s\n", appErr.Code, appErr.Message)
	if appErr.Hint != "" {
		fmt.Fprintf(a.ErrOut, "Hint: %s\n", appErr.Hint)
	}
}
