// Command ptm-link carries ptm team messages to the AI agents on this machine. It is only a
// client of the ptm server: it has no database and no MCP server.
package main

import (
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
	"ptm/internal/link/t3"
)

const usage = `ptm-link carries ptm team messages to the AI agents on this machine.

  ptm-link install                        run it in the background from now on (systemd or launchd)
  ptm-link uninstall                      stop that
  ptm-link status                         is it connected, and which agents does it know
  ptm-link run                            run it in this terminal
  ptm-link hook claude|codex|antigravity -p KEY   called by the agents' hooks

The server address comes from --server, $PTM_LINK_SERVER or ~/.config/ptm/prime-remote.
The API token comes from $PTM_REMOTE_TOKEN or ~/.config/ptm/token. It must belong to the ptm
user who owns the projects.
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
	case "status":
		r, err := link.Ask(socketPath(), link.Request{Event: "status"}, 2*time.Second)
		if r.Status == nil {
			return fmt.Errorf("not running (%v); start it with: ptm-link install", err)
		}
		b, _ := json.MarshalIndent(r.Status, "", "  ")
		fmt.Println(string(b))
		return nil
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
			T3: t3.Connector{Bin: find("t3")}, Agy: agy.Connector{Bin: find("agy"), Logf: log.Printf}}
		return d.Run(ctx, socketPath())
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
	path, _, stop, err := service()
	if err != nil {
		return err
	}
	if err := runAll(stop); err != nil {
		return err
	}
	return os.Remove(path)
}
