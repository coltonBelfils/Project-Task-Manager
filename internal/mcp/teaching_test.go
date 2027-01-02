package mcp

import (
	"regexp"
	"strings"
	"testing"

	"ptm/docs"
)

// The text agents learn from must teach only the listed tools; hidden aliases are mentioned
// only in the guide's reference mapping.
func TestTeachingTextNamesOnlyCoreTools(t *testing.T) {
	srv, _ := feedbackServer(t)
	session, rpcErr := srv.getPrompt("ptm_session_start", map[string]string{"project": "FB"})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	texts := map[string]string{
		"serverInstructions":   serverInstructions,
		"guide core":           docs.GuideCore(),
		"AGENTS snippet":       docs.AgentsSnippet,
		"SKILL.md":             docs.SkillMD,
		"session_start prompt": session.Messages[0].Content.Text,
	}
	for _, topic := range docs.GuideTopics {
		if topic == "reference" || topic == "all" {
			continue
		}
		content, ok := docs.SelectGuideTopic(topic)
		if !ok {
			t.Fatalf("topic %q does not resolve", topic)
		}
		texts["guide topic "+topic] = content
	}
	for _, s := range docs.CraftSkills() {
		texts["skill "+s.Name] = s.Content
	}
	if len(srv.catalog.hidden) < 30 {
		t.Fatalf("expected the legacy aliases to be hidden, got %d", len(srv.catalog.hidden))
	}
	listed := map[string]bool{}
	for _, n := range coreTools {
		listed[n] = true
	}
	// The worker-mode tools are listed on worker connections only.
	listed["ptm_task"], listed["ptm_finish"] = true, true
	toolName := regexp.MustCompile(`\bptm_[a-z_]+\b`)
	for label, text := range texts {
		for _, name := range toolName.FindAllString(text, -1) {
			if !listed[name] {
				t.Errorf("%s mentions %s, which is not a listed tool", label, name)
			}
		}
	}
	// Every core tool is taught in the core guide.
	core := docs.GuideCore()
	for _, n := range coreTools {
		if !strings.Contains(core, "`"+n) {
			t.Errorf("guide core does not mention %s", n)
		}
	}
	// The reference topic maps every hidden alias to its replacement.
	ref, _ := docs.SelectGuideTopic("reference")
	for _, alias := range srv.catalog.hidden {
		old := alias.Name
		if !strings.Contains(ref, "`"+old+"`") {
			t.Errorf("reference topic lacks the mapping for %s", old)
		}
	}
}

// Every text agents start from must tell them to log work before doing it.
func TestTeachingTextSaysLogFirst(t *testing.T) {
	srv, _ := feedbackServer(t)
	session, rpcErr := srv.getPrompt("ptm_session_start", nil)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for label, text := range map[string]string{
		"serverInstructions":   serverInstructions,
		"guide core":           docs.GuideCore(),
		"AGENTS snippet":       docs.AgentsSnippet,
		"SKILL.md":             docs.SkillMD,
		"session_start prompt": session.Messages[0].Content.Text,
	} {
		for _, want := range []string{"every task", "before you start it", "placeholder", "atomic"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", label, want)
			}
		}
		if strings.Contains(text, "Don't plan what you are about to") {
			t.Errorf("%s still tells agents not to log quick work first", label)
		}
	}
}

func TestGuideTopicsResolve(t *testing.T) {
	seen := map[string]bool{}
	for _, topic := range docs.GuideTopics {
		content, ok := docs.SelectGuideTopic(topic)
		if !ok || strings.TrimSpace(content) == "" {
			t.Fatalf("topic %q: ok=%v empty=%v", topic, ok, content == "")
		}
		if seen[content] && topic != "all" {
			t.Errorf("topic %q returns the same text as another topic", topic)
		}
		seen[content] = true
	}
	if def, _ := docs.SelectGuideTopic(""); def != docs.GuideCore() {
		t.Error("default topic is not the core guide")
	}
	if n := strings.Count(docs.GuideCore(), "\n"); n > 90 {
		t.Errorf("core guide is %d lines; keep it short", n)
	}
	for _, old := range []string{"workflow", "user-tasks", "needs-update", "mcp", "json", "replanning", "cli"} {
		if _, ok := docs.SelectGuideTopic(old); !ok {
			t.Errorf("older topic %q no longer resolves", old)
		}
	}
	if _, ok := docs.SelectGuideTopic("bogus"); ok {
		t.Error("bogus topic resolved")
	}
	gitTopic, ok := docs.SelectGuideTopic("git")
	if !ok {
		t.Fatal("git topic does not resolve")
	}
	for _, want := range []string{"git_branch", "git_commit", "git_merge", "git_resume", "merge_start"} {
		if !strings.Contains(gitTopic, want) {
			t.Errorf("git topic lacks %q", want)
		}
	}
	if team, _ := docs.SelectGuideTopic("team"); !strings.Contains(team, "`git` topic") {
		t.Error("the team topic does not send agents to the git topic")
	}
}

// Facts an agent cannot work out from the tool list, so trimming must not drop them.
func TestTeachingTextKeepsReplyFollowUps(t *testing.T) {
	if !strings.Contains(serverInstructions, "possibly_stale") {
		t.Error("serverInstructions does not tell agents to check possibly_stale")
	}
	for _, want := range []string{"removed_subtasks", "force: true"} {
		if !strings.Contains(docs.GuideCore(), want) {
			t.Errorf("guide core lacks %q", want)
		}
	}
}
