// Command ptm-link carries ptm team messages to the AI agents on this machine. It is only a
// client of the ptm server: it has no database and no MCP server.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"ptm/internal/config"
	"ptm/internal/harness"
	"ptm/internal/link"
	"ptm/internal/link/agy"
	linkgit "ptm/internal/link/git"
	"ptm/internal/link/runner"
	"ptm/internal/link/t3"
	"ptm/internal/model"
)

const usage = `ptm-link carries ptm team messages to the AI agents on this machine.

  ptm-link setup --server URL             set everything up: token, MCP configs, service, agent hooks
  ptm-link doctor [--fix] [--probe] [--json]  check (and repair with --fix) harness MCP configs,
                                          T3 Antigravity profile links, and live MCP auth
  ptm-link install                        run it in the background from now on (systemd or launchd)
  ptm-link uninstall                      stop it and remove its agent hooks
  ptm-link status [--json]                is it connected, which agents does it know, and is
                                          ptm's MCP set up in each agent harness here
  ptm-link run                            run it in this terminal
  ptm-link hook claude|codex|antigravity [-p KEY]   called by the agents' hooks
  ptm-link verify TASK [--dir D] [--base REF]      run the task's verify_cmds here and check the
                                          changed files against its file_refs (no LLM tokens);
                                          exit status 1 if a check fails. --help lists more flags
  ptm-link providers [--models] [--json]  check each free/near-free model provider's key with
                                          GET /models (no chat quota): status and chat models;
                                          keys come from the environment or providers.env and
                                          are never printed

The server address comes from --server, $PTM_LINK_SERVER, ~/.config/ptm/prime-remote or
$PTM_REMOTE_URL.
The API token comes from $PTM_REMOTE_TOKEN or ~/.config/ptm/token. It must belong to the ptm
user who owns the projects.

It updates itself when the server has a newer build. To stop that on this computer, create
~/.config/ptm/link-no-update or set $PTM_LINK_NO_UPDATE=1.

It runs work the server dispatches to this computer (scripts, agent threads in T3 Code). To
refuse that while keeping messages and hooks, create ~/.config/ptm/link-no-dispatch or set
$PTM_LINK_NO_DISPATCH=1.

A git commit or merge is stopped after 4 minutes, most likely because of a git hook that takes
long. To change that, write a duration such as 90s to ~/.config/ptm/link-git-hook-timeout or
$PTM_LINK_GIT_HOOK_TIMEOUT. ptm itself waits 5 minutes for the whole operation.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ptm-link:", err)
		os.Exit(1)
	}
}

func socketPath() string {
	return config.LoadLinkConfig().Socket
}

func find(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"} {
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p
		}
	}
	return ""
}

// scanHarnesses checks each agent harness's ptm MCP entry against the configured server, with
// the current directory as the project for Claude Code's project scopes. serverOverride is used
// only when prime-remote / $PTM_LINK_SERVER / $PTM_REMOTE_URL are unset (e.g. from the daemon).
func scanHarnesses(serverOverride string) []harness.Status {
	home, _ := os.UserHomeDir()
	dir, _ := os.Getwd()
	server := config.LoadLinkConfig().Server
	if server == "" {
		server = serverOverride
	}
	return harness.Scan(harness.ScanOptions{Home: home, Dir: dir,
		Server: server,
		LookPath: func(name string) (string, error) {
			if p := find(name); p != "" {
				return p, nil
			}
			return "", exec.ErrNotFound
		}})
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "hook":
		// A hook must never fail the agent's step, so problems here are silent.
		if len(args) < 2 {
			return errors.New("usage: ptm-link hook claude|codex|antigravity -p KEY")
		}
		project := fs.String("p", "", "ptm project key")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		link.RunHook(args[1], *project, socketPath(), os.Stdin, os.Stdout)
		return nil
	case "providers":
		asJSON := fs.Bool("json", false, "print the probes as JSON")
		withModels := fs.Bool("models", false, "list each provider's chat models")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		probes, err := link.ProbeProviders(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, "ptm-link: providers.env:", err)
		}
		if *asJSON {
			b, _ := json.MarshalIndent(probes, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Print(link.FormatProviderProbes(probes, *withModels))
		}
		return nil
	case "status":
		asJSON := fs.Bool("json", false, "print one JSON object: the link's status and the harness scan")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		r, err := link.Ask(socketPath(), link.Request{Event: "status"}, 2*time.Second)
		serverOverride := ""
		if st, ok := r.Status.(map[string]any); ok {
			if s, ok := st["server"].(string); ok {
				serverOverride = s
			}
		}
		harnesses := scanHarnesses(serverOverride)
		if *asJSON {
			b, _ := json.MarshalIndent(map[string]any{"link": r.Status, "harnesses": harnesses}, "", "  ")
			fmt.Println(string(b))
		} else {
			if r.Status != nil {
				b, _ := json.MarshalIndent(r.Status, "", "  ")
				fmt.Println(string(b))
			}
			fmt.Print("ptm MCP in agent harnesses:\n" + harness.Format(harnesses))
		}
		if r.Status == nil {
			return fmt.Errorf("not running (%v); start it with: ptm-link install", err)
		}
		return nil
	case "doctor":
		fix := fs.Bool("fix", false, "configure or repair missing/stale harness MCP entries and hooks")
		probe := fs.Bool("probe", true, "run a live MCP initialize handshake against configured harnesses")
		harnessRaw := fs.String("harness", "", "comma-separated harnesses to check/fix (claude,antigravity,codex,cursor)")
		asJSON := fs.Bool("json", false, "print the doctor report as JSON")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		only, err := parseHarnessList(*harnessRaw)
		if err != nil {
			return err
		}
		return runDoctor(*fix, *probe, only, *asJSON)
	case "setup":
		server := fs.String("server", config.LoadLinkConfig().Server, "ptm server URL")
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		machine := fs.String("machine", host, "name of this machine")
		noMCP := fs.Bool("no-mcp", false, "skip configuring ptm HTTP MCP entries in agent harnesses")
		forceEnroll := fs.Bool("enroll", false, "request a fresh device-code enrollment token even if one is already saved")
		harnessRaw := fs.String("harness", "", "comma-separated harnesses to configure (claude,antigravity,codex,cursor)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		only, err := parseHarnessList(*harnessRaw)
		if err != nil {
			return err
		}
		return setup(strings.TrimRight(*server, "/"), *machine, *noMCP, *forceEnroll, only)
	case "run", "install":
		server := fs.String("server", config.LoadLinkConfig().Server, "ptm server URL")
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		machine := fs.String("machine", host, "name of this machine")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *server == "" {
			return errors.New("no server: pass --server URL or write it to ~/.config/ptm/prime-remote")
		}
		cfg := config.LoadLinkConfig()
		token := cfg.Token
		if token == "" {
			return errors.New("no API token: save it in ~/.config/ptm/token")
		}
		if args[0] == "install" {
			if config.SavedToken() == "" {
				return errors.New("save the API token in ~/.config/ptm/token: the background service does not see $PTM_REMOTE_TOKEN")
			}
			return install(*server, *machine)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		d := &link.Daemon{Client: link.Client{Server: *server, Token: token}, Machine: *machine, Logf: log.Printf,
			T3: t3.Connector{Bin: find("t3")}, Agy: agy.Connector{Bin: find("agy"), Logf: log.Printf},
			RunStateDir: runner.DefaultRunStateDir(), Git: linkgit.New(), LookPath: lookPathFunc}
		d.Git.HookTimeout = cfg.GitHookTimeout
		if cfg.Warning != "" {
			log.Print(cfg.Warning)
		}
		if dir := config.Dir(); dir != "" {
			d.UsageState = filepath.Join(dir, "link-usage.json")
		}
		if bin := find("t3"); bin != "" {
			d.Runners = map[string]runner.Runner{runner.AdapterT3: &t3.Runner{Bin: bin, BaseDir: cfg.T3Home, LookPath: func(name string) (string, error) {
				if p := find(name); p != "" {
					return p, nil
				}
				return "", exec.ErrNotFound
			}}}
		}
		if cfg.NoDispatch != "" {
			d.NoDispatch = true
			log.Printf("not taking dispatched work: %s", cfg.NoDispatch)
		}
		updated := false
		if exe, why := updatable(cfg.NoUpdate); why != "" {
			log.Printf("not updating itself: %s", why)
		} else {
			d.Update = &link.Updater{Exe: exe, Logf: log.Printf, Refresh: refreshHooks, Drain: d.Drain,
				Done: func() { updated = true; stop() }}
			log.Printf("build %.12s; updates itself from the server", d.Update.Build())
		}
		if err := d.Run(ctx, socketPath()); err != nil || !updated {
			return err
		}
		// Start the new program in this process, so a service manager sees no exit.
		return syscall.Exec(d.Update.Exe, append([]string{d.Update.Exe}, args...), os.Environ())
	case "hooks":
		// The new program sets up its hooks after an update.
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		_, err = link.InstallHooks(home, exe)
		return err
	case "verify":
		err := runVerify(args[1:], os.Stdout, os.Stderr)
		if errors.Is(err, errVerifyFailed) {
			os.Exit(1) // the result is already printed
		}
		return err
	case "uninstall":
		return uninstall()
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q; see ptm-link help", args[0])
}

const unit = `[Unit]
Description=ptm-link: team messages for AI agents
After=network-online.target

