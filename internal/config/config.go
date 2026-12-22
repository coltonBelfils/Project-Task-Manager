package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 8787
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
		return projpath.ExpandHome(env)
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
		return projpath.ExpandHome(p)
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
		return projpath.ExpandHome(env)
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
