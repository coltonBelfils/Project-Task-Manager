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
	for _, s := range BundledSkills() {
		path := "../.agents/skills/" + s.Name + "/SKILL.md"
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != s.Content {
			t.Errorf("%s differs from embedded skill text: copy it", path)
		}
	}
}

func TestBundledSkillsValid(t *testing.T) {
	all := BundledSkills()
	if len(all) != 7 {
		t.Fatalf("expected 7 bundled skills, got %d", len(all))
	}
	seen := map[string]bool{}
	craftCount := 0
	for _, s := range all {
		if s.Name == "" || seen[s.Name] {
			t.Errorf("invalid or duplicate skill name %q", s.Name)
		}
		seen[s.Name] = true
		if strings.TrimSpace(s.Title) == "" || strings.TrimSpace(s.Summary) == "" {
			t.Errorf("skill %q needs non-empty title and summary", s.Name)
		}
		if !strings.HasPrefix(s.Content, "---\n") {
			t.Errorf("skill %q missing YAML frontmatter", s.Name)
		}
		end := strings.Index(s.Content[4:], "\n---")
		if end < 0 {
			t.Errorf("skill %q has unterminated YAML frontmatter", s.Name)
			continue
		}
		fm := s.Content[4 : 4+end]
		if !strings.Contains(fm, "name: "+s.Name+"\n") {
			t.Errorf("skill %q frontmatter name mismatch:\n%s", s.Name, fm)
		}
		if !strings.Contains(fm, "description: ") {
			t.Errorf("skill %q frontmatter missing description", s.Name)
		}
		if s.Craft {
			craftCount++
			if strings.TrimSpace(s.AvoidWhen) == "" {
				t.Errorf("craft skill %q needs AvoidWhen", s.Name)
			}
			if !strings.Contains(fm, "Do NOT") {
				t.Errorf("craft skill %q frontmatter description should state negative boundary ('Do NOT')", s.Name)
			}
			got, ok := CraftSkillByName(strings.ToUpper(s.Name))
			if !ok || got.Name != s.Name {
				t.Errorf("CraftSkillByName(%q) = (%+v, %v)", s.Name, got, ok)
			}
			body, ok := CraftSkillBody(s.Name)
			if !ok || strings.HasPrefix(body, "---") || !strings.HasPrefix(body, "# ") {
				t.Errorf("CraftSkillBody(%q) returned invalid body (ok=%v): %.60q", s.Name, ok, body)
			}
		}
	}
	if got := len(CraftSkillNames()); got != craftCount || craftCount != 6 {
		t.Fatalf("expected 6 craft skills, got craftCount=%d CraftSkillNames=%d", craftCount, got)
	}
	if _, ok := CraftSkillByName("ptm"); ok {
		t.Error("base ptm skill should not be listed as a craft playbook")
	}
	if _, ok := CraftSkillByName("nonexistent"); ok {
		t.Error("expected CraftSkillByName to return false for unknown name")
	}
	if _, ok := CraftSkillBody("nonexistent"); ok {
		t.Error("expected CraftSkillBody to return false for unknown name")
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
		t.Error("craft guide should not start with YAML frontmatter")
	}
	if len(craft) >= 2500 {
		t.Errorf("craft guide index should stay compact (< 2500 bytes), got %d", len(craft))
	}
	for _, s := range CraftSkills() {
		if !strings.Contains(craft, "`"+s.Name+"`") || !strings.Contains(craft, s.Title) {
			t.Errorf("craft guide missing skill %q (%q):\n%s", s.Name, s.Title, craft)
		}
	}
	if !strings.Contains(craft, "ptm_guide {skill:") || !strings.Contains(craft, "ptm://skill/") {
		t.Errorf("craft guide missing progressive loading pointers:\n%s", craft)
	}
	setup := SetupGuide("PTM", true)
	if strings.Contains(setup, "{{") {
		t.Errorf("SetupGuide left unreplaced placeholder:\n%s", setup)
	}
	for _, s := range BundledSkills() {
		if !strings.Contains(setup, s.Name+"/SKILL.md") {
			t.Errorf("SetupGuide missing %s/SKILL.md", s.Name)
		}
		if !strings.Contains(setup, strings.TrimSpace(s.Content)) {
			t.Errorf("SetupGuide missing body of %s", s.Name)
		}
	}
}
