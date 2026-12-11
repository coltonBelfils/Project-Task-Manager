package runner

import (
	"fmt"
	"path/filepath"
	"strings"
)

// The argv checks below give a model a clear refusal for what its run_command may not do.
// They are not the boundary: a command can always reach these through sh -c or a test it
// wrote. The Sandbox is what actually denies the network and paths outside the worktree.

// networkPrograms are clients whose job is talking to other hosts.
var networkPrograms = map[string]bool{
	"curl": true, "wget": true, "nc": true, "ncat": true, "netcat": true, "socat": true,
	"ssh": true, "scp": true, "sftp": true, "rsync": true, "ftp": true, "tftp": true,
	"telnet": true, "ping": true, "ping6": true, "dig": true, "nslookup": true, "host": true,
	"nmap": true, "aria2c": true, "http": true, "https": true, "xh": true, "lynx": true,
	"w3m": true, "links": true, "gh": true, "hub": true, "glab": true, "aws": true,
	"gcloud": true, "az": true, "kubectl": true, "docker": true, "podman": true,
}

// gitDenied are git subcommands that reach a remote, change configuration (which can name
// programs git runs later) or handle credentials.
var gitDenied = map[string]bool{
	"push": true, "fetch": true, "pull": true, "clone": true, "remote": true, "ls-remote": true,
	"submodule": true, "config": true, "credential": true, "send-email": true, "send-pack": true,
	"fetch-pack": true, "upload-pack": true, "receive-pack": true, "daemon": true, "lfs": true,
	"svn": true, "p4": true, "archive": true, "bundle": true, "hook": true, "worktree": true,
}

// gitDeniedOptions are git's global options that change which repository, configuration or
// helper programs it uses.
var gitDeniedOptions = []string{"-c", "-C", "--config-env", "--git-dir", "--work-tree", "--exec-path", "--namespace", "--super-prefix"}

// confineArgv refuses a run_command argv that names a network client, a git remote or
// configuration operation, or a path outside the worktree (absolute, ~, or through ..).
func (w *worktreeTools) confineArgv(argv []string) error {
	prog := filepath.Base(argv[0])
	if networkPrograms[prog] {
		return fmt.Errorf("%s: network access is off for this run", prog)
	}
	if prog == "git" {
		if err := confineGit(argv[1:]); err != nil {
			return err
		}
	}
	for i, a := range argv {
		cand := a
		if i > 0 && strings.HasPrefix(a, "-") {
			_, v, ok := strings.Cut(a, "=")
			if !ok {
				continue
			}
			cand = v
		}
		if i == 0 && filepath.IsAbs(cand) {
			continue // a program by absolute path, such as /usr/bin/env
		}
		if err := w.confinePath(cand); err != nil {
			return err
		}
	}
	return nil
}

func (w *worktreeTools) confinePath(p string) error {
	switch p {
	case "/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr":
		return nil
	}
	if strings.HasPrefix(p, "~") {
		return fmt.Errorf("%q is outside the worktree", p)
	}
	dotdot := false
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			dotdot = true
			break
		}
	}
	if !filepath.IsAbs(p) && !dotdot {
		return nil
	}
	if _, err := w.resolve(p); err != nil {
		return err
	}
	return nil
}

func confineGit(args []string) error {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			if gitDenied[a] || strings.HasPrefix(a, "credential-") || strings.HasPrefix(a, "http-") {
				return fmt.Errorf("git %s is not allowed: work only in your worktree; ptm commits and merges your changes after you finish", a)
			}
			return nil
		}
		name, _, _ := strings.Cut(a, "=")
		for _, d := range gitDeniedOptions {
			if name == d || (len(d) == 2 && strings.HasPrefix(a, d)) {
				return fmt.Errorf("git %s is not allowed: it changes which repository or configuration git uses", d)
			}
		}
	}
	return nil
}
