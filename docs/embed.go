package docs

import (
	_ "embed"
	"strings"
)

// AgentGuide holds the embedded AI agent manual: a short "Core" section followed by topic sections.
//
//go:embed AGENT_GUIDE.md
var AgentGuide string

// AgentsSnippet is the drop-in AGENTS.md / CLAUDE.md section printed by ptm init-agent-docs.
//
//go:embed AGENTS_SNIPPET.md
var AgentsSnippet string

// SkillMD is the agent skill file printed by ptm init-agent-docs --format skill.
//
//go:embed skill/SKILL.md
var SkillMD string

// GuideTopics lists the valid guide topics in display order. "core" (the default) is the short
// session-loop guide; "all" is the whole manual.
var GuideTopics = []string{
	"core",
	"planning",
	"user",
	"notes",
	"staleness",
	"replanning",
	"reference",
	"cli",
	"remote",
	"feedback",
	"all",
}

// guideSections maps each topic (and older topic names, kept so existing prompts and scripts
// still work) to the heading of its section in AgentGuide.
var guideSections = map[string]string{
	"core":       "## Core",
	"planning":   "## Planning",
	"user":       "## User",
	"notes":      "## Notes",
	"staleness":  "## Staleness",
	"replanning": "## Replanning",
	"reference":  "## Reference",
	"cli":        "## CLI",
	"remote":     "## Remote",
	"feedback":   "## Feedback",

	// Older topic names.
	"workflow":     "## Core",
	"user-tasks":   "## User",
	"needs-update": "## Staleness",
	"relations":    "## Planning",
	"projects":     "## Planning",
	"blocking":     "## Planning",
	"deferring":    "## Planning",
	"atomicity":    "## Replanning",
	"json":         "## Reference",
	"mcp":          "## Reference",
	"replies":      "## Reference",
}

// GuideCore returns the introduction plus the Core section: everything an agent needs for an
// ordinary session.
func GuideCore() string {
	end := strings.Index(AgentGuide, "\n## Planning")
	if end < 0 {
		return AgentGuide
	}
	return strings.TrimSpace(AgentGuide[:end])
}

// SelectGuideTopic returns the guide text for topic: the core guide when topic is empty or
// "core", the whole manual for "all", otherwise the matching section. It returns ("", false)
// for unknown topics.
func SelectGuideTopic(topic string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(topic))
	switch t {
	case "", "core":
		return GuideCore(), true
	case "all", "full":
		return AgentGuide, true
	}
	header, ok := guideSections[t]
	if !ok {
		return "", false
	}
	idx := strings.Index(AgentGuide, header+"\n")
	if idx < 0 {
		return AgentGuide, true
	}
	rest := AgentGuide[idx:]
	if next := strings.Index(rest[len(header):], "\n## "); next >= 0 {
		rest = rest[:len(header)+next]
	}
	return strings.TrimSpace(rest), true
}
