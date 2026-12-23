// Package redact takes credentials out of text before it is stored, shown or sent. It is the one
// list of what a credential looks like that the store, the runners and the hooks share.
package redact

import "regexp"

const mask = "[redacted]"

// tokens match credentials by their own form: ptm, OpenAI, Anthropic and OpenRouter (sk-), Google,
// Groq, NVIDIA, GitHub, Slack and AWS keys, and bearer tokens.
var tokens = []*regexp.Regexp{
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

// assignment matches a value of any form behind a name that says it is secret.
var assignment = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|API_KEY|APIKEY))\s*[=:]\s*\S+`)

// HasToken reports whether s holds something in the form of a credential.
func HasToken(s string) bool {
	for _, re := range tokens {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// Tokens replaces credentials that show by their form and touches nothing else, so JSON stays
// valid. For text that is not JSON use Text, which finds more.
func Tokens(s string) string {
	for _, re := range tokens {
		s = re.ReplaceAllString(s, mask)
	}
	return s
}

// Text replaces credentials in plain text: those with a known form, and what follows a name such as
// DB_PASSWORD= or api_key:. Lines are kept.
func Text(s string) string {
	return assignment.ReplaceAllString(Tokens(s), "$1="+mask)
}
