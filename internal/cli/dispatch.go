package cli

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"ptm/internal/calibrate"
	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/orchstore"
	"ptm/internal/store"
)

// ptm dispatch (PTM-400): the same dispatch operations as the web UI and /api/v1 (spec §5.8).
// Starting, cancelling, retrying and redirecting runs record a dispatch request; the ptm MCP
// server, which reaches ptm-link, carries it out. Writes are the user's (--actor user).

type dispatchTargetFlags struct {
	band                    int
	provider, model, effort string
}

func (f *dispatchTargetFlags) add(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.band, "band", 0, "Route in exactly this band (1-9)")
	cmd.Flags().StringVar(&f.provider, "provider", "", "Use this provider's model (with --model)")
	cmd.Flags().StringVar(&f.model, "model", "", "Use this model (with --provider)")
	cmd.Flags().StringVar(&f.effort, "effort", "", "With --model: this effort (low, medium, high, xhigh, max)")
}

func (f dispatchTargetFlags) target() dispatch.Target {
	return dispatch.Target{Band: f.band, Provider: f.provider, Model: f.model, Effort: f.effort}
}

func (f dispatchTargetFlags) payload() model.DispatchRequestPayload {
	return model.DispatchRequestPayload{Band: f.band, Provider: f.provider, Model: f.model, Effort: f.effort}
}

// dispatchUser refuses dispatch writes unless the actor is the user.
func (a *App) dispatchUser() (string, error) {
	role, name, err := a.actor()
	if err != nil {
		return "", err
	}
	if role != model.OwnerUser {
		return "", model.NewAppError(model.ErrCodeForbidden, "only the user can start or control dispatch runs",
			"Run it yourself with --actor user (or $PTM_ACTOR=user).")
	}
	if name == "" {
		name = "user"
	}
	return name, nil
}

func parseRunID(s string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(s), "#"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("run id %q is not a positive number", s), "See `ptm dispatch runs`.")
	}
	return id, nil
}

func (a *App) newDispatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Preview, start and control dispatched runs (agents and scripts on ptm-link)",
		Long: `Dispatch hands ready tasks to agents or scripts on your ptm-link machines.

plan previews the route; run, cancel, retry and redirect record a request that the ptm MCP server
(which reaches ptm-link) carries out within seconds. See the request's outcome with
'ptm dispatch requests' and the runs with 'ptm dispatch runs'. Starting and controlling runs is
the user's: pass --actor user.`,
		Example: `  ptm dispatch plan PTM-12
  ptm --actor user dispatch run PTM-12 --band 3
  ptm --actor user dispatch redirect 41 --provider antigravity --model gemini-4-hydrogen --effort high
  ptm dispatch runs --active`,
	}
	cmd.AddCommand(a.newDispatchPlanCmd(), a.newDispatchRunCmd(), a.newDispatchRunsCmd(), a.newDispatchRequestsCmd(),
		a.newDispatchControlCmd(model.RequestCancel), a.newDispatchControlCmd(model.RequestRetry), a.newDispatchControlCmd(model.RequestRedirect),
		a.newDispatchSettingsCmd(), a.newDispatchMachinesCmd(), a.newDispatchModelsCmd())
	return cmd
}

