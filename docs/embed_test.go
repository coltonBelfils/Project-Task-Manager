package docs

import (
	"os"
	"strings"
	"testing"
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
	skill, err := os.ReadFile("../.agents/skills/ptm/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(skill) != SkillMD {
		t.Error(".agents/skills/ptm/SKILL.md differs from docs/skill/SKILL.md: copy it")
	}
}
