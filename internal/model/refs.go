package model

import (
	"strings"
)

// RefPattern turns one file_refs entry into a repo-relative path pattern, dropping symbol
// and line suffixes ("store.go:Func", "store.go#L12", "store.go (helpers)"). It returns ""
// for entries that name no path. A pattern may be a glob, and keeps a directory's final slash.
func RefPattern(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.IndexAny(ref, " \t"); i >= 0 {
		ref = ref[:i]
	}
	ref = cutSymbol(ref)
	for strings.HasPrefix(ref, "./") {
		ref = ref[2:]
	}
	ref = strings.TrimPrefix(ref, "/")
	if ref == "" || ref == "." {
		return ""
	}
	return ref
}

// RefPath reduces one file_refs entry or file name to the clean repo-relative path it names,
// or "" when it names none: a URL, a glob, or a path outside the repository. Unlike a pattern
// it may hold spaces, which file names do.
func RefPath(ref string) string {
	if strings.Contains(ref, "://") {
		return ""
	}
	if i := strings.LastIndex(ref, " ("); i > 0 && strings.HasSuffix(strings.TrimSpace(ref), ")") {
		ref = ref[:i] // "store.go (helpers)"
	}
	return CleanPath(cutSymbol(ref))
}

// cutSymbol drops a ":Func" or "#L12" suffix.
func cutSymbol(ref string) string {
	if i := strings.IndexAny(ref, "#:"); i >= 0 {
		return ref[:i]
	}
	return ref
}

// NoteOverlapsTask reports whether a note shares a tag or a file path with a task, the
// task-specific half of RelevantNotes (pinned notes match there regardless).
func NoteOverlapsTask(n Note, tags, fileRefs []string) bool {
	if RefsOverlap(n.FileRefs, fileRefs) {
		return true
	}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		for _, nt := range n.Tags {
			if nt == t {
				return true
			}
		}
	}
	return false
}

// FileRefPath reduces a file ref ("internal/a.go:Foo", "./web/js/#L3") to a clean path, or ""
// when it is not a path (a bare symbol, URL or glob).
func FileRefPath(ref string) string {
	file, _, _ := strings.Cut(strings.ReplaceAll(ref, "#", ":"), ":")
	if !strings.ContainsAny(file, "/.") {
		return "" // a bare word is a symbol
	}
	return RefPath(ref)
}

// RefsOverlap reports whether two file-ref lists touch the same file, or one names a
// directory that contains a file the other names.
func RefsOverlap(a, b []string) bool {
	exact, dir := ClassifyRefsOverlap(a, b)
	return exact || dir
}

// ClassifyRefsOverlap distinguishes exact file matches from directory-prefix matches.
func ClassifyRefsOverlap(a, b []string) (exact, dir bool) {
	for _, x := range a {
		px := FileRefPath(x)
		if px == "" || px == "." {
			continue
		}
		for _, y := range b {
			py := FileRefPath(y)
			if py == "" || py == "." {
				continue
			}
			if px == py {
				return true, false
			}
			if strings.HasPrefix(py, px+"/") || strings.HasPrefix(px, py+"/") {
				dir = true
			}
		}
	}
	return false, dir
}