func (a *App) newDispatchPlanCmd() *cobra.Command {
	var tf dispatchTargetFlags
	var script, readOnly bool
	cmd := &cobra.Command{
		Use:   "plan TASK",
		Short: "Show how a task would be dispatched now, without starting it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project, err := a.resolveProjectKey(cmd.Context())
			if err != nil {
				return err
			}
			o := &dispatch.Orchestrator{Store: orchstore.Store{S: st}, Dossier: st.GetContext}
			plan, err := o.PreviewWithOpts(cmd.Context(), project, args[0], tf.target(), script, readOnly)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(plan)
			}
			if plan.Deferred {
				fmt.Fprintf(a.Out, "%s cannot be dispatched now (%s): %s\n", plan.TaskKey, plan.DeferCode, plan.DeferReason)
				if plan.ResumeAt != "" {
					fmt.Fprintf(a.Out, "Earliest cooldown ends %s.\n", plan.ResumeAt)
				}
				return nil
			}
			fmt.Fprintf(a.Out, "%s: %s, band %d", plan.TaskKey, plan.ExecutionMode, plan.Band)
			if readOnly {
				fmt.Fprint(a.Out, " [read-only]")
			}
			if plan.NeedsApproval {
				fmt.Fprint(a.Out, " (needs your approval: R3)")
			}
			fmt.Fprintln(a.Out)
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "MACHINE\tADAPTER\tPROVIDER/MODEL\tEFFORT\tTIER\tAPPROVAL")
			for _, c := range plan.Candidates {
				tier := "-"
				if c.Profile.ExpenseTier != nil {
					tier = fmt.Sprintf("E%d", *c.Profile.ExpenseTier)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%s\t%s\t%v\n", c.Machine, c.Adapter, c.Profile.Provider, c.Profile.ModelSlug,
					orDash(c.Profile.Effort), tier, c.NeedsApproval)
			}
			_ = tw.Flush()
			for _, r := range plan.Reasons {
				fmt.Fprintln(a.Out, "  - "+r)
			}
			return nil
		},
	}
	tf.add(cmd)
	cmd.Flags().BoolVar(&script, "script", false, "Preview a zero-token script run (band 0)")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Preview a read-only verification/review run (skips file-overlap checks, makes no repo edits)")
	return cmd
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) printRequest(q model.DispatchRequest) {
	target := q.TaskKey
	if q.RunID != nil {
		target = fmt.Sprintf("run %d (%s)", *q.RunID, q.TaskKey)
	}
	fmt.Fprintf(a.Out, "Request %d: %s %s is %s.", q.ID, q.Action, target, q.State)
	if q.State == model.RequestPending {
		fmt.Fprint(a.Out, " The ptm MCP server carries it out within seconds; check `ptm dispatch requests`.")
	}
	fmt.Fprintln(a.Out)
}

func (a *App) newDispatchRunCmd() *cobra.Command {
	var tf dispatchTargetFlags
	var parentBranch string
	var script []string
	var readOnly bool
	cmd := &cobra.Command{
		Use:   "run TASK...",
		Short: "Dispatch one or more tasks (user only)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			by, err := a.dispatchUser()
			if err != nil {
				return err
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project, err := a.resolveProjectKey(cmd.Context())
			if err != nil {
				return err
			}
			p := tf.payload()
			p.ParentBranch, p.Script, p.ReadOnly = parentBranch, script, readOnly
			var made []model.DispatchRequest
			var errs []string
			var refused error
			for _, t := range args {
				q, err := st.EnqueueDispatchRequest(cmd.Context(), model.NewDispatchRequest{ProjectKey: project, TaskKey: t,
					Action: model.RequestDispatch, Payload: p, RequestedBy: by})
				if err != nil {
					refused = cmp.Or(refused, err)
					errs = append(errs, t+": "+err.Error())
					continue
				}
				made = append(made, q)
			}
			if a.JSONOutput && len(made) > 0 {
				return a.printJSON(map[string]any{"requests": made, "errors": errs})
			}
			for _, q := range made {
				a.printRequest(q)
			}
			if len(args) > 1 && !a.JSONOutput {
				for _, e := range errs {
					fmt.Fprintln(a.ErrOut, "Not dispatched: "+e)
				}
			}
			if len(made) == 0 {
				return refused
			}
			return nil
		},
	}
	tf.add(cmd)
	cmd.Flags().StringVar(&parentBranch, "parent-branch", "", "Branch the work merges into (default: the checkout's default branch)")
	cmd.Flags().StringArrayVar(&script, "script", nil, "Run a zero-token script instead of a model: one argv element per flag")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Run as a read-only verification/review (no repo edits, no merge; findings go to resolution)")
	return cmd
}

func (a *App) newDispatchRunsCmd() *cobra.Command {
	var active bool
	var limit int
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List dispatch runs, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project := ""
			if !a.AllProjects {
				if project, err = a.resolveProjectKey(cmd.Context()); err != nil {
					return err
				}
			}
			runs, err := st.ListDispatchRuns(cmd.Context(), store.DispatchRunFilter{ProjectKey: project, ActiveOnly: active, Limit: limit})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(runs)
			}
			if len(runs) == 0 {
				fmt.Fprintln(a.Out, "No dispatch runs.")
				return nil
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "RUN\tTASK\tSTATE\tRISK\tBAND\tMODEL\tMACHINE\tMOVE\tNOTE")
			for _, r := range runs {
				m := "script"
				if r.ExecutionMode != model.ExecScript {
					m = strings.TrimSuffix(r.Provider+"/"+r.Model+"@"+r.Effort, "@")
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", r.ID, r.TaskKey, r.State, r.RiskLevel, r.Band, m,
					orDash(r.Machine), orDash(r.Move), r.StatusNote)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&active, "active", false, "Only runs that have not finished")
	cmd.Flags().IntVar(&limit, "limit", 50, "Most runs to show")
	return cmd
}

