package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"ptm/internal/model"
)

func (a *App) newCostCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cost",
		Short: "Show tokens and cost per model and effort level, with expense tiers",
		Long: `Totals task attempts per provider, model and effort level: attempts, finished tasks,
tokens by class, cost the provider charged (reported) and cost at list price (estimated), cost
per finished task, and the model's current expense tier, followed by recent tier moves.

On a subscription the list-price estimate shows how heavily a model draws on quota; it is not
money spent.`,
		Example: `  ptm cost
  ptm cost --all-projects --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				if projKey, err = a.resolveProjectKey(cmd.Context()); err != nil {
					return err
				}
			}
			rep, err := st.CostReport(cmd.Context(), projKey, a.AllProjects)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(rep)
			}
			a.renderCostReport(rep)
			return nil
		},
	}
}

func usd(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("$%.2f", *v)
}

func tierText(cur, pending *int) string {
	s := "-"
	if cur != nil {
		s = fmt.Sprintf("E%d", *cur)
	}
	if pending != nil {
		s += fmt.Sprintf(" (E%d pending)", *pending)
	}
	return s
}

func (a *App) renderCostReport(rep model.CostReport) {
	if rep.Attempts == 0 {
		fmt.Fprintln(a.Out, "No task attempts recorded yet.")
	} else {
		tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PROVIDER/MODEL\tEFFORT\tATTEMPTS\tDONE\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tREPORTED\tESTIMATED\tPER DONE\tUNPRICED\tTIER")
		line := func(name, effort string, s model.CostRowStats, tier string) {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%d\t%s\n", name, effort, s.Attempts, s.Done,
				s.InputTokens, s.OutputTokens, s.CachedTokens, s.CacheWriteTokens,
				usd(s.ReportedUSD), usd(s.EstimatedUSD), usd(s.CostPerDone), s.Unpriced, tier)
		}
		for _, r := range rep.Rows {
			name := strings.Trim(r.Provider+"/"+r.Model, "/")
			if name == "" {
				name = "unknown"
			}
			effort := r.Effort
			if effort == "" {
				effort = "-"
			}
			line(name, effort, r.CostRowStats, tierText(r.ExpenseTier, r.PendingTier))
		}
		line("TOTAL", "", rep.CostRowStats, "")
		_ = tw.Flush()
	}
	if len(rep.UnpricedModels) > 0 {
		fmt.Fprintln(a.Out, "\nNo price, so missing from the cost (tokens in all usage here):")
		tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
		for _, m := range rep.UnpricedModels {
			fmt.Fprintf(tw, "%s\t%d input, %d output, %d cache read, %d cache write\n", m.Name(),
				m.InputTokens, m.OutputTokens, m.CachedTokens, m.CacheWriteTokens)
		}
		_ = tw.Flush()
	}
	if len(rep.TierChanges) > 0 {
		fmt.Fprintln(a.Out, "\nExpense tier moves (newest first):")
		tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
		for _, c := range rep.TierChanges {
			from := "?"
			if c.FromTier != nil {
				from = fmt.Sprintf("E%d", *c.FromTier)
			}
			fmt.Fprintf(tw, "#%d\t%s/%s\t%s\t%s -> E%d\t%s\t%s\n", c.ID, c.Provider, c.ModelSlug, c.Effort, from, c.ToTier, c.Status, c.CreatedAt)
		}
		_ = tw.Flush()
	}
	fmt.Fprintln(a.Out, "\n"+rep.Note)
}
