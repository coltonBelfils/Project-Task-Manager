package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newFeedbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "feedback",
		Short: "Agent feedback about ptm itself: list, triage, and turn it into tasks",
		Long: `Agents send feedback about ptm through the ptm_feedback MCP tool: what slowed them down,
confused them, or was missing. It is kept in its own database, apart from your projects:
$PTM_FEEDBACK_DB, or <name>-feedback.db beside the main database (ptm.db -> ptm-feedback.db).

Admins (the local user is one) see everyone's feedback; other users only their own.`,
	}
	cmd.AddCommand(a.newFeedbackListCmd(), a.newFeedbackShowCmd(), a.newFeedbackSetStatusCmd(),
		a.newFeedbackAddCmd(), a.newFeedbackPromoteCmd())
	return cmd
}

// feedbackContext opens both databases and works out who is looking.
func (a *App) feedbackContext(ctx context.Context) (*store.Store, *feedback.Store, feedback.Viewer, model.User, error) {
	st, err := a.ensureStore()
	if err != nil {
		return nil, nil, feedback.Viewer{}, model.User{}, err
	}
	user, err := store.NewAccounts(st.DB()).UserByID(ctx, st.UserID())
	if err != nil {
		return nil, nil, feedback.Viewer{}, model.User{}, err
	}
	fb, err := a.ensureFeedback()
	if err != nil {
		return nil, nil, feedback.Viewer{}, model.User{}, err
	}
	return st, fb, feedback.Viewer{UserID: user.ID, Admin: user.IsAdmin}, user, nil
}

func parseFeedbackID(arg string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(arg), "#"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid feedback id %q", arg),
			"Feedback ids are numbers; see `ptm feedback list`.")
	}
	return id, nil
}

// parseSince accepts a date, an RFC 3339 time, or a duration back from now such as 7d or 12h.
func parseSince(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(v, "d")); err == nil && strings.HasSuffix(v, "d") && n >= 0 {
		return time.Now().UTC().AddDate(0, 0, -n).Format(time.RFC3339Nano), nil
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return time.Now().UTC().Add(-d).Format(time.RFC3339Nano), nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t.UTC().Format(time.RFC3339Nano), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC().Format(time.RFC3339Nano), nil
	}
	return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid --since %q", raw),
		"Use a date (2026-12-01), a time (RFC 3339), or a span back from now (7d, 12h).")
}

func feedbackLine(e feedback.Entry, showUser bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d [%s] %s", e.ID, e.Status, e.Category)
	if e.Tool != "" {
		fmt.Fprintf(&b, " %s", e.Tool)
	}
	if e.Severity != "medium" {
		fmt.Fprintf(&b, " (%s)", e.Severity)
	}
	if e.Count > 1 {
		fmt.Fprintf(&b, " x%d", e.Count)
	}
	fmt.Fprintf(&b, ": %s", e.Summary)
	if e.TaskRef != "" {
		fmt.Fprintf(&b, " -> %s", e.TaskRef)
	}
	var who []string
	if showUser && e.UserHandle != "" {
		who = append(who, e.UserHandle)
	}
	if e.ClientName != "" {
		who = append(who, e.ClientName)
	}
	if len(who) > 0 {
		fmt.Fprintf(&b, " — %s", strings.Join(who, ", "))
	}
	return b.String()
}

