package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newExportCmd() *cobra.Command {
	var dir string
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export a project to deterministic JSONL files in .ptm/",
		Long: `Writes a project (metadata, tasks, dependencies, references, comments, and notes)
to a stable, diff-friendly directory (default .ptm/), one JSON object per line sorted by key.
With --remote ($PTM_REMOTE_URL), exports from a hosted ptm server.`,
		Example: `  ptm export
  ptm export -p LOW --dir .ptm
  ptm export -p LOW --remote https://ptm.example.com`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(dir) == "" {
				dir = ".ptm"
			}
			remoteCfg := config.LoadRemoteClientConfig(rf.url, rf.tokenFile)
			remoteURL := remoteCfg.URL

			var exp model.ProjectExport
			if remoteURL != "" {
				projKey := strings.TrimSpace(a.ProjectFlag)
				if projKey == "" {
					return model.NewAppError(model.ErrCodeValidation, "remote export requires -p <PROJECT>", "Pass -p <KEY> when using --remote.")
				}
				tok, err := remoteToken(remoteCfg)
				if err != nil {
					return err
				}
				exp, err = fetchRemoteExport(cmd.Context(), remoteURL, tok, projKey)
				if err != nil {
					return err
				}
			} else {
				st, err := a.ensureStore()
				if err != nil {
					return err
				}
				projKey, err := a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
				exp, err = st.ExportProject(cmd.Context(), projKey)
				if err != nil {
					return err
				}
			}

			if err := store.WriteExportDir(dir, exp); err != nil {
				return err
			}

			if a.JSONOutput {
				return a.printJSON(map[string]any{
					"project":      exp.Project.Key,
					"dir":          dir,
					"tasks":        len(exp.Tasks),
					"dependencies": len(exp.Dependencies),
					"references":   len(exp.References),
					"comments":     len(exp.Comments),
					"notes":        len(exp.Notes),
				})
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, dir)
				return nil
			}
			fmt.Fprintf(a.Out, "Exported %s to %s (%d tasks, %d dependencies, %d references, %d comments, %d notes)\n",
				exp.Project.Key, dir, len(exp.Tasks), len(exp.Dependencies), len(exp.References), len(exp.Comments), len(exp.Notes))
			return nil
		},
	}

	cmd.Flags().StringVar(&dir, "dir", ".ptm", "Output directory for JSONL export")
	cmd.Flags().StringVar(&rf.url, "remote", "", "Export from a hosted ptm server at this base URL (default $PTM_REMOTE_URL)")
	cmd.Flags().StringVar(&rf.tokenFile, "token-file", "", "File holding API token for --remote (default $PTM_REMOTE_TOKEN, then $PTM_REMOTE_TOKEN_FILE)")
	return cmd
}

func (a *App) newImportCmd() *cobra.Command {
	var dir, rootPath string
	var force, dryRun bool
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import a project from a .ptm/ JSONL export directory",
		Long: `Recreates a project from a .ptm/ export directory, preserving task keys and all
relationships. Refuses to overwrite an existing project with the same key or slug unless --force is passed.
--force deletes the existing project (tasks, notes, comments, activity) and reports what it removed.
--dry-run validates the whole import and reports what it would create and delete, without writing.
With --remote ($PTM_REMOTE_URL), imports into a hosted ptm server.`,
		Example: `  ptm import
  ptm import --dir .ptm --force --dry-run
  ptm import --dir .ptm --force
  ptm import --dir .ptm --remote https://ptm.example.com`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(dir) == "" {
				dir = ".ptm"
			}
			exp, err := store.ReadExportDir(dir)
			if err != nil {
				return err
			}

			var rootPtr *string
			if cmd.Flags().Changed("path") {
				rootPtr = &rootPath
			}

			remoteCfg := config.LoadRemoteClientConfig(rf.url, rf.tokenFile)
			remoteURL := remoteCfg.URL

			var res model.ImportResult
			if remoteURL != "" {
				tok, err := remoteToken(remoteCfg)
				if err != nil {
					return err
				}
				res, err = pushRemoteImport(cmd.Context(), remoteURL, tok, exp, force, dryRun, rootPtr)
				if err != nil {
					return err
				}
			} else {
				st, err := a.ensureStore()
				if err != nil {
					return err
				}
				role, name, err := a.actor()
				if err != nil {
					return err
				}
				res, err = st.ImportProject(cmd.Context(), exp, store.ImportOptions{
					Force:     force,
					DryRun:    dryRun,
					RootPath:  rootPtr,
					ActorRole: role,
					ActorName: name,
				})
				if err != nil {
					return err
				}
			}

			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Key)
				return nil
			}
			printImportResult(a.Out, res, dir)
			return nil
		},
	}

	cmd.Flags().StringVar(&dir, "dir", ".ptm", "Input directory containing JSONL export")
	cmd.Flags().BoolVar(&force, "force", false, "Delete and replace an existing project with the same key or slug")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and report what would be created and deleted, without writing")
	cmd.Flags().StringVar(&rootPath, "path", "", "Override imported project root_path (pass \"\" to clear)")
	cmd.Flags().StringVar(&rf.url, "remote", "", "Import into a hosted ptm server at this base URL (default $PTM_REMOTE_URL)")
	cmd.Flags().StringVar(&rf.tokenFile, "token-file", "", "File holding API token for --remote (default $PTM_REMOTE_TOKEN, then $PTM_REMOTE_TOKEN_FILE)")
	return cmd
}

