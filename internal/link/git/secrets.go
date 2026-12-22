package git

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// secretScanChunk is how much of a file is searched at a time. A line longer than that is
	// searched in pieces that overlap by secretScanOverlap, more than any pattern needs.
	secretScanChunk   = 1 << 20
	secretScanOverlap = 4 << 10
	// allowSecretMarker on a line says that what looks like a secret there is a made-up value,
	// such as a test fixture. It is part of the file, so whoever reviews the change sees it.
	allowSecretMarker = "ptm:allow-secret"
	// maxKeyBlockLines bounds how far the end of a private key is looked for.
	maxKeyBlockLines = 200
)

var allowedEnvFiles = map[string]bool{
	".env.example":  true,
	".env.sample":   true,
	".env.template": true,
	".env.dist":     true,
}

var secretExtensions = map[string]bool{
	".pem":      true,
	".key":      true,
	".p12":      true,
	".pfx":      true,
	".jks":      true,
	".keystore": true,
}

var secretBasenames = map[string]bool{
	"id_rsa":               true,
	"id_ed25519":           true,
	"id_ecdsa":             true,
	"id_dsa":               true,
	"id_xmss":              true,
	".npmrc":               true,
	".netrc":               true,
	".pypirc":              true,
	".htpasswd":            true,
	"htpasswd":             true,
	"credentials.json":     true,
	"secrets.json":         true,
	"secrets.yaml":         true,
	"secrets.yml":          true,
	".secrets":             true,
	"service-account.json": true,
	"service_account.json": true,
	"providers.env":        true,
}

// secretPattern matches within one line. Text without any of the hints cannot match, which is
// much faster to find out than to run the expression.
type secretPattern struct {
	rule  string
	hints []string
	re    *regexp.Regexp
}

var secretPatterns = []secretPattern{
	{rule: "private_key", hints: []string{"PRIVATE KEY-----"}, re: regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`)},
	{rule: "ptm_token", hints: []string{"ptm_"}, re: regexp.MustCompile(`\bptm_(?:w_)?[0-9a-f]{64}\b`)},
	{rule: "github_token", hints: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}, re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{36,}|github_pat_[A-Za-z0-9_]{22,})\b`)},
	{rule: "aws_access_key", hints: []string{"AKIA", "ASIA"}, re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{rule: "anthropic_key", hints: []string{"sk-ant-"}, re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`)},
	{rule: "openai_key", hints: []string{"sk-"}, re: regexp.MustCompile(`\bsk-(?:(?:proj|svcacct|admin|None)-[A-Za-z0-9_-]{20,}|[A-Za-z0-9]{32,}\b)`)},
	{rule: "openrouter_key", hints: []string{"sk-or-v1-"}, re: regexp.MustCompile(`\bsk-or-v1-[0-9a-fA-F]{48,}\b`)},
	{rule: "groq_key", hints: []string{"gsk_"}, re: regexp.MustCompile(`\bgsk_[A-Za-z0-9]{48,}\b`)},
	{rule: "nvidia_key", hints: []string{"nvapi-"}, re: regexp.MustCompile(`\bnvapi-[A-Za-z0-9_-]{48,}`)},
	{rule: "stripe_live_key", hints: []string{"k_live_"}, re: regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{20,}\b`)},
	{rule: "slack_token", hints: []string{"xox"}, re: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{rule: "google_api_key", hints: []string{"AIza"}, re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
}

// CheckSecrets scans repo-relative paths inside worktreeDir for stray secret filenames
// and credential patterns. Deleted files are skipped so removing a secret is allowed.
// unscanned names the binary files, whose content was not searched.
func CheckSecrets(worktreeDir string, relPaths []string) (findings []SecretFinding, unscanned []string, err error) {
	scans, err := scanForSecrets(worktreeDir, relPaths)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range scans {
		findings = append(findings, s.findings...)
		if s.binary {
			unscanned = append(unscanned, s.path)
		}
	}
	return findings, unscanned, nil
}

// secretScan is what the scan of one file found, in order of line and rule.
type secretScan struct {
	path     string
	findings []SecretFinding
	keyEnds  []int // the lines where a private key ends
	binary   bool
}

func scanForSecrets(worktreeDir string, relPaths []string) ([]secretScan, error) {
	paths := make([]string, 0, len(relPaths))
	for _, raw := range relPaths {
		if rel := filepath.ToSlash(strings.TrimSpace(raw)); rel != "" {
			paths = append(paths, rel)
		}
	}
	slices.Sort(paths)
	var scans []secretScan
	for _, rel := range slices.Compact(paths) {
		full := filepath.Join(worktreeDir, filepath.FromSlash(rel))
		st, err := os.Stat(full)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted file
		}
		if err != nil {
			return nil, err
		}
		if st.IsDir() {
			continue
		}
		s, err := scanFile(full, rel)
		if err != nil {
			return nil, err
		}
		if rule := checkSecretFilename(rel); rule != "" {
			s.findings = slices.Insert(s.findings, 0, SecretFinding{Path: rel, Rule: rule})
		}
		scans = append(scans, s)
	}
	return scans, nil
}

