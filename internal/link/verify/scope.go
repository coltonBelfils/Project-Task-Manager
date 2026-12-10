package verify

import (
	"path"
	"strings"
)

// Scope policies, as stored in a task's file_scope_policy. An unset policy acts as PolicyWarn.
const (
	PolicyOff    = "off"
	PolicyWarn   = "warn"
	PolicyStrict = "strict"
)

// EffectivePolicy maps a stored policy to the one applied: "" (unset) is warn.
func EffectivePolicy(p string) string {
	switch p = strings.ToLower(strings.TrimSpace(p)); p {
	case PolicyOff, PolicyStrict:
		return p
	}
	return PolicyWarn
}

// refPattern turns one file_refs entry into a repo-relative path pattern, dropping symbol
// and line suffixes ("store.go:Func", "store.go#L12", "store.go (helpers)"). It returns ""
// for entries that name no path.
func refPattern(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.IndexAny(ref, " \t"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.IndexAny(ref, "#:"); i >= 0 {
		ref = ref[:i]
	}
	for strings.HasPrefix(ref, "./") {
		ref = ref[2:]
	}
	ref = strings.TrimPrefix(ref, "/")
	if ref == "" || ref == "." {
		return ""
	}
	return ref
}

// matchRef reports whether a repo-relative path is covered by one file_refs pattern: the
// same file, a file under a directory ("internal/link/" or "internal/link"), or a glob
// ("web/*.js", "internal/**").
func matchRef(pattern, p string) bool {
	if pattern == "" {
		return false
	}
	if i := strings.Index(pattern, "**"); i >= 0 {
		return strings.HasPrefix(p, pattern[:i])
	}
	if strings.ContainsAny(pattern, "*?[") {
		if ok, _ := path.Match(pattern, p); ok {
			return true
		}
		// A glob naming a directory covers what is under it.
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if ok, _ := path.Match(strings.TrimSuffix(pattern, "/"), dir); ok {
				return true
			}
		}
		return false
	}
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(p, pattern)
	}
	return p == pattern || strings.HasPrefix(p, pattern+"/")
}

// OutOfScope returns the paths no file_refs entry covers, in their original order.
func OutOfScope(paths, refs []string) []string {
	var patterns []string
	for _, r := range refs {
		if p := refPattern(r); p != "" {
			patterns = append(patterns, p)
		}
	}
	var out []string
	for _, p := range paths {
		covered := false
		for _, pat := range patterns {
			if matchRef(pat, p) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

// hasPathRefs reports whether any file_refs entry names a path.
func hasPathRefs(refs []string) bool {
	for _, r := range refs {
		if refPattern(r) != "" {
			return true
		}
	}
	return false
}
