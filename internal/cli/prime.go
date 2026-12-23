package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// newPrimeCmd keeps session hooks from before ptm prime was retired (PTM-932) harmless: hooks
// written by ptm setup may still run it, and one that fails can block a compaction. It takes
// any flags, does nothing and succeeds.
func (a *App) newPrimeCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "prime",
		Short:              "Retired: does nothing; remove the hooks that call it",
		Hidden:             true,
		DisableFlagParsing: true,
		// Not even a bad $PTM_ACTOR may fail it.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(_ *cobra.Command, args []string) error {
			if strings.Contains(strings.Join(args, " "), "antigravity") {
				fmt.Fprintln(a.Out, "{}") // --format antigravity: the hook's output is parsed
			}
			return nil
		},
	}
}