func (a *App) printFeedback(e feedback.Entry) error {
	if a.JSONOutput {
		return a.printJSON(e)
	}
	if a.Quiet {
		fmt.Fprintln(a.Out, e.ID)
		return nil
	}
	fmt.Fprintf(a.Out, "#%d %s\n", e.ID, e.Summary)
	fmt.Fprintf(a.Out, "Status: %s   Category: %s   Severity: %s", e.Status, e.Category, e.Severity)
	if e.Count > 1 {
		fmt.Fprintf(a.Out, "   Reported: %d times", e.Count)
	}
	fmt.Fprintln(a.Out)
	field := func(label, v string) {
		if v != "" {
			fmt.Fprintf(a.Out, "%s: %s\n", label, v)
		}
	}
	field("Tool", e.Tool)
	field("Task", e.TaskRef)
	if e.DuplicateOf != nil {
		field("Duplicate of", fmt.Sprintf("#%d", *e.DuplicateOf))
	}
	field("From", strings.TrimSpace(fmt.Sprintf("%s %s (%s)", e.UserHandle, e.AuthorName, e.AuthorRole)))
	field("Client", strings.TrimSpace(e.ClientName+" "+e.ClientVersion))
	field("Project", e.ProjectKey)
	field("Created", e.CreatedAt)
	for _, s := range []struct{ label, v string }{
		{"Details", e.Details}, {"Suggestion", e.Suggestion}, {"Example", e.Example}, {"Triage note", e.TriageNote},
	} {
		if s.v != "" {
			fmt.Fprintf(a.Out, "\n%s:\n%s\n", s.label, s.v)
		}
	}
	if len(e.Context) > 0 {
		fmt.Fprintf(a.Out, "\nContext:\n%s\n", e.Context)
	}
	return nil
}

func (a *App) newFeedbackListCmd() *cobra.Command {
	var status, category, tool, user, since string
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List feedback, newest first (open items by default)",
		Example: `  ptm feedback list
  ptm feedback list --status all --tool ptm_add --since 7d
  ptm feedback list --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			st, fb, viewer, me, err := a.feedbackContext(ctx)
			if err != nil {
				return err
			}
			if _, err := fb.SyncTasks(ctx, viewer, st); err != nil {
				return err
			}
			f := feedback.Filter{Status: status, Category: category, Tool: tool, Limit: limit}
			if strings.EqualFold(status, "all") {
				f.Status = ""
			}
			if f.Since, err = parseSince(since); err != nil {
				return err
			}
			if user != "" {
				u, err := store.NewAccounts(st.DB()).GetUser(ctx, me, user)
				if err != nil {
					return err
				}
				f.UserID = u.ID
			}
			entries, err := fb.List(ctx, viewer, f)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(entries)
			}
			if len(entries) == 0 {
				fmt.Fprintln(a.Out, "No feedback.")
				return nil
			}
			for _, e := range entries {
				fmt.Fprintln(a.Out, feedbackLine(e, viewer.Admin))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&status, "status", "open", "open (new, acknowledged, planned), all, or one of: "+strings.Join(feedback.Statuses, ", "))
	cmd.Flags().StringVar(&category, "category", "", "Only this category: "+strings.Join(feedback.Categories, ", "))
	cmd.Flags().StringVar(&tool, "tool", "", "Only feedback about this tool (e.g. ptm_add)")
	cmd.Flags().StringVar(&user, "user", "", "Only this user's feedback (admins)")
	cmd.Flags().StringVar(&since, "since", "", "Only feedback since a date, time, or span (7d, 12h)")
	cmd.Flags().IntVar(&limit, "limit", 50, fmt.Sprintf("Maximum entries (max %d)", feedback.MaxListLimit))
	return cmd
}

func (a *App) newFeedbackShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "Show one piece of feedback, with its automatically captured context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseFeedbackID(args[0])
			if err != nil {
				return err
			}
			st, fb, viewer, _, err := a.feedbackContext(cmd.Context())
			if err != nil {
				return err
			}
			if _, err := fb.SyncTasks(cmd.Context(), viewer, st); err != nil {
				return err
			}
			e, err := fb.Get(cmd.Context(), viewer, id)
			if err != nil {
				return err
			}
			return a.printFeedback(e)
		},
	}
}

func (a *App) newFeedbackSetStatusCmd() *cobra.Command {
	var note, task string
	var dupOf int64
	cmd := &cobra.Command{
		Use:   "set-status <id> [status]",
		Short: "Triage feedback: set its status, a note, its task, or what it duplicates",
		Example: `  ptm feedback set-status 3 acknowledged --note "Real; batch after the 0.9 release"
  ptm feedback set-status 4 --duplicate-of 3
  ptm feedback set-status 5 wont_fix --note "Intended: keys must be explicit"`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseFeedbackID(args[0])
			if err != nil {
				return err
			}
			_, fb, viewer, _, err := a.feedbackContext(cmd.Context())
			if err != nil {
				return err
			}
			var u feedback.Update
			if len(args) == 2 {
				u.Status = &args[1]
			}
			if cmd.Flags().Changed("note") {
				u.TriageNote = &note
			}
			if cmd.Flags().Changed("task") {
				u.TaskRef = &task
			}
			if cmd.Flags().Changed("duplicate-of") {
				u.DuplicateOf = &dupOf
			}
			e, err := fb.Triage(cmd.Context(), viewer, id, u)
			if err != nil {
				return err
			}
			return a.printFeedback(e)
		},
	}
	cmd.Flags().StringVar(&note, "note", "", "Triage note")
	cmd.Flags().StringVar(&task, "task", "", "Link to a task (e.g. PTM-170); empty clears the link")
	cmd.Flags().Int64Var(&dupOf, "duplicate-of", 0, "Mark as a duplicate of another feedback id")
	return cmd
}

func (a *App) newFeedbackAddCmd() *cobra.Command {
	var category, tool, severity, details, suggestion, example string
	cmd := &cobra.Command{
		Use:   "add <summary>",
		Short: "Record feedback about ptm (agents with MCP use ptm_feedback instead)",
		Example: `  ptm feedback add "ptm next is too long for a hook" --category efficiency --tool ptm_next \
    --suggestion "a --brief mode with counts only"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, fb, _, me, err := a.feedbackContext(ctx)
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			if tool != "" && !strings.HasPrefix(tool, "ptm_") {
				tool = "ptm_" + tool
			}
			project := strings.TrimSpace(a.ProjectFlag)
			e, dup, err := fb.Add(ctx, feedback.Input{
				UserID: me.ID, UserHandle: me.Handle, AuthorRole: string(role), AuthorName: name,
				ClientName: "ptm-cli", ProjectKey: project, Category: category, Tool: tool, Severity: severity,
				Summary: args[0], Details: details, Suggestion: suggestion, Example: example,
			})
			if err != nil {
				return err
			}
			if dup && !a.JSONOutput && !a.Quiet {
				fmt.Fprintf(a.Out, "Already reported; count is now %d.\n", e.Count)
			}
			return a.printFeedback(e)
		},
	}
	cmd.Flags().StringVar(&category, "category", "", "Required: "+strings.Join(feedback.Categories, ", "))
	cmd.Flags().StringVar(&tool, "tool", "", "The ptm tool it is about (e.g. ptm_add)")
	cmd.Flags().StringVar(&severity, "severity", "", "low, medium (default) or high")
	cmd.Flags().StringVar(&details, "details", "", "What happened")
	cmd.Flags().StringVar(&suggestion, "suggestion", "", "What would work better")
	cmd.Flags().StringVar(&example, "example", "", "The call made and what was expected")
	return cmd
}

