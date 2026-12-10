package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ptm/internal/link"
	"ptm/internal/link/git"
	"ptm/internal/link/verify"
)

// listFlag collects a repeated flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ", ") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

var errVerifyFailed = errors.New("verification failed")

// runVerify is `ptm-link verify`: it runs a task's verify_cmds in this checkout and checks the
// changed files against its file_refs, spending no LLM tokens, then records the run in the
// task's telemetry. It returns errVerifyFailed (exit status 1) when a check fails.
func runVerify(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the task's checkout")
	base := fs.String("base", "", "commit to diff against (default: where the branch left its parent branch)")
	timeout := fs.Duration("timeout", verify.DefaultTimeout, "time limit for the whole run")
	cmdTimeout := fs.Duration("cmd-timeout", verify.DefaultCmdTimeout, "time limit for each command")
	keepGoing := fs.Bool("keep-going", false, "run the remaining commands after one fails")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	noReport := fs.Bool("no-report", false, "do not record the run in the task's telemetry")
	server := fs.String("server", setting("PTM_LINK_SERVER", "prime-remote"), "ptm server URL")
	var cmds, refs listFlag
	fs.Var(&cmds, "cmd", "verify command to run instead of the task's verify_cmds (repeatable)")
	fs.Var(&refs, "ref", "file_refs entry to check against instead of the task's (repeatable)")
	policy := fs.String("policy", "", "file_scope_policy instead of the task's: off, warn or strict")

	// Accept the task key before or after the flags.
	var task string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		task, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if rest := fs.Args(); len(rest) > 0 {
		if task != "" || len(rest) > 1 {
			return fmt.Errorf("unexpected arguments %q; usage: ptm-link verify [TASK] [flags]", rest)
		}
		task = rest[0]
	}
	task = strings.ToUpper(strings.TrimSpace(task))
	if task == "" && len(cmds) == 0 && len(refs) == 0 {
		return errors.New("usage: ptm-link verify TASK [flags], or ptm-link verify --cmd CMD [--ref PATH --policy strict]")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	spec := verify.Spec{TaskKey: task, Dir: *dir, Base: *base, Timeout: *timeout, CmdTimeout: *cmdTimeout, KeepGoing: *keepGoing}
	var client *link.Client
	if task != "" {
		token := setting("PTM_REMOTE_TOKEN", "token")
		if *server == "" || token == "" {
			return errors.New("verifying a task needs the server and token (see ptm-link help); or pass --cmd and --ref to check without one")
		}
		client = &link.Client{Server: *server, Token: token}
		ts, err := client.VerifySpec(ctx, task)
		if err != nil {
			return fmt.Errorf("read %s: %w", task, err)
		}
		spec.TaskKey, spec.Commands, spec.FileRefs, spec.Policy = ts.Key, ts.VerifyCmds, ts.FileRefs, string(ts.FileScopePolicy)
	}
	if len(cmds) > 0 {
		spec.Commands = cmds
	}
	if len(refs) > 0 {
		spec.FileRefs = refs
	}
	if *policy != "" {
		switch p := strings.ToLower(*policy); p {
		case verify.PolicyOff, verify.PolicyWarn, verify.PolicyStrict:
			spec.Policy = p
		default:
			return fmt.Errorf("--policy must be off, warn or strict, not %q", *policy)
		}
	}

	res := verify.Run(ctx, spec, verify.ShellExec, git.New())

	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Fprintln(stdout, string(b))
	} else {
		fmt.Fprint(stdout, res.Text())
	}
	if client != nil && !*noReport && res.Ran() {
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := client.ReportVerify(rctx, spec.TaskKey, res.Passed); err != nil {
			fmt.Fprintf(stderr, "ptm-link: could not record the run in %s's telemetry: %v\n", spec.TaskKey, err)
		}
	}
	if res.Ran() && !res.Passed {
		return errVerifyFailed
	}
	return nil
}
