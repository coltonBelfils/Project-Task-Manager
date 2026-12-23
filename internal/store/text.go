package store

import (
	"regexp"
	"strings"
)

// statusSecretPatterns match credentials (API keys, GitHub, Slack and AWS key ids, bearer
// tokens). Kept in step with runner.secretPatterns and
// link.hookSecretPatterns. sk- also covers OpenRouter's sk-or- keys.
var statusSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`ptm_(?:w_)?[0-9a-fA-F]{16,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{16,}`),
	regexp.MustCompile(`gsk_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`nvapi-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
	regexp.MustCompile(`xox[abeprs]-[0-9A-Za-z-]{10,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
}

// containsSecret reports whether s holds something that looks like a credential.
func containsSecret(s string) bool {
	for _, pat := range statusSecretPatterns {
		if pat.MatchString(s) {
			return true
		}
	}
	return apiKeyAssignment.MatchString(s)
}

// apiKeyAssignment matches NAME_API_KEY=value style assignments and JSON keys such as
// "api_key": "...", so a key pasted into profile options is caught even without a known prefix.
var apiKeyAssignment = regexp.MustCompile(`(?i)(api[_-]?key|secret|token|password|authorization)"?\s*[=:]\s*"?[^"\s,}]{8,}`)

// cleanStatusNote makes one line of s, without credentials, that fits a list.
func cleanStatusNote(s string) string {
	return clipRunes(Redact(strings.Join(strings.Fields(s), " ")), 240)
}

func cleanName(s string, max int) string {
	return clipRunes(strings.TrimSpace(s), max)
}

// Redact removes credentials from multi-line text (excerpts, summaries) but keeps its lines.
func Redact(s string) string {
	for _, pat := range statusSecretPatterns {
		s = pat.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// clipRunes cuts s to maxRunes characters. Redact first, so that no cut leaves half a credential.
func clipRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return s
}

func cleanProvider(s string) string {
	return clipRunes(strings.ToLower(cleanStatusNote(s)), 64)
}

func cleanModel(s string) string {
	return clipRunes(cleanStatusNote(s), 128)
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// cleanEffort normalizes a reasoning-effort label (low, medium, high, xhigh, ...).
func cleanEffort(s string) string {
	return clipRunes(strings.ToLower(cleanStatusNote(s)), 16)
}

// clipBytes cuts s to n bytes, without half a character at the end.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// clip is clipBytes that shows the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clipBytes(s, n) + "…"
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
