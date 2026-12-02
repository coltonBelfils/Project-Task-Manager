package docs

import (
	_ "embed"
	"strings"
)

// AgentGuide holds the embedded comprehensive AI agent manual.
//
//go:embed AGENT_GUIDE.md
var AgentGuide string

// GuideTopics lists all valid focused guide topics in display order.
var GuideTopics = []string{
	"workflow",
	"user-tasks",
	"needs-update",
	"relations",
	"atomicity",
	"json",
	"projects",
	"mcp",
	"replies",
	"blocking",
	"deferring",
	"replanning",
}

// SelectGuideTopic returns the full AgentGuide (when topic is empty) or the
// markdown section matching topic. It returns ("", false) for unknown topics.
func SelectGuideTopic(topic string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(topic))
	if t == "" {
		return AgentGuide, true
	}
	sectionMap := map[string]string{
		"projects":     "## 1. Mental Model",
		"relations":    "## 1. Mental Model",
		"workflow":     "## 2. Recommended Agent Session Loop",
		"user-tasks":   "## 3. Handling `for: user` Tasks & Decisions",
		"needs-update": "## 4. Handling `needs_update` Staleness",
		"atomicity":    "## 5. Atomicity Best Practices",
		"json":         "## 6. JSON Envelope & Exit Codes",
		"mcp":          "## 7. MCP Server Mode",
		"replies":      "## 8. Keeping Replies Small",
		"blocking":     "## 9. Inherited Blocks & `ptm_why_blocked`",
		"deferring":    "## 10. Deferring Work & Partial Decisions",
		"replanning":   "## 11. Replanning Many Tasks",
	}
	header, ok := sectionMap[t]
	if !ok {
		return "", false
	}
	idx := strings.Index(AgentGuide, header)
	if idx < 0 {
		return AgentGuide, true
	}
	rest := AgentGuide[idx:]
	if next := strings.Index(rest[len(header):], "\n## "); next >= 0 {
		rest = rest[:len(header)+next]
	}
	return strings.TrimSpace(rest), true
}
