package model

import "strings"

// Readiness gap identifiers reported by ReadinessGaps.
const (
	GapDescription  = "description"
	GapFileRefs     = "file_refs"
	GapVerification = "verification"
)

// minConcreteCriteria is the shortest acceptance_criteria treated as concrete
// enough for a small model to check its own work against.
const minConcreteCriteria = 20

// SmallModelEligible reports whether a task is an open agent-owned leaf of a
// work kind whose difficulty (trivial, easy or medium) makes it a candidate for
// a small worker model. Coarse epics, decisions, questions, hard/expert and
// unrated tasks are never eligible, so readiness checks never flag them.
func SmallModelEligible(t Task) bool {
	if !t.IsLeaf || t.Status.IsTerminal() || t.OwnerRole != OwnerAgent {
		return false
	}
	switch t.Kind {
	case KindTask, KindBug, KindChore:
	default:
		return false
	}
	switch t.Difficulty {
	case DifficultyTrivial, DifficultyEasy, DifficultyMedium:
		return true
	}
	return false
}

// ReadinessGaps lists the scaffolding a small-model-eligible task lacks:
// a description, at least one specific file_ref (a file or symbol, not a bare
// directory), and a way to verify the work (verify_cmds or concrete
// acceptance_criteria). It returns nil for ineligible tasks.
func ReadinessGaps(t Task) []string {
	if !SmallModelEligible(t) {
		return nil
	}
	var gaps []string
	if strings.TrimSpace(t.Description) == "" {
		gaps = append(gaps, GapDescription)
	}
	if !hasSpecificFileRef(t.FileRefs) {
		gaps = append(gaps, GapFileRefs)
	}
	if len(t.VerifyCmds) == 0 && len(strings.TrimSpace(t.AcceptanceCriteria)) < minConcreteCriteria {
		gaps = append(gaps, GapVerification)
	}
	return gaps
}

// WorkerReady reports whether a task is small-model eligible and has every
// piece of scaffolding a small worker needs.
func WorkerReady(t Task) bool {
	return SmallModelEligible(t) && len(ReadinessGaps(t)) == 0
}

// hasSpecificFileRef reports whether any ref names a file or symbol rather than
// a directory or a glob over everything.
func hasSpecificFileRef(refs []string) bool {
	for _, r := range refs {
		r = strings.TrimSpace(r)
		if r == "" || strings.HasSuffix(r, "/") || r == "." || r == "*" || strings.HasSuffix(r, "/*") || strings.HasSuffix(r, "/**") {
			continue
		}
		base := r
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		// A file has an extension, a known extensionless name or an all-caps
		// name (VERSION, README, CHANGELOG); a symbol pointer carries ':' or
		// '#' or a dotted name. Plain directory paths such as "internal/store"
		// carry none of these.
		if strings.ContainsAny(base, ".:#") || knownExtensionless[base] || allCapsName(base) {
			return true
		}
	}
	return false
}

var knownExtensionless = map[string]bool{
	"Makefile": true, "GNUmakefile": true, "Dockerfile": true, "Containerfile": true,
	"Justfile": true, "Rakefile": true, "Gemfile": true, "Procfile": true,
	"Vagrantfile": true, "Brewfile": true, "Jenkinsfile": true, "Caddyfile": true,
	"LICENSE": true, "go.mod": true,
}

// allCapsName reports whether base is an upper-case file name such as VERSION,
// README, CHANGELOG, CODEOWNERS or LICENSE_APACHE: at least two letters, all
// upper case, and otherwise only digits, '_' or '-'. Directories are almost
// never named this way, so such a ref counts as a file.
func allCapsName(base string) bool {
	letters := 0
	for _, r := range base {
		switch {
		case r >= 'A' && r <= 'Z':
			letters++
		case r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return letters >= 2
}

// ReadinessHint renders the gaps as one actionable sentence fragment.
func ReadinessHint(gaps []string) string {
	parts := make([]string, 0, len(gaps))
	for _, g := range gaps {
		switch g {
		case GapDescription:
			parts = append(parts, "a description")
		case GapFileRefs:
			parts = append(parts, "specific file_refs (files or symbols, not directories)")
		case GapVerification:
			parts = append(parts, "verify_cmds or concrete acceptance_criteria")
		}
	}
	return strings.Join(parts, ", ")
}
