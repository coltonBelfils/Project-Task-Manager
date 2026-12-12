package cli

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"ptm/internal/accounts"
	"ptm/internal/model"
	"ptm/internal/store"
)

// remoteFlags selects where `ptm user` and `ptm token` act: the local database as the local
// user (default), or a hosted server's /v1 API as the user who owns the token.
type remoteFlags struct {
	url       string
	tokenFile string
}

func (f *remoteFlags) register(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVar(&f.url, "remote", "", "Manage accounts on a hosted ptm server at this base URL instead of the local database (default $PTM_REMOTE_URL)")
	cmd.PersistentFlags().StringVar(&f.tokenFile, "token-file", "", "File holding your API token for --remote (default $PTM_REMOTE_TOKEN, then $PTM_REMOTE_TOKEN_FILE)")
}

// accountsService returns the Service the flags select.
func (a *App) accountsService(f *remoteFlags) (accounts.Service, error) {
	url := strings.TrimSpace(f.url)
	if url == "" {
		url = strings.TrimSpace(os.Getenv("PTM_REMOTE_URL"))
	}
	if url == "" {
		if f.tokenFile != "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "--token-file requires --remote (or $PTM_REMOTE_URL)", "")
		}
		if _, err := a.ensureStore(); err != nil {
			return nil, err
		}
		return accounts.NewLocal(a.conn, store.LocalUserID), nil
	}
	token, err := remoteToken(f.tokenFile)
	if err != nil {
		return nil, err
	}
	return accounts.NewClient(url, token, nil)
}

