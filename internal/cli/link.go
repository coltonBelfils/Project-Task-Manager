package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newLinkCmd() *cobra.Command {
	var rf remoteFlags
	cmd := &cobra.Command{
		Use:   "link",
		Short: "Review and approve ptm-link device-code enrollment requests",
		Long: `Manages pending ptm-link device-code enrollment requests from new computers.

` + accountsLong,
		Example: `  ptm link pending
  ptm link approve ABCD-EFGH --name macbook-air
  ptm link deny ABCD-EFGH`,
	}
	rf.register(cmd)

	pending := &cobra.Command{
		Use:   "pending",
		Short: "List pending ptm-link enrollment requests",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := a.listPendingEnrollments(cmd.Context(), &rf)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(list)
			}
			if len(list) == 0 {
				fmt.Fprintln(a.Out, "No pending enrollments.")
				return nil
			}
			tw := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tCODE\tMACHINE\tPLATFORM\tADDRESS\tEXPIRES")
			for _, e := range list {
				plat := strings.Trim(e.OS+"/"+e.Arch, "/")
				if plat == "" {
					plat = "-"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.UserCode, e.Machine, plat, dash(e.ClientAddr), shortTime(e.ExpiresAt))
			}
			return tw.Flush()
		},
	}

	var name, user string
	approve := &cobra.Command{
		Use:   "approve CODE-OR-ID",
		Short: "Approve a pending ptm-link enrollment request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.approveEnrollment(cmd.Context(), &rf, args[0], name, user)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(e)
			}
			fmt.Fprintf(a.Out, "Approved %s for %s (token label %q). The machine will claim its token on the next poll.\n", e.UserCode, e.Machine, e.TokenName)
			return nil
		},
	}
	approve.Flags().StringVar(&name, "name", "", "Label for the minted API token (default: machine name)")
	approve.Flags().StringVarP(&user, "user", "u", "", "User handle to issue the token for (default: acting user)")

	deny := &cobra.Command{
		Use:   "deny CODE-OR-ID",
		Short: "Deny a pending ptm-link enrollment request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.denyEnrollment(cmd.Context(), &rf, args[0])
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(e)
			}
			fmt.Fprintf(a.Out, "Denied %s (%s).\n", e.UserCode, e.Machine)
			return nil
		},
	}

	cmd.AddCommand(pending, approve, deny)
	return cmd
}

func (a *App) linkRemote(f *remoteFlags) (baseURL, token string, local bool, err error) {
	c := config.LoadRemoteClientConfig(f.url, f.tokenFile)
	if c.URL == "" {
		if f.tokenFile != "" {
			return "", "", false, model.NewAppError(model.ErrCodeValidation, "--token-file requires --remote (or $PTM_REMOTE_URL)", "")
		}
		if _, err := a.ensureStore(); err != nil {
			return "", "", false, err
		}
		return "", "", true, nil
	}
	token, err = remoteToken(c)
	if err != nil {
		return "", "", false, err
	}
	return strings.TrimRight(c.URL, "/"), token, false, nil
}

func (a *App) listPendingEnrollments(ctx context.Context, rf *remoteFlags) ([]model.LinkEnrollment, error) {
	base, token, local, err := a.linkRemote(rf)
	if err != nil {
		return nil, err
	}
	if local {
		acc := store.NewAccounts(a.conn)
		actor, err := acc.UserByID(ctx, store.LocalUserID)
		if err != nil {
			return nil, err
		}
		return acc.ListPendingEnrollments(ctx, actor)
	}
	var out []model.LinkEnrollment
	err = callRemoteJSON(ctx, http.MethodGet, base+"/v1/link/enrollments", token, nil, &out)
	return out, err
}

func (a *App) approveEnrollment(ctx context.Context, rf *remoteFlags, ref, name, user string) (model.LinkEnrollment, error) {
	base, token, local, err := a.linkRemote(rf)
	if err != nil {
		return model.LinkEnrollment{}, err
	}
	if local {
		acc := store.NewAccounts(a.conn)
		actor, err := acc.UserByID(ctx, store.LocalUserID)
		if err != nil {
			return model.LinkEnrollment{}, err
		}
		return acc.ApproveEnrollment(ctx, actor, ref, name, user)
	}
	var out model.LinkEnrollment
	body := map[string]string{"token_name": name, "user": user}
	err = callRemoteJSON(ctx, http.MethodPost, base+"/v1/link/enrollments/"+url.PathEscape(ref)+"/approve", token, body, &out)
	return out, err
}

func (a *App) denyEnrollment(ctx context.Context, rf *remoteFlags, ref string) (model.LinkEnrollment, error) {
	base, token, local, err := a.linkRemote(rf)
	if err != nil {
		return model.LinkEnrollment{}, err
	}
	if local {
		acc := store.NewAccounts(a.conn)
		actor, err := acc.UserByID(ctx, store.LocalUserID)
		if err != nil {
			return model.LinkEnrollment{}, err
		}
		return acc.DenyEnrollment(ctx, actor, ref)
	}
	var out model.LinkEnrollment
	err = callRemoteJSON(ctx, http.MethodPost, base+"/v1/link/enrollments/"+url.PathEscape(ref)+"/deny", token, nil, &out)
	return out, err
}

func callRemoteJSON(ctx context.Context, method, fullURL, token string, body any, dst any) error {
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *model.AppError `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("HTTP %d: invalid JSON response", resp.StatusCode)
	}
	if !env.OK {
		if env.Error != nil {
			return env.Error
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if dst != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, dst)
	}
	return nil
}