[Service]
ExecStart="%s" run --server "%s" --machine "%s"
Environment="PATH=%s"
Restart=always
RestartSec=5
# Conversations it resumed keep running when it restarts.
KillMode=process

[Install]
WantedBy=default.target
`

const plist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>ptm-link</string>
  <key>ProgramArguments</key><array>
    <string>%s</string><string>run</string><string>--server</string><string>%s</string><string>--machine</string><string>%s</string>
  </array>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>AbandonProcessGroup</key><true/>
  <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`

// service returns the service file's path and the commands that start and stop it.
func service() (path string, start, stop [][]string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, nil, err
	}
	switch runtime.GOOS {
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", "ptm-link.service"),
			[][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "ptm-link"}, {"systemctl", "--user", "restart", "ptm-link"}},
			[][]string{{"systemctl", "--user", "disable", "--now", "ptm-link"}}, nil
	case "darwin":
		path = filepath.Join(home, "Library", "LaunchAgents", "ptm-link.plist")
		return path, [][]string{{"launchctl", "load", "-w", path}}, [][]string{{"launchctl", "unload", "-w", path}}, nil
	}
	return "", nil, nil, fmt.Errorf("install supports Linux and macOS; start ptm-link run yourself on %s", runtime.GOOS)
}

func runAll(cmds [][]string) error {
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(c, " "), err, out)
		}
	}
	return nil
}

