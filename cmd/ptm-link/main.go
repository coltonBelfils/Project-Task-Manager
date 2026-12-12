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
	"strings"
	"syscall"
	"time"

	"ptm/internal/link"
	"ptm/internal/link/agy"
	"ptm/internal/link/runner"
	"ptm/internal/link/t3"
	"ptm/internal/model"
)

const usage = `ptm-link carries ptm team messages to the AI agents on this machine.

  ptm-link setup --server URL             set everything up: token, background service, agent hooks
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

The server address comes from --server, $PTM_LINK_SERVER or ~/.config/ptm/prime-remote.
The API token comes from $PTM_REMOTE_TOKEN or ~/.config/ptm/token. It must belong to the ptm
user who owns the projects.

It updates itself when the server has a newer build. To stop that on this computer, create
~/.config/ptm/link-no-update or set $PTM_LINK_NO_UPDATE.

It runs work the server dispatches to this computer (scripts, agent threads in T3 Code). To
refuse that while keeping messages and hooks, create ~/.config/ptm/link-no-dispatch or set
$PTM_LINK_NO_DISPATCH.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ptm-link:", err)
		os.Exit(1)
	}
}

func socketPath() string {
	if s := os.Getenv("PTM_LINK_SOCKET"); s != "" {
		return s
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "ptm-link", "link.sock")
}

// setting returns $env, or the content of a file in ~/.config/ptm.
func setting(env, file string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	b, _ := os.ReadFile(filepath.Join(home, ".config", "ptm", file))
	return strings.TrimSpace(string(b))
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
// the current directory as the project for Claude Code's project scopes.
func scanHarnesses() []link.HarnessStatus {
	home, _ := os.UserHomeDir()
	dir, _ := os.Getwd()
	return link.ScanHarnesses(link.HarnessScan{Home: home, Dir: dir,
		Server: strings.TrimRight(setting("PTM_LINK_SERVER", "prime-remote"), "/"),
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
		harnesses := scanHarnesses()
		r, err := link.Ask(socketPath(), link.Request{Event: "status"}, 2*time.Second)
		if *asJSON {
			b, _ := json.MarshalIndent(map[string]any{"link": r.Status, "harnesses": harnesses}, "", "  ")
			fmt.Println(string(b))
		} else {
			if r.Status != nil {
				b, _ := json.MarshalIndent(r.Status, "", "  ")
				fmt.Println(string(b))
			}
			fmt.Print("ptm MCP in agent harnesses:\n" + link.FormatHarnesses(harnesses))
		}
		if r.Status == nil {
			return fmt.Errorf("not running (%v); start it with: ptm-link install", err)
		}
		return nil
	case "setup":
		server := fs.String("server", setting("PTM_LINK_SERVER", "prime-remote"), "ptm server URL")
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		machine := fs.String("machine", host, "name of this machine")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return setup(strings.TrimRight(*server, "/"), *machine)
	case "run", "install":
		server := fs.String("server", setting("PTM_LINK_SERVER", "prime-remote"), "ptm server URL")
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		machine := fs.String("machine", host, "name of this machine")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *server == "" {
			return errors.New("no server: pass --server URL or write it to ~/.config/ptm/prime-remote")
		}
		token := setting("PTM_REMOTE_TOKEN", "token")
		if token == "" {
			return errors.New("no API token: save it in ~/.config/ptm/token")
		}
		if args[0] == "install" {
			if _ = os.Unsetenv("PTM_REMOTE_TOKEN"); setting("PTM_REMOTE_TOKEN", "token") == "" {
				return errors.New("save the API token in ~/.config/ptm/token: the background service does not see $PTM_REMOTE_TOKEN")
			}
			return install(*server, *machine)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		d := &link.Daemon{Client: link.Client{Server: *server, Token: token}, Machine: *machine, Logf: log.Printf,
			T3: t3.Connector{Bin: find("t3")}, Agy: agy.Connector{Bin: find("agy"), Logf: log.Printf},
			RunStateDir: runner.DefaultRunStateDir()}
		if home, err := os.UserHomeDir(); err == nil {
			d.UsageState = filepath.Join(home, ".config", "ptm", "link-usage.json")
		}
		if bin := find("t3"); bin != "" {
			d.Runners = map[string]runner.Runner{runner.AdapterT3: &t3.Runner{Bin: bin, BaseDir: os.Getenv("T3CODE_HOME"), LookPath: func(name string) (string, error) {
				if p := find(name); p != "" {
					return p, nil
				}
				return "", exec.ErrNotFound
			}}}
		}
		if off, why := link.NoDispatch(); off {
			d.NoDispatch = true
			log.Printf("not taking dispatched work: %s", why)
		}
		updated := false
		if exe, why := updatable(); why != "" {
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

func install(server, machine string) error {
	path, start, stop, err := service()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, v := range []string{exe, server, machine, os.Getenv("PATH")} {
		if strings.ContainsAny(v, "\"\n%<>&") {
			return fmt.Errorf("cannot write %q into a service file", v)
		}
	}
	body := fmt.Sprintf(unit, exe, server, machine, os.Getenv("PATH"))
	if runtime.GOOS == "darwin" {
		logs := filepath.Join(filepath.Dir(socketPath()), "ptm-link.log")
		if err := os.MkdirAll(filepath.Dir(logs), 0o700); err != nil {
			return err
		}
		body = fmt.Sprintf(plist, exe, server, machine, os.Getenv("PATH"), logs)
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

// setup makes ptm-link work on this computer: it finds and checks the API token, starts the
// background service, gives the agents their hooks, and waits until it is connected.
func setup(server, machine string) error {
	if server == "" {
		return errors.New("pass --server URL: the address of your ptm server")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	ctx := context.Background()
	tok, handle := "", ""
	for _, c := range link.TokenCandidates(home, server, os.Getenv) {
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
	for tok == "" {
		t, err := askToken()
		if err != nil {
			return fmt.Errorf("no API token found on this computer, and none could be asked for (%v). Save yours in ~/.config/ptm/token and run this again", err)
		}
		h, err := (link.Client{Server: server, Token: t}).Me(ctx)
		if err != nil {
			fmt.Println("The server did not accept that token:", err)
			continue
		}
		tok, handle = t, h
		fmt.Printf("Signed in as ptm user %s.\n", h)
	}
	path, err := link.SaveToken(home, tok)
	if err != nil {
		return err
	}
	fmt.Println("Saved the token in", path)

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
	agents, err := link.InstallHooks(home, exe)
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
// ptm-link must not update itself.
func updatable() (exe, why string) {
	if os.Getenv("PTM_LINK_NO_UPDATE") != "" {
		return "", "$PTM_LINK_NO_UPDATE is set"
	}
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".config", "ptm", "link-no-update")); err == nil {
		return "", "~/.config/ptm/link-no-update exists"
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