func fetchRemoteExport(ctx context.Context, baseURL, token, project string) (model.ProjectExport, error) {
	u := strings.TrimRight(baseURL, "/") + "/v1/projects/" + url.PathEscape(project) + "/export"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return model.ProjectExport{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	var exp model.ProjectExport
	if err := doRemoteJSON(req, &exp); err != nil {
		return model.ProjectExport{}, err
	}
	return exp, nil
}

// maxSkippedShown caps the rows left out that the text report of an import lists.
const maxSkippedShown = 20

func printImportResult(w io.Writer, res model.ImportResult, dir string) {
	c := res.Imported
	verb := "Imported"
	if res.DryRun {
		verb = "Dry run: would import"
	}
	fmt.Fprintf(w, "%s %s (%s) from %s (%d tasks, %d dependencies, %d references, %d comments, %d notes)\n",
		verb, res.Key, res.Name, dir, c.Tasks, c.Dependencies, c.References, c.Comments, c.Notes)
	if n := len(res.Skipped); n > 0 {
		fmt.Fprintf(w, "Left out %d rows of the export:\n", n)
		for i, sk := range res.Skipped {
			if i == maxSkippedShown {
				fmt.Fprintf(w, "  ... and %d more (all with --json)\n", n-i)
				break
			}
			fmt.Fprintf(w, "  %s %s: %s\n", strings.ReplaceAll(sk.Kind, "_", " "), strings.TrimSuffix(sk.From+" -> "+sk.To, " -> "), sk.Reason)
		}
	}
	for _, rp := range res.Replaced {
		rc := rp.Counts
		what := "Deleted"
		if res.DryRun {
			what = "Would delete"
		}
		fmt.Fprintf(w, "%s existing project %s (%s): %d tasks, %d dependencies, %d references, %d comments, %d notes, %d activity entries\n",
			what, rp.Key, rp.Name, rc.Tasks, rc.Dependencies, rc.References, rc.Comments, rc.Notes, rc.Activity)
	}
	if res.RequiresForce {
		fmt.Fprintln(w, "The existing project blocks this import: pass --force to replace it.")
	}
	if res.DryRun {
		fmt.Fprintln(w, "Nothing was written.")
	} else if len(res.Replaced) > 0 {
		fmt.Fprintln(w, model.StaleSummaryReminder)
	}
}

func pushRemoteImport(ctx context.Context, baseURL, token string, exp model.ProjectExport, force, dryRun bool, rootPath *string) (model.ImportResult, error) {
	// Dry runs use their own endpoint so a server that predates them answers 404 instead of
	// ignoring an unknown field and importing for real.
	path := "/v1/projects/import"
	if dryRun {
		path = "/v1/projects/import/preview"
	}
	u := strings.TrimRight(baseURL, "/") + path
	payload, err := json.Marshal(map[string]any{
		"export":    exp,
		"force":     force,
		"root_path": rootPath,
	})
	if err != nil {
		return model.ImportResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return model.ImportResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	var res model.ImportResult
	if err := doRemoteJSON(req, &res); err != nil {
		if dryRun && isAppCode(err, model.ErrCodeNotFound) {
			return model.ImportResult{}, model.NewAppError(model.ErrCodeValidation, "the remote server does not support import --dry-run", "Upgrade the server; nothing was imported.")
		}
		return model.ImportResult{}, err
	}
	if dryRun && !res.DryRun {
		return model.ImportResult{}, model.NewAppError(model.ErrCodeGeneral, "the remote server did not confirm a dry run", "Check the project on the server before retrying.")
	}
	return res, nil
}

func doRemoteJSON(req *http.Request, out any) error {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("request to %s failed: %v", req.URL.Host, err), "")
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *model.AppError `json:"error"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("server returned %s: %s", resp.Status, strings.TrimSpace(string(b))), "")
	}
	if !env.OK {
		if env.Error != nil {
			return env.Error
		}
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("server returned %s", resp.Status), "")
	}
	if out != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

func isAppCode(err error, code string) bool {
	var appErr *model.AppError
	return errors.As(err, &appErr) && appErr.Code == code
}
