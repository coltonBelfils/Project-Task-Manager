package git

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const maxSecretScanBytes = 2 << 20 // 2 MiB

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

type secretPattern struct {
	rule string
	re   *regexp.Regexp
}

var secretPatterns = []secretPattern{
	{rule: "private_key", re: regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`)},
	{rule: "ptm_token", re: regexp.MustCompile(`\bptm_(?:w_)?[0-9a-f]{64}\b`)},
	{rule: "github_token", re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{36,}|github_pat_[A-Za-z0-9_]{22,})\b`)},
	{rule: "aws_access_key", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{rule: "anthropic_key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`)},
	{rule: "openai_key", re: regexp.MustCompile(`\bsk-(?:(?:proj|svcacct|admin|None)-[A-Za-z0-9_-]{20,}|[A-Za-z0-9]{32,}\b)`)},
	{rule: "openrouter_key", re: regexp.MustCompile(`\bsk-or-v1-[0-9a-fA-F]{48,}\b`)},
	{rule: "groq_key", re: regexp.MustCompile(`\bgsk_[A-Za-z0-9]{48,}\b`)},
	{rule: "nvidia_key", re: regexp.MustCompile(`\bnvapi-[A-Za-z0-9_-]{48,}`)},
	{rule: "stripe_live_key", re: regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{20,}\b`)},
	{rule: "slack_token", re: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{rule: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
}

// CheckSecrets scans repo-relative paths inside worktreeDir for stray secret filenames
// and credential patterns. Deleted files are skipped so removing a secret is allowed.
func CheckSecrets(worktreeDir string, relPaths []string) ([]SecretFinding, error) {
	var findings []SecretFinding
	seen := make(map[SecretFinding]bool)
	add := func(f SecretFinding) {
		if !seen[f] {
			seen[f] = true
			findings = append(findings, f)
		}
	}

	for _, rawRel := range relPaths {
		rel := filepath.ToSlash(strings.TrimSpace(rawRel))
		if rel == "" {
			continue
		}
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

		if rule := checkSecretFilename(rel); rule != "" {
			add(SecretFinding{Path: rel, Rule: rule})
		}

		f, err := os.Open(full)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxSecretScanBytes))
		_ = f.Close()
		if readErr != nil {
			return nil, readErr
		}
		probeLen := min(len(data), 8192)
		if bytes.IndexByte(data[:probeLen], 0) >= 0 {
			continue // binary file
		}

		lines := bytes.Split(data, []byte{'\n'})
		for idx, line := range lines {
			lineNo := idx + 1
			for _, pat := range secretPatterns {
				if pat.re.Match(line) {
					add(SecretFinding{Path: rel, Rule: pat.rule, Line: lineNo})
				}
			}
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Path != findings[j].Path {
			return findings[i].Path < findings[j].Path
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].Rule < findings[j].Rule
	})
	return findings, nil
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
