package main

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"PTM_MCP_TOKENS": "token-aaaaaaaaaaaaaaaa, token-bbbbbbbbbbbbbbbb"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != defaultDBPath || cfg.JournalMode != "delete" || len(cfg.Tokens) != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.MCP.ActorRole != model.OwnerAgent || cfg.AllowNoAuth {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"PTM_MCP_TOKENS":          "token-aaaaaaaaaaaaaaaa",
		"PTM_DB":                  "/tmp/x.db",
		"PTM_JOURNAL_MODE":        "truncate",
		"PTM_MCP_ALLOWED_ORIGINS": "https://a.example,https://b.example",
		"PTM_PROJECT":             "PTM",
		"PTM_ACTOR":               "user",
		"PTM_ACTOR_NAME":          "me",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != "/tmp/x.db" || cfg.JournalMode != "truncate" || len(cfg.AllowedOrigins) != 2 ||
		cfg.MCP.DefaultProject != "PTM" || cfg.MCP.ActorRole != model.OwnerUser || cfg.MCP.ActorName != "me" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	if _, err := loadConfig(env(nil)); err == nil || !strings.Contains(err.Error(), "PTM_MCP_TOKENS") {
		t.Fatalf("missing tokens error = %v", err)
	}
	if _, err := loadConfig(env(map[string]string{"PTM_MCP_TOKENS": "token-aaaaaaaaaaaaaaaa", "PTM_ACTOR": "robot"})); err == nil {
		t.Fatal("expected invalid actor error")
	}
}