func isEphemeralPathDir(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return true
	}
	clean := filepath.Clean(dir)
	lower := strings.ToLower(clean)
	if strings.Contains(lower, "rm-guard") {
		return true
	}
	tmpPrefixes := []string{"/tmp", "/private/tmp", "/var/tmp", "/var/folders"}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		tmpPrefixes = append(tmpPrefixes, filepath.Clean(tmp))
	}
	for _, p := range tmpPrefixes {
		if clean == p || strings.HasPrefix(clean, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// sanitizeServicePath removes ephemeral temp/agent-wrapper directories, deduplicates entries
// while preserving order, and ensures standard tool bin directories are present so launchd and
// systemd services can always find ptm-link, t3, agy, claude, and standard tools.
func sanitizeServicePath(rawPath, home, exeDir string) string {
	return sanitizeServicePathFor(runtime.GOOS, rawPath, home, exeDir)
}

func sanitizeServicePathFor(goos, rawPath, home, exeDir string) string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if isEphemeralPathDir(dir) {
			return
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}
	for _, entry := range strings.Split(rawPath, string(os.PathListSeparator)) {
		add(entry)
	}
	add(exeDir)
	if home != "" {
		add(filepath.Join(home, ".local", "bin"))
	}
	if goos == "darwin" {
		add("/opt/homebrew/bin")
	} else if fi, err := os.Stat("/opt/homebrew/bin"); err == nil && fi.IsDir() {
		add("/opt/homebrew/bin")
	}
	for _, d := range []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(d)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func install(server, machine string) error {
	path, start, stop, err := service()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	svcPath := sanitizeServicePath(os.Getenv("PATH"), home, filepath.Dir(exe))
	for _, v := range []string{exe, server, machine, svcPath} {
		if strings.ContainsAny(v, "\"\n%<>&") {
			return fmt.Errorf("cannot write %q into a service file", v)
		}
	}
	body := fmt.Sprintf(unit, exe, server, machine, svcPath)
	if runtime.GOOS == "darwin" {
		logs := filepath.Join(filepath.Dir(socketPath()), "ptm-link.log")
		if err := os.MkdirAll(filepath.Dir(logs), 0o700); err != nil {
			return err
		}
		body = fmt.Sprintf(plist, exe, server, machine, svcPath, logs)
		if _, err := os.Stat(path); err == nil {
			_ = runAll(stop)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return err
	}
	if err := runAll(start); err != nil {
		return err
	}
	fmt.Println("ptm-link is running. Service file:", path)
	return nil
}

func uninstall() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := link.RemoveHooks(home); err != nil {
		return err
	}
	path, _, stop, err := service()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		if err := runAll(stop); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	fmt.Println("ptm-link is stopped and its agent hooks are removed. The program itself is", must(os.Executable()))
	return nil
}

func must(s string, _ error) string { return s }

// parseHarnessList parses and validates a comma-separated list of harness IDs.
func parseHarnessList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	valid := map[string]bool{"claude": true, "antigravity": true, "codex": true, "cursor": true}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		id := strings.ToLower(strings.TrimSpace(part))
		if id == "" {
			continue
		}
		if !valid[id] {
			return nil, fmt.Errorf("unknown harness %q (valid: claude, antigravity, codex, cursor)", part)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func lookPathFunc(name string) (string, error) {
	if p := find(name); p != "" {
		return p, nil
	}
	return "", exec.ErrNotFound
}

func filterHarnesses(list []harness.Status, only []string) []harness.Status {
	if len(only) == 0 {
		return list
	}
	allow := map[string]bool{}
	for _, id := range only {
		allow[id] = true
	}
	var out []harness.Status
	for _, h := range list {
		if allow[h.Harness] {
			out = append(out, h)
		}
	}
	return out
}

func doctorHasIssues(harnesses []harness.Status, probes []harness.HarnessProbe) bool {
	for _, h := range harnesses {
		if !h.Installed || h.Status == harness.MCPInherited {
			continue
		}
		if h.Status != harness.MCPOK || strings.Contains(h.Detail, "out of sync") {
			return true
		}
	}
	for _, p := range probes {
		if p.Probe.Status != harness.ProbeOK && p.Probe.Status != harness.ProbeSkipped {
			return true
		}
	}
	return false
}

func runDoctor(fix, probe bool, only []string, asJSON bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir, _ := os.Getwd()
	cfg := config.LoadLinkConfig()
	server := cfg.Server
	if server == "" {
		if r, _ := link.Ask(socketPath(), link.Request{Event: "status"}, 2*time.Second); r.Status != nil {
			if st, ok := r.Status.(map[string]any); ok {
				if s, ok := st["server"].(string); ok {
					server = s
				}
			}
		}
	}
	if fix && server == "" {
		return errors.New("no server URL configured: run ptm-link setup --server URL or save it in ~/.config/ptm/prime-remote")
	}

	var repairs []harness.RepairResult
	var fixErr error
	var hookAgents []string
	if fix {
		token := cfg.Token
		if token == "" {
			return errors.New("no API token found: save it in ~/.config/ptm/token or set $PTM_REMOTE_TOKEN")
		}
		if _, err := harness.SaveServer(home, server); err != nil {
			return err
		}
		repairs, fixErr = harness.Repair(harness.RepairOptions{
			Home: home, Server: server, Token: token, Dir: dir, Harnesses: only, LookPath: lookPathFunc,
		})
		if exe, err := os.Executable(); err == nil {
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				exe = real
			}
			hookAgents, _ = link.InstallHooksFor(home, exe, only)
		}
	}

	scanOpts := harness.ScanOptions{Home: home, Dir: dir, Server: server, LookPath: lookPathFunc}
	harnesses := filterHarnesses(harness.Scan(scanOpts), only)
	var probes []harness.HarnessProbe
	if probe {
		for _, p := range harness.ProbeHarnesses(context.Background(), scanOpts, cfg.Token) {
			if len(only) == 0 || slices.Contains(only, p.Harness) {
				probes = append(probes, p)
			}
		}
	}

	if asJSON {
		out := map[string]any{"server": server, "harnesses": harnesses}
		if len(repairs) > 0 {
			out["repairs"] = repairs
		}
		if len(hookAgents) > 0 {
			out["hooks"] = hookAgents
		}
		if probe {
			out["probes"] = probes
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	} else {
		if len(repairs) > 0 {
			fmt.Println("Repairs:")
			for _, r := range repairs {
				line := fmt.Sprintf("  %-12s %-10s (%s -> %s)", r.Name, r.Action, r.BeforeStatus, r.AfterStatus)
				if r.Error != "" {
					line += ": " + r.Error
				} else if r.Detail != "" {
					line += " (" + r.Detail + ")"
				}
				fmt.Println(line)
			}
		}
		if len(hookAgents) > 0 {
			fmt.Println("Hooks refreshed for:", strings.Join(hookAgents, ", "))
		}
		fmt.Print("ptm MCP in agent harnesses:\n" + harness.Format(harnesses))
		if probe && len(probes) > 0 {
			fmt.Println("Live MCP probes:")
			for _, p := range probes {
				line := fmt.Sprintf("  %-12s %-14s %s", p.Name, p.Probe.Status, p.URL)
				if p.Probe.Detail != "" {
					line += " (" + p.Probe.Detail + ")"
				}
				fmt.Println(line)
			}
		}
	}

	if fixErr != nil {
		return fixErr
	}
	if doctorHasIssues(harnesses, probes) {
		if !fix {
			return errors.New("one or more harnesses need attention (run: ptm-link doctor --fix)")
		}
		return errors.New("one or more harnesses still need attention")
	}
	return nil
}

// setup makes ptm-link work on this computer: it finds and checks the API token (or runs
// device-code enrollment), saves the server address, configures harness MCP entries (unless
// noMCP), starts the background service, gives the agents their hooks, and waits until it is
// connected.
func setup(server, machine string, noMCP, forceEnroll bool, only []string) error {
	if server == "" {
		return errors.New("pass --server URL: the address of your ptm server")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tok, handle := "", ""
	if !forceEnroll {
		for _, c := range harness.TokenCandidates(home, server, os.Getenv) {
			h, err := (link.Client{Server: server, Token: c.Token}).Me(ctx)
			var app *model.AppError
			if err != nil && !errors.As(err, &app) {
				return fmt.Errorf("cannot reach the ptm server at %s: %w", server, err)
			}
			if err == nil {
				tok, handle = c.Token, h
				fmt.Printf("Using the API token from %s (ptm user %s).\n", c.From, h)
				break
			}
		}
	}
	if tok == "" {
		t, h, err := link.Enroll(ctx, server, machine, 0, func(s model.StartEnrollmentResult) {
			fmt.Printf("\nEnroll %q (%s/%s)\n", s.Machine, runtime.GOOS, runtime.GOARCH)
			fmt.Printf("Verification code: %s\n", s.UserCode)
			if s.ApproveURL != "" {
				fmt.Printf("Approve at: %s\n", s.ApproveURL)
			} else {
				fmt.Printf("Approve in the ptm Web UI (Needs You or Dispatch -> Machines), or on the server run: ptm link approve %s\n", s.UserCode)
			}
			fmt.Println("Waiting for approval...")
		})
		switch {
		case err == nil:
			tok, handle = t, h
			fmt.Printf("Approved! Signed in as ptm user %s.\n", h)
		case errors.Is(err, link.ErrEnrollUnsupported):
			for tok == "" {
				t, aerr := askToken()
				if aerr != nil {
					return fmt.Errorf("no API token found on this computer, server does not support device enrollment, and none could be asked for (%v). Save yours in ~/.config/ptm/token and run this again", aerr)
				}
				h, verr := (link.Client{Server: server, Token: t}).Me(ctx)
				if verr != nil {
					fmt.Println("The server did not accept that token:", verr)
					continue
				}
				tok, handle = t, h
				fmt.Printf("Signed in as ptm user %s.\n", h)
			}
		default:
			return err
		}
	}
	path, err := harness.SaveToken(home, tok)
	if err != nil {
		return err
	}
	fmt.Println("Saved the token in", path)
	spath, err := harness.SaveServer(home, server)
	if err != nil {
		return err
	}
	fmt.Println("Saved the server address in", spath)

	dir, _ := os.Getwd()
	if !noMCP {
		repairs, rerr := harness.Repair(harness.RepairOptions{
			Home: home, Server: server, Token: tok, Dir: dir, Harnesses: only, LookPath: lookPathFunc,
		})
		for _, r := range repairs {
			line := fmt.Sprintf("MCP %-12s %s", r.Name, r.Action)
			if r.Config != "" {
				line += " (" + r.Config + ")"
			}
			if r.Detail != "" {
				line += " — " + r.Detail
			}
			if r.Error != "" {
				line += " — error: " + r.Error
			}
			fmt.Println(line)
		}
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "ptm-link: warning: some MCP configs could not be updated: %v\n", rerr)
		}
	} else {
		var missing []string
		for _, h := range harness.Scan(harness.ScanOptions{Home: home, Server: server, Dir: dir, LookPath: lookPathFunc}) {
			if h.Installed && h.Status != harness.MCPInherited && h.Status != harness.MCPOK {
				missing = append(missing, h.Name)
			}
		}
		if len(missing) > 0 {
			fmt.Printf("Skipped MCP config (--no-mcp). Still unconfigured: %s (run `ptm-link doctor --fix` to configure).\n", strings.Join(missing, ", "))
		}
	}

	if err := install(server, machine); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	agents, err := link.InstallHooksFor(home, exe, only)
	if err != nil {
		return err
	}
	if len(agents) == 0 {
		fmt.Println("No Claude Code, Antigravity or Codex settings found. Run this again after installing one.")
	} else {
		fmt.Println("Hooks added for:", strings.Join(agents, ", "))
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		r, _ := link.Ask(socketPath(), link.Request{Event: "status"}, 2*time.Second)
		if st, ok := r.Status.(map[string]any); ok && st["connected"] == true {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("ptm-link started but has not connected to the server yet; check ptm-link status in a minute")
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Printf("\nptm-link is connected to %s as machine %q for ptm user %s.\n", server, machine, handle)
	fmt.Println("Restart open agent sessions so that they load the hooks.")
	return nil
}

// askToken reads a token from the terminal without echoing it.
func askToken() (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer tty.Close()
	fmt.Fprint(tty, "Paste your ptm API token (it starts with ptm_; it is in your agent's MCP settings): ")
	stty := func(arg string) {
		c := exec.Command("stty", arg)
		c.Stdin = tty
		_ = c.Run()
	}
	stty("-echo")
	defer stty("echo")
	line, err := bufio.NewReader(tty).ReadString('\n')
	fmt.Fprintln(tty)
	if t := strings.TrimSpace(line); t != "" {
		return t, nil
	}
	if err == nil {
		err = errors.New("no token entered")
	}
	return "", err
}

// updatable returns the program to replace when the server offers a new build, or why
// ptm-link must not update itself; optedOut is the user's own reason, if any.
func updatable(optedOut string) (exe, why string) {
	if optedOut != "" {
		return "", optedOut
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err.Error()
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.HasPrefix(exe, filepath.Clean(os.TempDir())+string(filepath.Separator)) {
		return "", "it runs from a temporary directory (go run)"
	}
	return exe, ""
}

// refreshHooks lets the new program set up its own hooks, which may differ from the old one's.
func refreshHooks(ctx context.Context, exe string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "hooks").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
