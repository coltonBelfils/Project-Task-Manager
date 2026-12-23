package risk

import (
	"path/filepath"
	"strings"
)

// wrapperFlags are the commands that run another command, with their options that take a
// separate argument: short options as letters, long ones by name.
var wrapperFlags = map[string]struct {
	short string
	long  []string
	// args is how many operands come before the wrapped command (timeout's duration).
	args int
}{
	"sudo": {short: "CDghpRrTtUu", long: []string{"--user", "--group", "--host", "--prompt", "--chdir", "--chroot", "--role",
		"--type", "--command-timeout", "--other-user", "--close-from"}},
	"doas":    {short: "Cu"},
	"env":     {short: "uC", long: []string{"--unset", "--chdir"}},
	"nice":    {short: "n", long: []string{"--adjustment"}},
	"ionice":  {short: "cnpPu", long: []string{"--class", "--classdata"}},
	"timeout": {short: "ks", long: []string{"--kill-after", "--signal"}, args: 1},
	"stdbuf":  {short: "ioe", long: []string{"--input", "--output", "--error"}},
	"time":    {short: "fo", long: []string{"--format", "--output"}},
	"xargs": {short: "adEILnPs", long: []string{"--arg-file", "--delimiter", "--max-lines", "--max-args", "--max-procs",
		"--max-chars", "--process-slot-var"}},
	"exec":    {short: "a"},
	"command": {}, "builtin": {}, "nohup": {}, "setsid": {},
}

// unwrap returns the command argv really runs, without its directory, and its arguments. It
// looks through wrappers such as sudo and env, and their options. A wrapper with nothing to
// run is returned as it is.
func unwrap(argv []string) (name string, args []string) {
	for len(argv) > 0 {
		name, args = filepath.Base(argv[0]), argv[1:]
		w, ok := wrapperFlags[name]
		if !ok {
			return name, args
		}
		i, operands := 0, w.args
	scan:
		for ; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--":
				i++
				break scan
			case a == "-": // env -
			case name == "env" && (a == "-S" || a == "--split-string") && i+1 < len(args):
				return "eval", args[i+1:]
			case name == "env" && strings.HasPrefix(a, "--split-string="):
				return "eval", append([]string{strings.TrimPrefix(a, "--split-string=")}, args[i+1:]...)
			case name == "env" && strings.HasPrefix(a, "-S"):
				return "eval", append([]string{a[2:]}, args[i+1:]...)
			case strings.HasPrefix(a, "--"):
				for _, l := range w.long {
					if a == l {
						i++
					}
				}
			case len(a) > 1 && a[0] == '-':
				// In a cluster such as -nu, the first option that takes an argument uses the rest
				// of the word, or the next word when it is the last letter.
				if k := strings.IndexAny(a[1:], w.short); w.short != "" && k == len(a)-2 {
					i++
				}
			case (name == "env" || name == "sudo") && strings.Contains(a, "="):
			case operands > 0:
				operands--
			default:
				break scan
			}
		}
		if i >= len(args) {
			return name, args
		}
		argv = args[i:]
	}
	return "", nil
}

// shellScript returns the script of a shell's -c option, which may be clustered (-ec, -lc).
func shellScript(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || (a[0] != '-' && a[0] != '+') || a == "--" {
			return "", false // a script file: its arguments are not options
		}
		if strings.HasPrefix(a, "--") {
			if a == "--rcfile" || a == "--init-file" {
				i++
			}
			continue
		}
		if a[0] == '-' && strings.Contains(a, "c") {
			// The script is the first operand after the options.
			for i++; i < len(args); i++ {
				if len(args[i]) < 2 || (args[i][0] != '-' && args[i][0] != '+') {
					return args[i], true
				}
			}
			return "", false
		}
		if strings.HasSuffix(a, "o") || strings.HasSuffix(a, "O") {
			i++ // -o pipefail
		}
	}
	return "", false
}