func (a *App) newDispatchRequestsCmd() *cobra.Command {
	var open bool
	cmd := &cobra.Command{
		Use:   "requests",
		Short: "List dispatch requests and their outcomes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project := ""
			if !a.AllProjects {
				if project, err = a.resolveProjectKey(cmd.Context()); err != nil {
					return err
				}
			}
			reqs, err := st.ListDispatchRequests(cmd.Context(), store.DispatchRequestFilter{ProjectKey: project, OpenOnly: open})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(reqs)
			}
			if len(reqs) == 0 {
				fmt.Fprintln(a.Out, "No dispatch requests.")
				return nil
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tACTION\tTASK\tRUN\tSTATE\tRESULT\tERROR")
			for _, q := range reqs {
				run, res := "-", "-"
				if q.RunID != nil {
					run = fmt.Sprint(*q.RunID)
				}
				if q.ResultRunID != nil {
					res = fmt.Sprint(*q.ResultRunID)
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", q.ID, q.Action, q.TaskKey, run, q.State, res, q.Error)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&open, "open", false, "Only requests not carried out yet")
	return cmd
}

func (a *App) newDispatchControlCmd(action string) *cobra.Command {
	var tf dispatchTargetFlags
	var reason string
	short := map[string]string{
		model.RequestCancel:   "Cancel an active run; its work stays committed on the task branch (user only)",
		model.RequestRetry:    "Dispatch a failed or cancelled run's task again (user only)",
		model.RequestRedirect: "Move an active run to another band or model, continuing its committed work (user only)",
	}[action]
	cmd := &cobra.Command{
		Use:   action + " RUN",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			by, err := a.dispatchUser()
			if err != nil {
				return err
			}
			id, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			p := tf.payload()
			p.Reason = reason
			q, err := st.EnqueueDispatchRequest(cmd.Context(), model.NewDispatchRequest{RunID: id, Action: action, Payload: p, RequestedBy: by})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(q)
			}
			a.printRequest(q)
			return nil
		},
	}
	if action != model.RequestCancel {
		tf.add(cmd)
	}
	if action != model.RequestRetry {
		cmd.Flags().StringVar(&reason, "reason", "", "Why, shown on the run")
	}
	return cmd
}

func (a *App) newDispatchSettingsCmd() *cobra.Command {
	var mode, adapter string
	var paused, allowTraining bool
	var maxParallel, softParallel, approveFrom, consultBand, reviewOffset, maxVerify, maxEsc, maxFail int
	var agentApproveFrom, agentMaxActive, agentMaxSpawnsPerHour, agentMaxPendingApprovals int
	var budget, startTarget, exploreRate float64
	var exploreCap int
	cmd := &cobra.Command{
		Use:   "settings",
		Short: "Show or change the project's dispatch settings (changes: user only)",
		Example: `  ptm dispatch settings
  ptm --actor user dispatch settings --paused=true
  ptm --actor user dispatch settings --allow-training-free-tiers=false`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project, err := a.resolveProjectKey(cmd.Context())
			if err != nil {
				return err
			}
			var patch model.DispatchSettingsPatch
			changed := false
			f := cmd.Flags()
			setStr := func(name string, v string, dst **string) {
				if f.Changed(name) {
					*dst, changed = &v, true
				}
			}
			setInt := func(name string, v int, dst **int) {
				if f.Changed(name) {
					*dst, changed = &v, true
				}
			}
			setStr("mode", mode, &patch.Mode)
			setStr("adapter", adapter, &patch.PreferredAdapter)
			setInt("max-parallel", maxParallel, &patch.MaxParallelRuns)
			setInt("soft-parallel", softParallel, &patch.SoftParallelRuns)
			setInt("approve-from-expense", approveFrom, &patch.ApproveFromExpense)
			setInt("agent-approve-from-expense", agentApproveFrom, &patch.AgentApproveFromExpense)
			setInt("agent-max-active", agentMaxActive, &patch.AgentMaxActiveRuns)
			setInt("agent-max-spawns-per-hour", agentMaxSpawnsPerHour, &patch.AgentMaxSpawnsPerHour)
			setInt("agent-max-pending-approvals", agentMaxPendingApprovals, &patch.AgentMaxPendingApprovals)
			setInt("consult-band", consultBand, &patch.ConsultBand)
			setInt("review-band-offset", reviewOffset, &patch.ReviewBandOffset)
			setInt("max-verify-retries", maxVerify, &patch.MaxVerifyRetries)
			setInt("max-escalations", maxEsc, &patch.MaxEscalations)
			setInt("max-failovers", maxFail, &patch.MaxFailovers)
			if f.Changed("paused") {
				patch.DispatchPaused, changed = &paused, true
			}
			if f.Changed("allow-training-free-tiers") {
				patch.AllowTrainingFreeTiers, changed = &allowTraining, true
			}
			if f.Changed("daily-budget-usd") {
				patch.DailyBudgetUSD, changed = &budget, true
			}
			if f.Changed("start-band-target") {
				patch.StartBandTarget, changed = &startTarget, true
			}
			if f.Changed("explore-rate") {
				patch.ExploreRate, changed = &exploreRate, true
			}
			setInt("explore-cap", exploreCap, &patch.ExploreDailyCap)
			var ds model.DispatchSettings
			if changed {
				if _, err := a.dispatchUser(); err != nil {
					return err
				}
				ds, err = st.UpdateDispatchSettings(cmd.Context(), project, patch)
			} else {
				ds, err = st.GetDispatchSettings(cmd.Context(), project)
			}
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(ds)
			}
			fmt.Fprintf(a.Out, "%s dispatch: mode %s, adapter %s, paused %v\n", ds.ProjectKey, ds.Mode, ds.PreferredAdapter, ds.DispatchPaused)
			fmt.Fprintf(a.Out, "  parallel runs: soft %d, max %d; verify retries %d; escalations %d; failovers %d\n",
				ds.SoftParallelRuns, ds.MaxParallelRuns, ds.MaxVerifyRetries, ds.MaxEscalations, ds.MaxFailovers)
			fmt.Fprintf(a.Out, "  approval from expense tier E%d; consult band %d; reviewer %d bands above the worker; daily budget $%.2f; models that train on data allowed: %v\n",
				ds.ApproveFromExpense, ds.ConsultBand, ds.ReviewBandOffset, ds.DailyBudgetUSD, ds.AllowTrainingFreeTiers)
			fmt.Fprintf(a.Out, "  agent dispatch: approval from E%d, max active %d, max spawns/hr %d, max pending approvals %d\n",
				ds.AgentApproveFromExpense, ds.AgentMaxActiveRuns, ds.AgentMaxSpawnsPerHour, ds.AgentMaxPendingApprovals)
			learned := "none (defaults)"
			if len(ds.StartBands) > 0 {
				var parts []string
				for _, d := range calibrate.Difficulties {
					if b, ok := ds.StartBands[string(d)]; ok {
						parts = append(parts, fmt.Sprintf("%s → %d", d, b))
					}
				}
				learned = strings.Join(parts, ", ")
			}
			fmt.Fprintf(a.Out, "  starting-band target first-pass rate %.2f; learned starting bands: %s\n", ds.StartBandTarget, learned)
			fmt.Fprintf(a.Out, "  exploration: %.2f of first runs start one band lower, at most %d a day\n", ds.ExploreRate, ds.ExploreDailyCap)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&mode, "mode", "", "manual, supervised or auto")
	f.StringVar(&adapter, "adapter", "", "Preferred runner adapter (t3, headless, openai_compat, ...)")
	f.BoolVar(&paused, "paused", false, "Stop new launches (true) or allow them again (false)")
	f.BoolVar(&allowTraining, "allow-training-free-tiers", true, "Let models that train on the data they are sent run this project's tasks")
	f.IntVar(&maxParallel, "max-parallel", 0, "Hard cap on parallel runs (R3 above it)")
	f.IntVar(&softParallel, "soft-parallel", 0, "Soft cap on parallel runs (R2 above it)")
	f.IntVar(&approveFrom, "approve-from-expense", 0, "Runs at this expense tier or above need approval (6 = never)")
	f.IntVar(&agentApproveFrom, "agent-approve-from-expense", 0, "Agent-spawned runs at this expense tier or above need approval (0 = always, 6 = defer to project)")
	f.IntVar(&agentMaxActive, "agent-max-active", 0, "Max concurrent active agent-spawned runs per agent (0 = disabled)")
	f.IntVar(&agentMaxSpawnsPerHour, "agent-max-spawns-per-hour", 0, "Max agent-spawned runs per project per hour (0 = disabled)")
	f.IntVar(&agentMaxPendingApprovals, "agent-max-pending-approvals", 0, "Max awaiting_approval runs per project for agent spawns")
	f.IntVar(&consultBand, "consult-band", 0, "Band of the failure-diagnosis consult")
	f.IntVar(&reviewOffset, "review-band-offset", 0, "Bands above the worker that the reviewer of a change with no verify_cmds runs at (0-8, capped at band 9)")
	f.IntVar(&maxVerify, "max-verify-retries", 0, "Verify retries before escalating")
	f.IntVar(&maxEsc, "max-escalations", 0, "Escalation moves per task")
	f.IntVar(&maxFail, "max-failovers", 0, "Rate-limit failovers per task")
	f.Float64Var(&budget, "daily-budget-usd", 0, "Daily budget in USD (0 = none)")
	f.Float64Var(&startTarget, "start-band-target", 0, "First-pass rate (0-1] a band must reach to become a difficulty's learned starting band")
	f.Float64Var(&exploreRate, "explore-rate", 0, "Share (0-0.5) of first dispatches started one band below the starting band, so starting bands can fall (0 = off)")
	f.IntVar(&exploreCap, "explore-cap", 0, "Most exploring runs a project starts per UTC day (0 = none)")
	return cmd
}

