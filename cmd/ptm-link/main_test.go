package main

import (
	"slices"
	"strings"
	"testing"

	"ptm/internal/harness"
)

func TestSanitizeServicePath(t *testing.T) {
	home := "/home/alice"
	raw := strings.Join([]string{
		"",
		"relative/bin",
		"/tmp/agent-bin",
		"/private/tmp/foo",
		"/var/tmp/bar",
		"/var/folders/ab/xyz/T/wrap",
		"/home/alice/.cache/rm-guard/bin",
		"/opt/custom/bin",
		"/usr/bin",
		"/opt/custom/bin", // duplicate
	}, ":")

	got := strings.Split(sanitizeServicePathFor("darwin", raw, home, "/opt/ptm/bin"), ":")
	for _, banned := range []string{"", "relative/bin", "/tmp/agent-bin", "/private/tmp/foo", "/var/tmp/bar", "/var/folders/ab/xyz/T/wrap", "/home/alice/.cache/rm-guard/bin"} {
		if slices.Contains(got, banned) {
			t.Errorf("sanitized PATH kept ephemeral entry %q: %v", banned, got)
		}
	}
	for _, want := range []string{"/opt/custom/bin", "/opt/ptm/bin", "/home/alice/.local/bin", "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if !slices.Contains(got, want) {
			t.Errorf("sanitized PATH missing %q: %v", want, got)
		}
	}
	count := 0
	for _, s := range got {
		if s == "/opt/custom/bin" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected deduplicated /opt/custom/bin, got %v", got)
	}
}

func TestParseHarnessList(t *testing.T) {
	got, err := parseHarnessList(" Antigravity, claude , antigravity ")
	if err != nil || strings.Join(got, ",") != "antigravity,claude" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if got, err := parseHarnessList(""); err != nil || got != nil {
		t.Fatalf("empty got=%v err=%v", got, err)
	}
	if _, err := parseHarnessList("bogus"); err == nil {
		t.Fatal("expected error for unknown harness")
	}
}

func TestDoctorHasIssues(t *testing.T) {
	okList := []harness.Status{
		{Harness: "antigravity", Installed: true, Status: harness.MCPOK},
		{Harness: "t3", Installed: true, Status: harness.MCPInherited},
		{Harness: "codex", Installed: false, Status: harness.MCPNotInstalled},
	}
	if doctorHasIssues(okList, []harness.HarnessProbe{{Harness: "antigravity", Probe: harness.ProbeResult{Status: harness.ProbeOK}}}) {
		t.Fatal("unexpected issues for healthy status")
	}
	if !doctorHasIssues([]harness.Status{{Harness: "claude", Installed: true, Status: harness.MCPMissing}}, nil) {
		t.Fatal("expected issue for missing MCP")
	}
	if !doctorHasIssues([]harness.Status{{Harness: "antigravity", Installed: true, Status: harness.MCPOK, Detail: "T3 Antigravity profile p1 mcp_config.json is missing or out of sync"}}, nil) {
		t.Fatal("expected issue for out-of-sync T3 profile")
	}
	if !doctorHasIssues(okList, []harness.HarnessProbe{{Harness: "antigravity", Probe: harness.ProbeResult{Status: harness.ProbeAuthFailed}}}) {
		t.Fatal("expected issue for failed auth probe")
	}
}
