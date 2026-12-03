package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ptm/internal/model"
)

const (
	DefaultHost    = "127.0.0.1"
	DefaultPort    = 8787
	MarkerFileName = ".ptm-project"
)

// Config holds runtime configuration resolved from flags and environment variables.
type Config struct {
	DBPath    string
	Actor     model.OwnerRole
	ActorName string
}

// DefaultDBPath returns ~/.local/share/ptm/ptm.db (or PTM_DB if set).
func DefaultDBPath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("PTM_DB")); env != "" {
		return expandHome(env)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "ptm", "ptm.db"), nil
}

// ResolveDBPath expands a user-supplied db path or falls back to DefaultDBPath.
func ResolveDBPath(flagPath string) (string, error) {
	if p := strings.TrimSpace(flagPath); p != "" {
		return expandHome(p)
	}
	return DefaultDBPath()
}

// FeedbackDBEnv names the environment variable that overrides the feedback database path.
const FeedbackDBEnv = "PTM_FEEDBACK_DB"

// ResolveFeedbackDBPath returns where agent feedback about ptm itself is stored. Feedback is
// kept in its own SQLite file, apart from the projects and tasks in the main database:
// $PTM_FEEDBACK_DB when set, otherwise "<name>-feedback.db" beside the main database
// (ptm.db -> ptm-feedback.db). An in-memory or URI main database gets an in-memory one.
func ResolveFeedbackDBPath(mainDBPath string) (string, error) {
	if env := strings.TrimSpace(os.Getenv(FeedbackDBEnv)); env != "" {
		return expandHome(env)
	}
	p := strings.TrimSpace(mainDBPath)
	if p == "" || p == ":memory:" || strings.HasPrefix(p, "file:") {
		return ":memory:", nil
	}
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	base := filepath.Base(p)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		stem = base
	}
	return filepath.Join(filepath.Dir(p), stem+"-feedback.db"), nil
}

// ResolveJournalMode returns the SQLite journal mode from $PTM_JOURNAL_MODE (empty means the
// default, wal). It is not validated here; db.OpenWithOptions rejects unknown modes.
func ResolveJournalMode() string {
	return strings.TrimSpace(os.Getenv("PTM_JOURNAL_MODE"))
}

// ParseActorRole trims/lowercases a raw actor role string and validates it.
func ParseActorRole(raw string) (model.OwnerRole, error) {
	v := strings.TrimSpace(strings.ToLower(raw))
	switch v {
	case string(model.OwnerAgent):
		return model.OwnerAgent, nil
	case string(model.OwnerUser):
		return model.OwnerUser, nil
	default:
		return "", model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("invalid actor %q", raw),
			"Valid values: agent, user.",
		)
	}
}

// ResolveActor validates explicit actor flag or PTM_ACTOR env var and returns role and display name.
func ResolveActor(flagActor, flagName string) (model.OwnerRole, string, error) {
	name := strings.TrimSpace(flagName)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("PTM_ACTOR_NAME"))
	}
	role := model.OwnerAgent
	rawRole := strings.TrimSpace(flagActor)
	if rawRole == "" {
		rawRole = strings.TrimSpace(os.Getenv("PTM_ACTOR"))
	}
	if rawRole != "" {
		parsed, err := ParseActorRole(rawRole)
		if err != nil {
			return "", name, err
		}
		role = parsed
	}
	return role, name, nil
}

// CanonicalPath resolves symlinks and cleans an absolute filesystem path.
func CanonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", nil
	}
	expanded, err := expandHome(p)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Path may not exist yet; return cleaned abs path.
		return filepath.Clean(abs), nil
	}
	return filepath.Clean(resolved), nil
}

// DetectProjectFromCWD walks up from cwd looking for a .ptm-project marker file
// or the deepest project whose RootPath is a prefix of cwd.
func DetectProjectFromCWD(cwd string, projects []model.Project) *model.Project {
	if len(projects) == 0 || strings.TrimSpace(cwd) == "" {
		return nil
	}
	canonCWD, err := CanonicalPath(cwd)
	if err != nil {
		return nil
	}

	// 1. Check .ptm-project marker files walking upward.
	dir := canonCWD
	for {
		marker := filepath.Join(dir, MarkerFileName)
		if data, err := os.ReadFile(marker); err == nil {
			token := strings.TrimSpace(string(data))
			if token != "" {
				for i := range projects {
					if projects[i].Archived {
						continue
					}
					if strings.EqualFold(projects[i].Key, token) || strings.EqualFold(projects[i].Slug, token) {
						return &projects[i]
					}
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// 2. Match against RootPath, preferring the deepest (longest) matching path.
	var best *model.Project
	bestLen := -1
	for i := range projects {
		p := &projects[i]
		if p.Archived || strings.TrimSpace(p.RootPath) == "" {
			continue
		}
		canonRoot, err := CanonicalPath(p.RootPath)
		if err != nil || canonRoot == "" {
			continue
		}
		if isPathWithin(canonCWD, canonRoot) && len(canonRoot) > bestLen {
			best = p
			bestLen = len(canonRoot)
		}
	}
	return best
}

func isPathWithin(path, root string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if strings.EqualFold(path, root) {
			return true
		}
		lowerPath := strings.ToLower(path)
		lowerRoot := strings.ToLower(root)
		if root == string(filepath.Separator) {
			return strings.HasPrefix(lowerPath, lowerRoot)
		}
		return strings.HasPrefix(lowerPath, lowerRoot+string(filepath.Separator))
	}
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func expandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
