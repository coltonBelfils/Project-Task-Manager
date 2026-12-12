package main

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": sum}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != defaultDBPath || cfg.JournalMode != "delete" || cfg.Bootstrap == nil ||
		cfg.Bootstrap.Handle != "admin" || cfg.Bootstrap.TokenSHA256 != sum {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.MCP.ActorRole != model.OwnerAgent || cfg.MCP.ActorName != "" || cfg.AllowNoAuth {
		t.Fatalf("cfg = %+v", cfg)
	}
	// Without a bootstrap digest the server still starts; only existing tokens work.
	if cfg, err := loadConfig(env(nil)); err != nil || cfg.Bootstrap != nil {
		t.Fatalf("no bootstrap = %+v, %v", cfg, err)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"PTM_BOOTSTRAP_TOKEN_SHA256": sum,
		"PTM_BOOTSTRAP_ADMIN":        "colt",
		"PTM_DB":                     "/tmp/x.db",
		"PTM_JOURNAL_MODE":           "truncate",
		"PTM_MCP_ALLOWED_ORIGINS":    "https://a.example,https://b.example",
		"PTM_PUBLIC_URL":             "https://lambda.example",
		"PTM_TRUST_PROXY":            "true",
		"PTM_PROJECT":                "PTM",
		"PTM_ACTOR":                  "user",
		"PTM_ACTOR_NAME":             "me",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != "/tmp/x.db" || cfg.JournalMode != "truncate" || len(cfg.AllowedOrigins) != 2 ||
		cfg.PublicURL != "https://lambda.example" || !cfg.TrustProxy ||
		cfg.Bootstrap.Handle != "colt" || cfg.MCP.DefaultProject != "PTM" ||
		cfg.MCP.ActorRole != model.OwnerUser || cfg.MCP.ActorName != "me" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"legacy tokens":       {"PTM_MCP_TOKENS": "token-aaaaaaaaaaaaaaaa"},
		"invalid actor":       {"PTM_ACTOR": "robot"},
		"plaintext as hash":   {"PTM_BOOTSTRAP_TOKEN_SHA256": "ptm_abc"},
		"admin without hash":  {"PTM_BOOTSTRAP_ADMIN": "colt"},
		"invalid trust proxy": {"PTM_TRUST_PROXY": "maybe"},
	}
	for name, e := range cases {
		if _, err := loadConfig(env(e)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := loadConfig(env(map[string]string{"PTM_MCP_TOKENS": "x"})); !strings.Contains(err.Error(), "PTM_BOOTSTRAP_TOKEN_SHA256") {
		t.Fatalf("legacy error = %v", err)
	}
}