// scanFile searches the content of the file at full, however large it is.
func scanFile(full, rel string) (secretScan, error) {
	s := secretScan{path: rel}
	f, err := os.Open(full)
	if err != nil {
		return s, err
	}
	defer f.Close()

	found := map[SecretFinding]bool{} // a set, since overlapping pieces find a match twice
	allowed := map[int]bool{}
	buf := make([]byte, secretScanChunk+secretScanOverlap)
	held := 0 // bytes at the start of buf kept from the last round
	line := 1 // of buf[0]
	for first := true; ; first = false {
		n, err := io.ReadFull(f, buf[held:])
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !last {
			return s, err
		}
		data := buf[:held+n]
		if first && isBinary(data) {
			s.binary = true
			return s, nil
		}
		next := len(data) // where the next round starts
		if !last {
			if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
				next = i + 1
				data = data[:next]
			} else {
				next -= secretScanOverlap
			}
		}
		s.scanText(data, line, found, allowed)
		if last {
			break
		}
		line += bytes.Count(data, []byte{'\n'})
		held = copy(buf, buf[next:])
	}

	for f := range found {
		if !allowed[f.Line] {
			s.findings = append(s.findings, f)
		}
	}
	slices.SortFunc(s.findings, func(a, b SecretFinding) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Rule, b.Rule))
	})
	return s, nil
}

// scanText searches data, whose first line is number line.
func (s *secretScan) scanText(data []byte, line int, found map[SecretFinding]bool, allowed map[int]bool) {
	lineAt := func(i int) int { return line + bytes.Count(data[:i], []byte{'\n'}) }
	for _, pat := range secretPatterns {
		if !slices.ContainsFunc(pat.hints, func(h string) bool { return bytes.Contains(data, []byte(h)) }) {
			continue
		}
		for _, m := range pat.re.FindAllIndex(data, -1) {
			found[SecretFinding{Path: s.path, Rule: pat.rule, Line: lineAt(m[0])}] = true
		}
	}
	if len(found) == 0 {
		return
	}
	each := func(text string, do func(line int)) {
		for at := 0; ; {
			i := bytes.Index(data[at:], []byte(text))
			if i < 0 {
				return
			}
			do(lineAt(at + i))
			at += i + len(text)
		}
	}
	each(allowSecretMarker, func(l int) { allowed[l] = true })
	each("-----END ", func(l int) { s.keyEnds = append(s.keyEnds, l) })
}

// lastLine is the last line of what f found: that of the whole key for a private key.
func (s *secretScan) lastLine(f SecretFinding) int {
	if f.Rule == "private_key" {
		for _, end := range s.keyEnds {
			if end >= f.Line && end-f.Line <= maxKeyBlockLines {
				return end
			}
		}
	}
	return f.Line
}

// checkMergedSecrets is CheckSecrets for a merge in progress in dir: it reports only what is
// on lines that neither parent has. What a parent has is committed already.
func (e *Engine) checkMergedSecrets(ctx context.Context, dir string, relPaths []string) ([]SecretFinding, error) {
	scans, err := scanForSecrets(dir, relPaths)
	if err != nil {
		return nil, err
	}
	parents := []string{"HEAD"}
	if _, err := e.revParseCommit(ctx, dir, "MERGE_HEAD"); err == nil {
		parents = append(parents, "MERGE_HEAD")
	}
	var findings []SecretFinding
	for _, s := range scans {
		if len(s.findings) == 0 {
			continue
		}
		added := make([]addedLines, len(parents))
		for i, parent := range parents {
			if added[i], err = e.linesAdded(ctx, dir, parent, s.path); err != nil {
				return nil, err
			}
		}
		for _, f := range s.findings {
			from, to := f.Line, s.lastLine(f)
			if f.Line == 0 { // the file as such
				from, to = 1, math.MaxInt
				if !slices.ContainsFunc(added, func(a addedLines) bool { return !a.newFile }) {
					findings = append(findings, f)
					continue
				}
			}
			if addedToAll(added, from, to) {
				findings = append(findings, f)
			}
		}
	}
	return findings, nil
}

// addedLines are the lines of a file that a commit does not have, in order.
type addedLines struct {
	newFile bool // the commit does not have the file at all
	ranges  []lineSpan
}

// lineSpan is a range of lines, counted from 1, with both ends.
type lineSpan struct{ from, to int }

// addedToAll reports whether some line between from and to is among the added lines of each.
func addedToAll(added []addedLines, from, to int) bool {
	common := []lineSpan{{from, to}}
	for _, a := range added {
		var next []lineSpan
		for _, c := range common {
			for _, r := range a.ranges {
				if lo, hi := max(c.from, r.from), min(c.to, r.to); lo <= hi {
					next = append(next, lineSpan{lo, hi})
				}
			}
		}
		common = next
	}
	return len(common) > 0
}

var hunkHeader = regexp.MustCompile(`^@@ -\S+ \+(\d+)(?:,(\d+))? @@`)

// linesAdded compares the file rel in the worktree dir with the one in commit.
func (e *Engine) linesAdded(ctx context.Context, dir, commit, rel string) (addedLines, error) {
	out, stderr, err := e.run(ctx, dir, 0, nil, append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
		"--text", "--unified=0", "--inter-hunk-context=0", commit, "--"}, literalPaths(rel)...)...)
	if err != nil {
		return addedLines{}, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("git diff of %s with %s failed", rel, commit), Stderr: stderr, Err: err}
	}
	var a addedLines
	for l := range strings.Lines(out) {
		if len(a.ranges) == 0 && strings.HasPrefix(l, "new file mode ") {
			a.newFile = true
		}
		m := hunkHeader.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		from, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		if count > 0 {
			a.ranges = append(a.ranges, lineSpan{from, from + count - 1})
		}
	}
	return a, nil
}

func checkSecretFilename(rel string) string {
	base := strings.ToLower(filepath.Base(rel))
	if base == ".env" || (strings.HasPrefix(base, ".env.") && !allowedEnvFiles[base]) {
		return "env_file"
	}
	if secretExtensions[strings.ToLower(filepath.Ext(base))] {
		return "secret_file_extension"
	}
	if secretBasenames[base] ||
		strings.HasSuffix(base, "-credentials.json") ||
		(strings.HasPrefix(base, "service-account-") && strings.HasSuffix(base, ".json")) {
		return "secret_filename"
	}
	return ""
}