func (a *App) newFeedbackPromoteCmd() *cobra.Command {
	var title, parent string
	cmd := &cobra.Command{
		Use:   "promote <id>...",
		Short: "Turn feedback into one task in a project (-p), linking each entry to it",
		Long: `Creates one task, tagged feedback, whose description collects the given entries (summary,
details, suggestion, tool, counts, client). Each entry moves to planned and links to the task;
when the task is done the entries become done (ptm feedback list/show sync them).`,
		Example: `  ptm feedback promote 3 4 -p PTM --title "Make ptm_add batch errors name the item"`,
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ids := make([]int64, 0, len(args))
			for _, arg := range args {
				id, err := parseFeedbackID(arg)
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			ctx := cmd.Context()
			st, fb, viewer, _, err := a.feedbackContext(ctx)
			if err != nil {
				return err
			}
			projKey, err := a.resolveProjectKey(ctx)
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			res, err := fb.Promote(ctx, viewer, st, feedback.PromoteInput{
				IDs: ids, ProjectKey: projKey, Title: title, ParentRef: parent, ActorRole: role, ActorName: name,
			})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Task.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Created %s: %s\n", res.Task.Key, res.Task.Title)
			for _, e := range res.Entries {
				fmt.Fprintln(a.Out, "  "+feedbackLine(e, false))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&title, "title", "", "Task title (default: the first entry's summary)")
	cmd.Flags().StringVar(&parent, "parent", "", "Parent task for the new task")
	return cmd
}
