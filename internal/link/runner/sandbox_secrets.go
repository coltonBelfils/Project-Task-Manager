package runner

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Some files a build or git needs can hold credentials: a token in a remote's URL, a registry
// token in Cargo's config. A sandboxed command gets a copy without them (PTM-910): what it
// prints goes back to the model's provider. bubblewrap mounts the copy over the file. Seatbelt
// can only deny a read, so on macOS the command is pointed at the copy instead (shadow).

// maskedFile is a file with credentials, by its resolved path, and what to show instead.
type maskedFile struct {
	path, clean string
}

// shadowName is the folder in the command's temporary HOME that holds the copies. That HOME
// is new for each command, so nothing a command left there is ever trusted.
const shadowName = ".ptm-sandbox"

// cargoParts are what a build needs of CARGO_HOME; credentials and the rest stay hidden.
var cargoParts = []string{"bin", "registry", "git", "config", "config.toml"}

// maskedFiles finds the files with credentials among those a command in dir could see.
func maskedFiles(env []string, dir string) []maskedFile {
	var out []maskedFile
	seen := map[string]bool{}
	mask := func(path string, clean func(string) string) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || seen[real] {
			return
		}
		seen[real] = true
		b, err := os.ReadFile(real)
		if err != nil {
			return // the command runs as the same user: it cannot read it either
		}
		if c := clean(string(b)); c != string(b) {
			out = append(out, maskedFile{real, c})
		}
	}
	nothing := func(string) string { return "" }
	vals := envValues(env)
	if c := vals["CARGO_HOME"]; c != "" {
		mask(filepath.Join(c, "credentials"), nothing)
		mask(filepath.Join(c, "credentials.toml"), nothing)
		mask(filepath.Join(c, "config"), redactCargoConfig)
		mask(filepath.Join(c, "config.toml"), redactCargoConfig)
	}
	if e := vals["GOENV"]; e != "" && e != "off" {
		mask(e, redactURLs)
	}
	for _, f := range gitConfigs(dir) {
		mask(f, redactGitConfig)
	}
	return out
}

const systemGitConfig = "/etc/gitconfig"

// gitConfigs lists the config files git may read for the checkout at dir: the system's, the
// repository's, those of its worktrees and submodules, and the files these include.
func gitConfigs(dir string) []string {
	files := []string{systemGitConfig}
	for _, g := range gitDirs(dir) {
		files = append(files, filepath.Join(g, "config"), filepath.Join(g, "config.worktree"))
		wts, _ := filepath.Glob(filepath.Join(g, "worktrees", "*", "config.worktree"))
		files = append(files, wts...)
		_ = filepath.WalkDir(filepath.Join(g, "modules"), func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return nil
			case d.IsDir() && (d.Name() == "objects" || d.Name() == "refs" || d.Name() == "logs" || d.Name() == "hooks"):
				return fs.SkipDir
			case !d.IsDir() && (d.Name() == "config" || d.Name() == "config.worktree"):
				files = append(files, p)
			}
			return nil
		})
	}
	seen := map[string]bool{}
	for i := 0; i < len(files) && i < 1000; i++ { // grows as includes are found
		if seen[files[i]] {
			continue
		}
		seen[files[i]] = true
		b, err := os.ReadFile(files[i])
		if err != nil {
			continue
		}
		for _, m := range gitInclude.FindAllStringSubmatch(joinGitLines(string(b)), -1) {
			p := gitValue(m[1])
			if p == "" || strings.HasPrefix(p, "~") {
				continue // the home is hidden
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(filepath.Dir(files[i]), p)
			}
			files = append(files, p)
		}
	}
	return files
}

var (
	gitInclude = regexp.MustCompile(`(?im)^\s*(?:\[include[^\n]*?\]\s*)?path[ \t]*=([^\n]*)$`)
	// urlUser is the user part of a web address, which may itself be a token, and urlPass a
	// user part with a password in any other address (ssh://git@host is none).
	urlUser  = regexp.MustCompile(`(?i)((?:https?|ftps?|socks[45][ah]?)://)[^/\s]*@`)
	urlPass  = regexp.MustCompile(`(://)[^/\s:@]*:[^/\s]*@`)
	urlQuery = regexp.MustCompile(`(?i)([?&][\w-]*(?:token|key|secret|passw|auth)[\w-]*=)[^&\s"']+`)
	// gitSecret is a config line whose key names a secret, or a credential helper that is a
	// shell snippet; the section header it may share the line with stays.
	gitSecret = regexp.MustCompile(`(?im)^([ \t]*[#;]*[ \t]*(?:\[[^\n]*?\][ \t]*)?)(?:[\w-]*(?:token|secret|passw|extraheader|api-?key)[\w-]*|[\w-]*pass)[ \t]*=.*$`)
	gitHelper = regexp.MustCompile(`(?im)^([ \t]*[#;]*[ \t]*(?:\[[^\n]*?\][ \t]*)?)helper[ \t]*=[ \t]*"?!.*$`)
	// gitProxy is a config line that names a proxy, whose address needs no scheme.
	gitProxy = regexp.MustCompile(`(?im)^([ \t]*[#;]*[ \t]*(?:\[[^\n]*?\][ \t]*)?[\w-]*proxy[ \t]*=)([^\n]*)$`)
	// tomlSecret is a TOML key that names a secret, with its value.
	tomlSecret = regexp.MustCompile(`(?is)(["']?[\w.-]*(?:token|secret|passw|api[-_]?key|private[-_]?key)[\w-]*["']?\s*=\s*)` + tomlValue)
	tomlProxy  = regexp.MustCompile(`(?i)(proxy["']?\s*=\s*["'])[^"'\s/]*@`)
)

