package config

import (
	"cmp"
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

// OldFeedbackDBPath is where feedback about ptm was stored until it moved into the main database
// (PTM-936): "<name>-feedback.db" beside that one (ptm.db -> ptm-feedback.db). It is empty for an
// in-memory or URI main database, which had none.
func OldFeedbackDBPath(mainDBPath string) string {
	p, _, _ := strings.Cut(strings.TrimSpace(mainDBPath), "?")
	if p == "" || p == ":memory:" || strings.HasPrefix(p, "file:") {
		return ""
	}
	base := filepath.Base(p)
	stem := cmp.Or(strings.TrimSuffix(base, filepath.Ext(base)), base)
	return filepath.Join(filepath.Dir(p), stem+"-feedback.db")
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
