package docs

import (
	_ "embed"
	"strings"
)

// AgentGuide holds the embedded AI agent manual: a short "Core" section followed by topic sections.
//
//go:embed AGENT_GUIDE.md
var AgentGuide string

// AgentsSnippet is the drop-in AGENTS.md / CLAUDE.md section that the setup guide hands out.
//
//go:embed AGENTS_SNIPPET.md
var AgentsSnippet string

// SkillMD is the agent skill file that the setup guide hands out.
//
//go:embed skill/SKILL.md
var SkillMD string

//go:embed SETUP.md
var setupMD string

// SetupGuide tells an agent how to write ptm's files into a repository using only its MCP
// connection. project is the key to put in AGENTS.md ("" leaves <KEY> for the agent to fill
// in). hosted adds the step that removes config needing a local ptm command.
func SetupGuide(project string, hosted bool) string {
	if project = strings.TrimSpace(project); project == "" {
		project = "<KEY>"
	}
	text := setupMD
	const start, end = "<!-- remote:start -->\n", "<!-- remote:end -->\n"
	if i, j := strings.Index(text, start), strings.Index(text, end); i >= 0 && j > i {
		steps := ""
		if hosted {
			steps = text[i+len(start) : j]
		}
		text = text[:i] + steps + text[j+len(end):]
	}
	snippet := strings.Replace(strings.TrimSpace(AgentsSnippet), "passing `project` or `cwd`", "passing `project: \""+project+"\"`", 1)
	return strings.TrimSpace(strings.NewReplacer(
		"{{PROJECT}}", project,
		"{{SNIPPET}}", snippet,
		"{{SKILL}}", strings.TrimSpace(SkillMD),
	).Replace(text))
}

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
	"remote",
	"team",
	"git",
	"dispatch",
	"feedback",
	"setup",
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
	"remote":     "## Remote",
	"team":       "## Team",
	"git":        "## Git",
	"dispatch":   "## Dispatch",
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
	"cli":          "## Remote", // the commands themselves are in OPERATORS.md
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
	case "setup":
		return SetupGuide("", false), true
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