func remoteToken(tokenFile string) (string, error) {
	path := strings.TrimSpace(tokenFile)
	if path == "" {
		if tok := strings.TrimSpace(os.Getenv("PTM_REMOTE_TOKEN")); tok != "" {
			return tok, nil
		}
		path = strings.TrimSpace(os.Getenv("PTM_REMOTE_TOKEN_FILE"))
	}
	if path == "" {
		return "", model.NewAppError(model.ErrCodeValidation, "no API token for the remote server",
			"set $PTM_REMOTE_TOKEN or $PTM_REMOTE_TOKEN_FILE, or pass --token-file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("read token file: %v", err), "")
	}
	return strings.TrimSpace(string(b)), nil
}

const accountsLong = `Without --remote these act on the local database as the built-in "local" user, which owns
every project created by the local CLI, stdio MCP server and web UI, and is an admin. With
--remote URL ($PTM_REMOTE_URL) they call a hosted ptm server's /v1 API as the user who owns the
token in $PTM_REMOTE_TOKEN, $PTM_REMOTE_TOKEN_FILE or --token-file.

Admins can manage every user and token; other users can see themselves, change their display
name and manage their own tokens. "me" means the acting user wherever a handle is accepted.`

func (a *App) newUserCmd() *cobra.Command {
	var rf remoteFlags
	cmd := &cobra.Command{
		Use:   "user",
		Short: "Manage user accounts (for hosted, multi-user servers)",
		Long: `Each user owns their projects and can see only those. Users authenticate to a hosted server
(ptm mcp --http, AWS Lambda) with API tokens; see ` + "`ptm token`" + `.

` + accountsLong,
		Example: `  ptm user me
  ptm user add alice --name "Alice Doe"
  ptm --json user list --remote https://abc.lambda-url.us-east-1.on.aws
  ptm user update alice --disable`,
	}
	rf.register(cmd)

	me := &cobra.Command{
		Use:   "me",
		Short: "Show the acting user",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			u, err := svc.Me(cmd.Context())
			if err != nil {
				return err
			}
			return a.printUser(u)
		},
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List users (admin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			users, err := svc.ListUsers(cmd.Context())
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(users)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "HANDLE\tNAME\tROLE\tSTATUS\tCREATED")
			for _, u := range users {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", u.Handle, dash(u.DisplayName), userRole(u), userStatus(u), shortTime(u.CreatedAt))
			}
			return tw.Flush()
		},
	}

	show := &cobra.Command{
		Use:   "show <handle>",
		Short: "Show a user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			u, err := svc.GetUser(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.printUser(u)
		},
	}

	var addName string
	var addAdmin bool
	add := &cobra.Command{
		Use:   "add <handle>",
		Short: "Create a user (admin)",
		Long:  "Creates a user. Handles are 2-32 characters: a lowercase letter, then lowercase letters, digits, '-' or '_'. Create a token for the new user with `ptm token create --user <handle>`.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			u, err := svc.CreateUser(cmd.Context(), accounts.CreateUserRequest{Handle: args[0], DisplayName: addName, Admin: addAdmin})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(u)
			}
			fmt.Fprintf(a.Out, "Created user %s. Next: ptm token create --user %s\n", u.Handle, u.Handle)
			return nil
		},
	}
	add.Flags().StringVar(&addName, "name", "", "Display name")
	add.Flags().BoolVar(&addAdmin, "admin", false, "Make the user an admin")

	var upName string
	var upAdmin, upDisable, upEnable bool
	update := &cobra.Command{
		Use:   "update <handle>",
		Short: "Change a user's display name, admin flag or disabled state",
		Long:  "Users can change their own display name. --admin, --disable and --enable are admin only, and nobody can remove their own admin flag or disable themselves. Disabling a user immediately rejects all of their tokens; their projects are kept.",
		Example: `  ptm user update me --name "Colt"
  ptm user update alice --admin=true
  ptm user update alice --disable`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var in accounts.UpdateUserRequest
			if cmd.Flags().Changed("name") {
				in.DisplayName = &upName
			}
			if cmd.Flags().Changed("admin") {
				in.Admin = &upAdmin
			}
			if upDisable && upEnable {
				return model.NewAppError(model.ErrCodeValidation, "--disable and --enable conflict", "")
			}
			if upDisable || upEnable {
				d := upDisable
				in.Disabled = &d
			}
			if in.DisplayName == nil && in.Admin == nil && in.Disabled == nil {
				return model.NewAppError(model.ErrCodeValidation, "nothing to update", "pass --name, --admin, --disable or --enable")
			}
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			u, err := svc.UpdateUser(cmd.Context(), args[0], in)
			if err != nil {
				return err
			}
			return a.printUser(u)
		},
	}
	update.Flags().StringVar(&upName, "name", "", "New display name")
	update.Flags().BoolVar(&upAdmin, "admin", false, "Set the admin flag (--admin=false to remove it)")
	update.Flags().BoolVar(&upDisable, "disable", false, "Disable the user")
	update.Flags().BoolVar(&upEnable, "enable", false, "Re-enable the user")

	cmd.AddCommand(me, list, show, add, update)
	return cmd
}