// ClassifyShell classifies a sh -c string by each simple command in it, keeping the riskiest,
// so a destructive step cannot hide behind a harmless one. Quoted text is an argument, not a
// command, except for the command substitutions inside double quotes. A script whose quoting
// does not close is also read as if it had no quotes, which errs toward the riskier reading.
func ClassifyShell(s string) (class, reason string) {
	cmds, ok := parseShell(s)
	if !ok {
		loose, _ := parseShell(strings.NewReplacer(`"`, " ", "'", " ", `\`, " ").Replace(s))
		cmds = append(cmds, loose...)
	}
	best, bestReason := "", ""
	for _, argv := range cmds {
		c, why := ClassifyCommand(argv)
		if c != "" && (best == "" || rank(defaultLevels[c]) > rank(defaultLevels[best])) {
			best, bestReason = c, why
		}
	}
	return best, bestReason
}

// shellKeywords may stand before a command.
var shellKeywords = map[string]bool{"!": true, "if": true, "then": true, "else": true, "elif": true, "do": true,
	"while": true, "until": true, "fi": true, "done": true, "{": true, "}": true, "esac": true, "coproc": true}

// shellParser splits a script into its simple commands, following the shell's quoting rules.
type shellParser struct {
	s    string
	i    int
	cmds [][]string
	argv []string
	word strings.Builder
	// inWord: a word has started, though it may be empty (''). quoted: part of it was quoted.
	inWord, quoted bool
	redirect       bool // the next word is a redirection's target
	ok             bool
}

// parseShell returns the argv of every simple command in s, including those in command and
// process substitutions. ok is false when a quote or substitution does not close.
func parseShell(s string) (cmds [][]string, ok bool) {
	p := &shellParser{s: s, ok: true}
	p.run()
	return p.cmds, p.ok
}

func (p *shellParser) run() {
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		switch c {
		case '\\':
			if p.i < len(p.s) {
				if p.s[p.i] != '\n' { // a backslash and a newline continue the line
					p.add(p.s[p.i])
				}
				p.i++
			}
		case '\'':
			p.inWord, p.quoted = true, true
			end := strings.IndexByte(p.s[p.i:], '\'')
			if end < 0 {
				p.ok, end = false, len(p.s)-p.i
			}
			p.word.WriteString(p.s[p.i : p.i+end])
			p.i = min(p.i+end+1, len(p.s))
		case '"':
			p.inWord, p.quoted = true, true
			p.doubleQuoted()
		case '`':
			p.backquoted()
		case '$':
			p.dollar(false)
		case '#':
			if p.inWord {
				p.add(c)
				continue
			}
			if nl := strings.IndexByte(p.s[p.i:], '\n'); nl >= 0 {
				p.i += nl
			} else {
				p.i = len(p.s)
			}
		case ' ', '\t', '\r':
			p.endWord()
		case '\n', ';', '&', '|', '(', ')':
			p.endCommand()
		case '<', '>':
			if strings.Trim(p.word.String(), "0123456789") == "" && !p.quoted {
				p.word.Reset() // a file descriptor: 2>file
				p.inWord = false
			}
			p.endWord()
			for p.i < len(p.s) && strings.IndexByte("<>&|", p.s[p.i]) >= 0 {
				p.i++
			}
			// <(cmd) runs cmd: the parenthesis starts its command.
			p.redirect = p.i >= len(p.s) || p.s[p.i] != '('
		default:
			p.add(c)
		}
	}
	p.endCommand()
}

func (p *shellParser) add(c byte) {
	p.inWord = true
	p.word.WriteByte(c)
}

func (p *shellParser) endWord() {
	if !p.inWord {
		return
	}
	w, quoted := p.word.String(), p.quoted
	p.word.Reset()
	p.inWord, p.quoted = false, false
	switch {
	case p.redirect:
		p.redirect = false
		return
	case len(p.argv) == 0 && !quoted && shellKeywords[w]:
		return
	case len(p.argv) == 0 && isAssignment(w):
		return
	case len(p.argv) == 0 && !quoted && strings.HasPrefix(w, "{") && strings.Contains(w, ","):
		// {rm,-rf,x} expands to a command.
		p.argv = strings.Split(strings.Trim(w, "{}"), ",")
		return
	}
	p.argv = append(p.argv, w)
}

func (p *shellParser) endCommand() {
	p.endWord()
	p.redirect = false
	if len(p.argv) > 0 {
		p.cmds = append(p.cmds, p.argv)
		p.argv = nil
	}
}

// sub parses a substitution's own commands. Its output is not known, so it adds nothing to
// the word it is in.
func (p *shellParser) sub(s string) {
	cmds, ok := parseShell(s)
	p.cmds = append(p.cmds, cmds...)
	p.ok = p.ok && ok
	p.inWord = true
}

func (p *shellParser) backquoted() {
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		if c == '`' {
			p.sub(b.String())
			return
		}
		if c == '\\' && p.i < len(p.s) && strings.IndexByte("`$\\", p.s[p.i]) >= 0 {
			c = p.s[p.i]
			p.i++
		}
		b.WriteByte(c)
	}
	p.sub(b.String())
	p.ok = false
}

// dollar handles what follows a $: a command substitution, or $'...' and $"..." quoting.
func (p *shellParser) dollar(inDouble bool) {
	if p.i >= len(p.s) {
		p.add('$')
		return
	}
	switch p.s[p.i] {
	case '(':
		p.i++
		start := p.i
		if !p.skipParens() {
			p.ok = false
			p.sub(p.s[start:])
			return
		}
		p.sub(p.s[start : p.i-1])
	case '\'', '"':
		if !inDouble {
			return // the quote itself is read next
		}
		p.add('$')
	default:
		p.add('$')
	}
}

func (p *shellParser) doubleQuoted() {
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		switch c {
		case '"':
			return
		case '\\':
			if p.i < len(p.s) {
				if strings.IndexByte("$`\"\\\n", p.s[p.i]) < 0 {
					p.add(c)
				}
				if p.s[p.i] != '\n' {
					p.add(p.s[p.i])
				}
				p.i++
			}
		case '`':
			p.backquoted()
		case '$':
			p.dollar(true)
		default:
			p.add(c)
		}
	}
	p.ok = false
}

// skipParens moves past the ) that closes a $( already read, skipping quoted text and nested
// parentheses. It reports whether there is one.
func (p *shellParser) skipParens() bool {
	depth := 1
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		switch c {
		case '\\':
			p.i++
		case '\'':
			end := strings.IndexByte(p.s[p.i:], '\'')
			if end < 0 {
				return false
			}
			p.i += end + 1
		case '"':
			q := shellParser{s: p.s, i: p.i, ok: true}
			q.doubleQuoted()
			if !q.ok {
				return false
			}
			p.i = q.i
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return true
			}
		}
	}
	return false
}

// isAssignment reports whether a word before a command is a NAME=value assignment.
func isAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	name = strings.TrimSuffix(name, "+")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}