const tomlValue = `(?:"""(?:.*?)"""|'''(?:.*?)'''|"(?:[^"\\\n]|\\.)*"|'[^'\n]*'|\{[^}]*\})`

func redactURLs(s string) string {
	return urlQuery.ReplaceAllString(urlPass.ReplaceAllString(urlUser.ReplaceAllString(s, "$1"), "$1"), "$1")
}

// redactGitConfig removes credentials from a git config file.
func redactGitConfig(s string) string {
	in := joinGitLines(s)
	out := redactURLs(gitHelper.ReplaceAllString(gitSecret.ReplaceAllString(in, "$1"), "$1"))
	out = gitProxy.ReplaceAllStringFunc(out, func(line string) string {
		m := gitProxy.FindStringSubmatch(line)
		v := gitValue(m[2])
		at := strings.LastIndex(v, "@")
		if at < 0 {
			return line
		}
		scheme, _, ok := strings.Cut(v[:at], "://")
		if ok {
			scheme += "://"
		} else {
			scheme = ""
		}
		return m[1] + ` "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(scheme+v[at+1:]) + `"`
	})
	if out == in {
		return s
	}
	return out
}

// joinGitLines joins the lines of a git config file that git would join (a trailing backslash),
// so that a secret or a path split over two of them is found.
func joinGitLines(s string) string {
	var joined strings.Builder
	for _, l := range strings.SplitAfter(s, "\n") {
		text := strings.TrimRight(l, "\r\n")
		slashes := len(text) - len(strings.TrimRight(text, `\`))
		if t := strings.TrimSpace(text); slashes%2 == 1 && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, ";") {
			l = text[:len(text)-1]
		}
		joined.WriteString(l)
	}
	return joined.String()
}

// gitValue reads the text after a config line's equals sign as git does: without quotes, escapes
// and a comment outside quotes.
func gitValue(raw string) string {
	var out strings.Builder
	quoted, keep := false, 0 // keep: the length up to the last character that is not trailing space
	raw = strings.TrimLeft(raw, " \t\r")
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '"':
			quoted = !quoted
			keep = out.Len()
			continue
		case !quoted && (c == '#' || c == ';'):
			return out.String()[:keep]
		case c == '\\' && i+1 < len(raw):
			i++
			c = raw[i]
			if e := strings.IndexByte("ntb", c); e >= 0 {
				c = "\n\t\b"[e]
			}
			out.WriteByte(c)
			keep = out.Len()
			continue
		}
		out.WriteByte(c)
		if quoted || (c != ' ' && c != '\t' && c != '\r') {
			keep = out.Len()
		}
	}
	return out.String()[:keep]
}

// redactCargoConfig removes credentials from a Cargo config file.
func redactCargoConfig(s string) string {
	return redactURLs(tomlProxy.ReplaceAllString(tomlSecret.ReplaceAllString(s, `$1""`), "$1"))
}

// writeClean writes what the command may see of a file into the shadow folder of home.
func writeClean(home, name, text string) (string, error) {
	p := filepath.Join(home, shadowName, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	return p, os.WriteFile(p, []byte(text), 0o600)
}

// maskArgs are the bubblewrap arguments that mount clean copies of files over them, wherever
// mounts show them.
func maskArgs(files []maskedFile, mounts []sandboxMount, home string) ([]string, error) {
	var args []string
	seen := map[string]bool{}
	for i, m := range files {
		src := ""
		for _, mt := range mounts {
			real, err := filepath.EvalSymlinks(mt.path)
			if err != nil || !within(real, m.path) {
				continue
			}
			rel, err := filepath.Rel(real, m.path)
			if err != nil {
				return nil, err
			}
			dest := filepath.Join(mt.path, rel)
			if seen[dest] {
				continue
			}
			seen[dest] = true
			if src == "" {
				if src, err = writeClean(home, strconv.Itoa(i), m.clean); err != nil {
					return nil, err
				}
			}
			args = append(args, "--ro-bind", src, dest)
		}
	}
	return args, nil
}

// shadow makes a folder in home that stands for real: links to its entries (only those in
// parts, if given), and clean copies of the masked files.
func shadow(home, name, real string, parts []string, masked map[string]string) (string, error) {
	out := filepath.Join(home, shadowName, name)
	if err := os.MkdirAll(out, 0o700); err != nil {
		return "", err
	}
	if parts == nil {
		entries, err := os.ReadDir(real)
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			parts = append(parts, e.Name())
		}
	}
	for _, n := range parts {
		p, err := filepath.EvalSymlinks(filepath.Join(real, n))
		if err != nil {
			continue
		}
		clean, ok := masked[p]
		if n == "HEAD" && !ok { // git takes a linked HEAD for a branch name, so copy it
			b, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			clean, ok = string(b), true
		}
		if ok {
			if _, err := writeClean(home, filepath.Join(name, n), clean); err != nil {
				return "", err
			}
		} else if err := os.Symlink(p, filepath.Join(out, n)); err != nil {
			return "", err
		}
	}
	return out, nil
}

// shadowEnv points a command under Seatbelt at clean copies of the masked files, which its
// profile denies: CARGO_HOME, GOENV, and for git a wrapper first on PATH.
func shadowEnv(env []string, dir, home string, files []maskedFile) ([]string, error) {
	masked := map[string]string{}
	for _, m := range files {
		masked[m.path] = m.clean
	}
	hides := func(p string) bool {
		real, err := filepath.EvalSymlinks(p)
		_, ok := masked[real]
		return err == nil && ok
	}
	vals, set := envValues(env), map[string]string{}
	if c := vals["CARGO_HOME"]; c != "" && (hides(filepath.Join(c, "config")) || hides(filepath.Join(c, "config.toml"))) {
		p, err := shadow(home, "cargo", c, cargoParts, masked)
		if err != nil {
			return nil, err
		}
		set["CARGO_HOME"] = p
	}
	if e := vals["GOENV"]; hides(e) {
		real, _ := filepath.EvalSymlinks(e)
		p, err := writeClean(home, "goenv", masked[real])
		if err != nil {
			return nil, err
		}
		set["GOENV"] = p
	}
	if hides(systemGitConfig) {
		set["GIT_CONFIG_NOSYSTEM"] = "1"
	}
	bin, err := shadowGit(vals["PATH"], dir, home, hides, masked)
	if err != nil {
		return nil, err
	}
	if bin != "" {
		set["PATH"] = bin + string(os.PathListSeparator) + vals["PATH"]
	}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := set[k]; !ok {
			out = append(out, kv)
		}
	}
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	return out, nil
}

// gitWrapper runs git on the shadow of the checkout at @TOP@, and leaves it alone for any other
// repository, and for init and clone, which make one.
const gitWrapper = `#!/bin/sh
top=@TOP@
d=$(pwd -P) next=
for a in "$@"; do
	case $next in
	C) d=$(cd "$d" && cd "$a" && pwd -P) || d=/; next=; continue ;;
	skip) next=; continue ;;
	esac
	case $a in
	-C) next=C ;;
	-c | --namespace | --super-prefix | --config-env) next=skip ;;
	--git-dir* | --work-tree* | init | clone) exec @REAL@ "$@" ;;
	-*) ;;
	*) break ;;
	esac