func (a *App) newTokenCmd() *cobra.Command {
	var rf remoteFlags
	var user string
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage API tokens for hosted servers",
		Long: `API tokens authenticate a user to a hosted ptm server: MCP clients send them as
"Authorization: Bearer ptm_...". Only a SHA-256 digest is stored; the token itself is shown once,
when it is created. Use one token per machine or agent so each can be revoked on its own.

` + accountsLong,
		Example: `  ptm token create --name laptop
  ptm token create --user alice --name ci --ttl 90d
  ptm token list --user alice
  ptm token revoke ptm_1a2b3c4d --user alice`,
	}
	rf.register(cmd)
	cmd.PersistentFlags().StringVarP(&user, "user", "u", "me", "Whose tokens (admins can name any user)")

	list := &cobra.Command{
		Use:   "list",
		Short: "List a user's tokens (never their secrets)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			tokens, err := svc.ListTokens(cmd.Context(), user)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tokens)
			}
			if len(tokens) == 0 {
				fmt.Fprintln(a.Out, "No tokens.")
				return nil
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tPREFIX\tNAME\tSTATUS\tCREATED\tLAST USED\tEXPIRES")
			for _, t := range tokens {
				label := dash(t.Name)
				if t.WorkerTask != "" {
					label += " (worker " + t.WorkerTask + " as " + t.WorkerAgent + ")"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Prefix, label, tokenStatus(t),
					shortTime(t.CreatedAt), dash(shortTime(t.LastUsedAt)), dash(shortTime(t.ExpiresAt)))
			}
			return tw.Flush()
		},
	}

	var name, ttl, workerTask, workerAgent string
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a token and print it once",
		Long: "Creates an API token and prints it. It cannot be shown again: store it in a password manager or a file only you can read. --ttl accepts days (30d) or a duration (720h); tokens do not expire by default.\n\n" +
			"--worker KEY makes a worker token instead: it opens only /mcp?worker=KEY on the server, as one agent (--agent, default worker-<key>), and nothing else. " +
			"It lasts 24h by default (at most 7d) and stops working when the task is done, cancelled or deleted. Use it for a worker you set up by hand.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			tok, err := svc.CreateToken(cmd.Context(), user, accounts.CreateTokenRequest{Name: name, TTL: ttl, WorkerTask: workerTask, Agent: workerAgent})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tok)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, tok.Token)
				return nil
			}
			fmt.Fprintln(a.Out, tok.Token)
			fmt.Fprintf(a.ErrOut, "Created token %d (%s) for %s. This is the only time it is shown.\n", tok.ID, tok.Prefix, tok.UserHandle)
			if tok.WorkerTask != "" {
				fmt.Fprintf(a.ErrOut, "It opens only the worker profile of %s, as agent %s: %s\n", tok.WorkerTask, tok.WorkerAgent,
					workerMCPURL(rf.url, tok.WorkerTask, tok.WorkerAgent))
			}
			return nil
		},
	}
	create.Flags().StringVar(&name, "name", "", "Label, e.g. the machine or agent that will use it")
	create.Flags().StringVar(&ttl, "ttl", "", "Lifetime, e.g. 90d or 720h (default: no expiry; 24h for --worker)")
	create.Flags().StringVar(&workerTask, "worker", "", "Make a worker token that opens only this task's worker profile (e.g. LOW-12)")
	create.Flags().StringVar(&workerAgent, "agent", "", "With --worker: the worker's agent name (default worker-<key>)")

	revoke := &cobra.Command{
		Use:   "revoke <id|prefix>",
		Short: "Revoke a token by its ID or prefix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := a.accountsService(&rf)
			if err != nil {
				return err
			}
			tok, err := svc.RevokeToken(cmd.Context(), user, args[0])
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tok)
			}
			fmt.Fprintf(a.Out, "Revoked token %d (%s) of %s.\n", tok.ID, tok.Prefix, tok.UserHandle)
			return nil
		},
	}

	cmd.AddCommand(list, create, revoke)
	return cmd
}

func (a *App) printUser(u model.User) error {
	if a.JSONOutput {
		return a.printJSON(u)
	}
	fmt.Fprintf(a.Out, "%s", u.Handle)
	if u.DisplayName != "" {
		fmt.Fprintf(a.Out, " (%s)", u.DisplayName)
	}
	fmt.Fprintf(a.Out, "\n  id: %d\n  role: %s\n  status: %s\n  created: %s\n", u.ID, userRole(u), userStatus(u), u.CreatedAt)
	return nil
}

func userRole(u model.User) string {
	if u.IsAdmin {
		return "admin"
	}
	return "user"
}

func userStatus(u model.User) string {
	if u.Disabled {
		return "disabled"
	}
	return "active"
}

func tokenStatus(t model.APIToken) string {
	switch {
	case t.RevokedAt != "":
		return "revoked"
	case !t.Active:
		return "expired"
	default:
		return "active"
	}
}

// shortTime trims an RFC 3339 timestamp to minutes.
func shortTime(s string) string {
	if len(s) >= 16 {
		return strings.Replace(s[:16], "T", " ", 1)
	}
	return s
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// workerMCPURL is the worker-mode MCP URL for task on the server at base (the --remote URL or
// $PTM_REMOTE_URL); a bare path when there is none.
func workerMCPURL(base, task, agent string) string {
	if strings.TrimSpace(base) == "" {
		base = os.Getenv("PTM_REMOTE_URL")
	}
	base = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(base), "/"), "/mcp")
	return base + "/mcp?worker=" + url.QueryEscape(task) + "&agent=" + url.QueryEscape(agent)
}
