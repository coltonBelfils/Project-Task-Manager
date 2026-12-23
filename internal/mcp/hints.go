package mcp

import "regexp"

// The store writes its hints for the CLI. MCP clients may have no ptm command at all, so
// mcpHint rewrites the commands and flags in a hint as tool calls. Rules run in order.
var hintRules = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile("`ptm project archive \\S+ --unarchive` \\(MCP: (ptm_project \\{[^}]*\\})\\)"), "$1"},
	{regexp.MustCompile("`ptm project list`"), `ptm_project {action: "list"}`},
	{regexp.MustCompile("`ptm project create`"), `ptm_project {action: "create", key, name}`},
	{regexp.MustCompile("`ptm project update (\\S+) --path \"\"`"), `ptm_project {action: "update", project: "$1", root_path: ""}`},
	{regexp.MustCompile("`ptm list` or `ptm search`"), "ptm_find"},
	{regexp.MustCompile("`ptm dep rm (\\S+) --on (\\S+)`"), `ptm_update {task: "$1", remove_deps: ["$2"]}`},
	{regexp.MustCompile("`ptm dep rm`"), "ptm_update {task, remove_deps}"},
	{regexp.MustCompile("`ptm update (\\S+) --review-after [^`]*`"), `ptm_update {task: "$1", review_after: "YYYY-MM-DD"}`},
	{regexp.MustCompile("`ptm update (\\S+) --clear-update`"), `ptm_update {task: "$1", clear_stale: true}`},
	{regexp.MustCompile("`ptm update (\\S+) --desc [^`]*`"), `ptm_update {task: "$1", description}`},
	{regexp.MustCompile("`ptm update (\\S+) --resolution [^`]*`"), `ptm_update {task: "$1", resolution}`},
	{regexp.MustCompile("`ptm block (\\S+) [^`]*`"), `ptm_update {task: "$1", action: "block", reason, review_after}`},
	{regexp.MustCompile("`ptm (unblock|reopen) (\\S+)`"), `ptm_update {task: "$2", action: "$1"}`},
	{regexp.MustCompile("`ptm release (\\S+)`"), `ptm_update {task: "$1", action: "release"}`},
	{regexp.MustCompile("`ptm unblock`"), `ptm_update {task, action: "unblock"}`},
	{regexp.MustCompile("`ptm split (\\S+) [^`]*`"), `ptm_add {split: "$1", tasks}`},
	{regexp.MustCompile("`ptm move`"), "ptm_update {task, parent}"},
	{regexp.MustCompile("`ptm why-blocked [^`]*`"), `ptm_show {task, detail: "full"}`},
	{regexp.MustCompile("`ptm context (\\S+)`"), `ptm_show {task: "$1", detail: "full"}`},
	{regexp.MustCompile("`ptm ready --under (\\S+)` or `ptm tree \\S+`"), `ptm_find {ready: true, parent: "$1"}`},
	{regexp.MustCompile("`ptm resolve (\\S+) [^`]*`"), `ptm_resolve {task: "$1", resolution, by_user: true}`},
	{regexp.MustCompile("`ptm flag-update (\\S+) [^`]*`"), `ptm_update {task: "$1", flag_stale: "what changed"}`},
	// An agent must not be told to act as the user.
	{regexp.MustCompile(`; they can run the command with --actor user`), "; only they can do this"},
	{regexp.MustCompile(` or pass --actor user`), "; only they can change it"},
	{regexp.MustCompile(` \(--actor user\)`), ""},
	{regexp.MustCompile(`--force \(force: true\)`), "force: true"},
	{regexp.MustCompile(`--cascade\b`), "cascade: true"},
	{regexp.MustCompile(`--ack-stale\b`), "ack_stale: true"},
	{regexp.MustCompile(`--complete-children\b`), "complete_children: true"},
	{regexp.MustCompile(`--depends-on\b`), "depends_on"},
	{regexp.MustCompile(`multiple --into "\.\.\." flags`), "at least two tasks"},
	{regexp.MustCompile(`--reason "\.\.\."`), `flag_stale: "..."`},
	{regexp.MustCompile(`--key, --slug, or --path`), "key, slug or root_path"},
}

func mcpHint(hint string) string {
	for _, r := range hintRules {
		hint = r.re.ReplaceAllString(hint, r.with)
	}
	return hint
}