func (a *App) newDispatchMachinesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "machines",
		Short: "List the ptm-link machines and what they last reported they can run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			ms, err := st.ListMachineCapabilities(cmd.Context())
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(ms)
			}
			if len(ms) == 0 {
				fmt.Fprintln(a.Out, "No ptm-link machine has reported yet.")
				return nil
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "MACHINE\tOS/ARCH\tDISPATCH\tMAX RUNS\tREPORTED")
			for _, m := range ms {
				fmt.Fprintf(tw, "%s\t%s/%s\t%v\t%d\t%s\n", m.Machine, m.OS, m.Arch, m.DispatchEnabled, m.MaxConcurrency, m.UpdatedAt)
			}
			return tw.Flush()
		},
	}
}

func (a *App) newDispatchModelsCmd() *cobra.Command {
	var band int
	cmd := &cobra.Command{
		Use:   "models",
		Short: "List the model ladder (bands, expense tiers) and provider cooldowns",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			project := ""
			if !a.AllProjects && strings.TrimSpace(a.ProjectFlag) != "" {
				project = a.ProjectFlag
			}
			profiles, err := st.ListModelProfiles(cmd.Context(), store.ModelProfileFilter{ProjectKey: project, Band: band})
			if err != nil {
				return err
			}
			health, err := st.ListProviderHealth(cmd.Context())
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"profiles": profiles, "health": health})
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tBAND\tPROVIDER/MODEL\tEFFORT\tTIER\tENABLED")
			for _, p := range profiles {
				tier := "-"
				if p.ExpenseTier != nil {
					tier = fmt.Sprintf("E%d", *p.ExpenseTier)
				}
				fmt.Fprintf(tw, "%d\t%d\t%s/%s\t%s\t%s\t%v\n", p.ID, p.Band, p.Provider, p.ModelSlug, orDash(p.Effort), tier, p.Enabled)
			}
			_ = tw.Flush()
			for _, h := range health {
				if h.State != model.ProviderHealthy {
					fmt.Fprintf(a.Out, "%s (%s): %s until %s %s\n", h.Provider, h.Scope, h.State, orDash(h.CooldownUntil), h.StatusNote)
				}
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&band, "band", 0, "Only this band")
	return cmd
}
