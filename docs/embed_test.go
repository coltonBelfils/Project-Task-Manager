package docs

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// This repository uses ptm itself: its agents must get the text that ptm gives everyone (PTM-853).
func TestRepositoryUsesTheShippedText(t *testing.T) {
	agents, err := os.ReadFile("../AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if want := "<!-- ptm:start -->\n" + strings.TrimSpace(AgentsSnippet) + "\n<!-- ptm:end -->"; !strings.Contains(string(agents), want) {
		t.Error("the ptm section of AGENTS.md differs from docs/AGENTS_SNIPPET.md: copy it")
	}
	for _, s := range []struct {
		path string
		want string
	}{
		{"../.agents/skills/ptm/SKILL.md", SkillMD},
		{"../.agents/skills/engineering-craft/SKILL.md", EngineeringCraftSkillMD},
		{"../.agents/skills/ui-ux-craft/SKILL.md", UIUXCraftSkillMD},
	} {
		got, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatalf("read %s: %v", s.path, err)
		}
		if string(got) != s.want {
			t.Errorf("%s differs from embedded skill text: copy it", s.path)
		}
	}
}

func TestBuiltinGlobalNotesValid(t *testing.T) {
	notes := BuiltinGlobalNotes()
	if len(notes) < 3 {
		t.Fatalf("expected at least 3 built-in global notes, got %d", len(notes))
	}
	validAudience := map[string]bool{"all": true, "lead": true, "worker": true, "review": true}
	seen := map[string]bool{}
	for _, n := range notes {
		if n.Key == "" || seen[n.Key] {
			t.Errorf("invalid or duplicate builtin key %q", n.Key)
		}
		seen[n.Key] = true
		if strings.TrimSpace(n.Title) == "" || strings.TrimSpace(n.Body) == "" {
			t.Errorf("builtin note %q needs non-empty title and body", n.Key)
		}
		if strings.ContainsAny(n.Summary, "\r\n") || utf8.RuneCountInString(n.Summary) > 160 {
			t.Errorf("builtin note %q summary must be one line <= 160 runes (got %d)", n.Key, utf8.RuneCountInString(n.Summary))
		}
		if !validAudience[n.Audience] {
			t.Errorf("builtin note %q has invalid audience %q", n.Key, n.Audience)
		}
		got, ok := BuiltinGlobalNoteByKey(n.Key)
		if !ok || got.Title != n.Title {
			t.Errorf("BuiltinGlobalNoteByKey(%q) = (%+v, %v)", n.Key, got, ok)
		}
	}
	if _, ok := BuiltinGlobalNoteByKey("nonexistent"); ok {
		t.Error("expected BuiltinGlobalNoteByKey to return false for unknown key")
	}
}

func TestCraftGuideAndSetupGuide(t *testing.T) {
	craft, ok := SelectGuideTopic("craft")
	if !ok {
		t.Fatal("SelectGuideTopic(\"craft\") returned ok=false")
	}
	if strings.HasPrefix(craft, "---") {
		t.Error("craft guide should strip YAML frontmatter")
	}
	if !strings.Contains(craft, "# Engineering Craft, Architecture & Ownership") || !strings.Contains(craft, "# UI/UX & Product Craft") {
		t.Errorf("craft guide missing expected sections:\n%s", craft)
	}
	setup := SetupGuide("PTM", true)
	for _, want := range []string{
		"ptm/SKILL.md",
		"engineering-craft/SKILL.md",
		"ui-ux-craft/SKILL.md",
		strings.TrimSpace(SkillMD),
		strings.TrimSpace(EngineeringCraftSkillMD),
		strings.TrimSpace(UIUXCraftSkillMD),
	} {
		if !strings.Contains(setup, want) {
			t.Errorf("SetupGuide missing %q", want[:min(len(want), 40)])
		}
	}
}