done
while [ "$d" != / ] && [ ! -e "$d/.git" ]; do d=${d%/*}; d=${d:-/}; done
if [ "$d" = "$top" ] && [ -z "$GIT_DIR" ]; then
	export GIT_DIR=@GITDIR@ GIT_WORK_TREE="$top"
fi
exec @REAL@ "$@"
`

// shadowGit makes the git wrapper when the config of the checkout at dir is masked, and
// returns its folder ("" = git may read the real one). A masked submodule stays unreadable.
func shadowGit(path, dir, home string, hides func(string) bool, masked map[string]string) (string, error) {
	dirs := gitDirs(dir) // the common directory, then a linked worktree's own
	if len(dirs) == 0 {
		return "", nil
	}
	common, own := dirs[0], dirs[len(dirs)-1]
	if !hides(filepath.Join(common, "config")) && !hides(filepath.Join(common, "config.worktree")) && !hides(filepath.Join(own, "config.worktree")) {
		return "", nil
	}
	real := ""
	for _, d := range filepath.SplitList(path) {
		if p, err := exec.LookPath(filepath.Join(d, "git")); err == nil && filepath.IsAbs(p) {
			real = p
			break
		}
	}
	if real == "" {
		return "", nil // no git to run
	}
	commonShadow, err := shadow(home, "git-common", common, nil, masked)
	if err != nil {
		return "", err
	}
	ownShadow := commonShadow
	if own != common {
		if ownShadow, err = shadow(home, "git-dir", own, nil, masked); err != nil {
			return "", err
		}
		// Not GIT_COMMON_DIR: git looks refs up through this file whatever that says. The link
		// to the real file goes first, or the write would follow it.
		link := filepath.Join(ownShadow, "commondir")
		if err := os.Remove(link); err != nil {
			return "", err
		}
		if err := os.WriteFile(link, []byte(commonShadow+"\n"), 0o600); err != nil {
			return "", err
		}
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	script := strings.NewReplacer("@TOP@", quote(dir), "@REAL@", quote(real), "@GITDIR@", quote(ownShadow)).Replace(gitWrapper)
	p, err := writeClean(home, "bin/git", script)
	if err != nil {
		return "", err
	}
	return filepath.Dir(p), os.Chmod(p, 0o700)
}
