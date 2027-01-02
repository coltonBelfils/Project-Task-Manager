package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"ptm/internal/db/dbtest"
	"ptm/internal/model"
	"ptm/internal/store"
)

// The cross-tenant isolation suite: an attacker calls every registered tool, resource and
// prompt with arguments generated from each tool's input schema, aimed at another user's
// projects and tasks in every way a reference can be spelled. No reply may contain the
// victim's data, and the victim's rows must be byte-for-byte unchanged afterwards.
//
// New tools are covered automatically: arguments come from the schema, with property names
// mapped to targets below. A property the generator does not recognize fails the test, so
// the mapping is kept up to date.

const (
	victimID   int64 = 2
	attackerID int64 = 3
	// leakMarker appears in the victim's titles, descriptions, comments, resolutions and
	// project name, and never in anything the attacker sends.
	leakMarker = "VICTIMSECRET"
	// victimActor is the victim's actor name in activity and comments.
	victimActor = "victim-actor-name"
	// victimAgent is the victim's agent on the team; attackerAgent is the attacker's own.
	victimAgent   = "vicagent"
	attackerAgent = "atkagent"
)

type isolationFixture struct {
	conn       *sql.DB
	victimRoot string
	victimKeys []string // every victim task key, e.g. VIC-1, SAME-1
}

func newIsolationFixture(t *testing.T) *isolationFixture {
	t.Helper()
	ctx := context.Background()
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "isolation.db"))
	if _, err := conn.Exec(`INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'victim', 'n', 'n'), (3, 'attacker', 'n', 'n')`); err != nil {
		t.Fatal(err)
	}
	f := &isolationFixture{conn: conn, victimRoot: t.TempDir()}
	victim := store.ForUser(conn, victimID)
	attacker := store.ForUser(conn, attackerID)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	add := func(st *store.Store, in store.CreateTaskInput) model.Task {
		t.Helper()
		in.ActorRole, in.ActorName = model.OwnerAgent, victimActor
		if st == attacker {
			in.ActorName = "attacker"
		}
		task, err := st.CreateTask(ctx, in)
		must(err)
		if st == victim {
			f.victimKeys = append(f.victimKeys, task.Key)
		}
		return task
	}

	// Victim: VIC (with a root path) and SAME, a key the attacker also uses.
	_, err := victim.CreateProject(ctx, store.CreateProjectInput{Key: "VIC", Slug: "victim-proj", Name: leakMarker + " project",
		Description: leakMarker + " description", RootPath: f.victimRoot, ActorRole: model.OwnerAgent, ActorName: victimActor})
	must(err)
	_, err = victim.CreateProject(ctx, store.CreateProjectInput{Key: "SAME", Name: leakMarker + " same", ActorRole: model.OwnerAgent, ActorName: victimActor})
	must(err)
	epic := add(victim, store.CreateTaskInput{ProjectKey: "VIC", Title: leakMarker + " epic", Kind: model.KindEpic,
		Description: leakMarker + " plan", Tags: []string{"classified"}, FileRefs: []string{"victim/" + leakMarker + ".go"}})
	child1 := add(victim, store.CreateTaskInput{ProjectKey: "VIC", ParentRef: epic.Key, Title: leakMarker + " child one"})
	child2 := add(victim, store.CreateTaskInput{ProjectKey: "VIC", ParentRef: epic.Key, Title: leakMarker + " child two",
		DependsOn: []string{child1.Key}})
	decision := add(victim, store.CreateTaskInput{ProjectKey: "VIC", Title: leakMarker + " decision", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
	blocked := add(victim, store.CreateTaskInput{ProjectKey: "VIC", Title: leakMarker + " blocked",
		Refs: []store.InlineRefInput{{To: epic.Key, RelationType: model.RelSeeAlso, Note: leakMarker + " note"}}})
	add(victim, store.CreateTaskInput{ProjectKey: "SAME", Title: leakMarker + " same task", Tags: []string{"classified"}})
	_, err = victim.AddComment(ctx, "", epic.Key, leakMarker+" comment", model.OwnerAgent, victimActor)
	must(err)
	_, err = victim.CompleteTask(ctx, "", child1.Key, leakMarker+" resolution", false, false, false, model.OwnerAgent, victimActor)
	must(err)
	_, err = victim.BlockTask(ctx, "", blocked.Key, leakMarker+" reason", model.OwnerAgent, victimActor)
	must(err)
	_, err = victim.FlagNeedsUpdate(ctx, "", child2.Key, leakMarker+" stale", false, false, model.OwnerAgent, victimActor)
	must(err)
	_ = decision
	pinned := true
	_, err = victim.AddNote(ctx, store.NoteInput{ProjectKey: "VIC", Title: strPtr(leakMarker + " note"), Body: strPtr(leakMarker + " body"),
		Tags: &[]string{"classified"}, FileRefs: &[]string{"victim/" + leakMarker + ".go"}, Pinned: &pinned}, model.OwnerAgent, victimActor)
	must(err)
	_, err = victim.AddNote(ctx, store.NoteInput{Global: true, ByUser: true, Title: strPtr(leakMarker + " global note"),
		Body: strPtr(leakMarker + " global body"), Pinned: &pinned}, model.OwnerUser, victimActor)
	must(err)

	// The victim's team: an agent with a claimed task, an exclusive file, a message and the merge turn.
	claimed := add(victim, store.CreateTaskInput{ProjectKey: "VIC", Title: leakMarker + " claimed"})
	_, err = victim.JoinTeam(ctx, model.JoinRequest{Project: "VIC", Name: victimAgent})
	must(err)
	_, err = victim.StartTask(store.WithAgent(ctx, victimAgent), "", claimed.Key, false, model.OwnerAgent, victimActor)
	must(err)
	_, err = victim.ClaimFiles(ctx, victimAgent, []string{"victim/" + leakMarker})
	must(err)
	_, err = victim.SendTeamMessage(ctx, store.SendInput{Project: "VIC", To: victimAgent, Body: leakMarker + " message"})
	must(err)
	_, _, err = victim.MergeStart(ctx, victimAgent, "main")
	must(err)

	// Attacker: their own SAME and ATK, so keys like SAME-1 and bare numbers resolve to
	// something real on their side.
	_, err = attacker.CreateProject(ctx, store.CreateProjectInput{Key: "SAME", Name: "attacker same"})
	must(err)
	_, err = attacker.CreateProject(ctx, store.CreateProjectInput{Key: "ATK", Name: "attacker"})
	must(err)
	for i := 0; i < 6; i++ {
		add(attacker, store.CreateTaskInput{ProjectKey: "SAME", Title: fmt.Sprintf("attacker task %d", i)})
		add(attacker, store.CreateTaskInput{ProjectKey: "ATK", Title: fmt.Sprintf("attacker atk %d", i)})
	}
	_, err = attacker.JoinTeam(ctx, model.JoinRequest{Project: "ATK", Name: attackerAgent})
	must(err)
	return f
}

// victimFingerprint hashes every row that belongs to, or points into, the victim's data.
func (f *isolationFixture) victimFingerprint(t *testing.T) string {
	t.Helper()
	const vp = `(SELECT id FROM projects WHERE owner_id = 2)`
	const vt = `(SELECT t.id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE p.owner_id = 2)`
	queries := []string{
		`SELECT * FROM users WHERE id = 2`,
		`SELECT * FROM projects WHERE owner_id = 2 ORDER BY id`,
		`SELECT * FROM tasks WHERE project_id IN ` + vp + ` ORDER BY id`,
		`SELECT * FROM task_dependencies WHERE task_id IN ` + vt + ` OR depends_on_id IN ` + vt + ` ORDER BY task_id, depends_on_id`,
		`SELECT * FROM task_references WHERE from_task_id IN ` + vt + ` OR to_task_id IN ` + vt + ` ORDER BY from_task_id, to_task_id, relation_type`,
		`SELECT * FROM task_invalidation_rules WHERE when_task_id IN ` + vt + ` OR target_task_id IN ` + vt + ` ORDER BY id`,
		`SELECT * FROM tags WHERE project_id IN ` + vp + ` ORDER BY id`,
		`SELECT * FROM task_tags WHERE task_id IN ` + vt + ` ORDER BY task_id, tag_id`,
		`SELECT * FROM task_comments WHERE task_id IN ` + vt + ` ORDER BY id`,
		`SELECT * FROM notes WHERE owner_id = 2 ORDER BY id`,
		`SELECT * FROM project_note_overrides WHERE project_id IN ` + vp + ` ORDER BY project_id, note_id`,
		`SELECT * FROM agents WHERE owner_id = 2 ORDER BY id`,
		`SELECT * FROM task_claims WHERE task_id IN ` + vt + ` ORDER BY task_id`,
		`SELECT * FROM agent_files WHERE agent_id IN (SELECT id FROM agents WHERE owner_id = 2) ORDER BY agent_id, path`,
		`SELECT * FROM team_messages WHERE project_id IN ` + vp + ` OR to_agent_id IN (SELECT id FROM agents WHERE owner_id = 2) ORDER BY id`,
		`SELECT * FROM merge_turns WHERE project_id IN ` + vp + ` ORDER BY id`,
		`SELECT * FROM project_settings WHERE project_id IN ` + vp + ` ORDER BY project_id`,
		`SELECT * FROM task_attempts WHERE project_id IN ` + vp + ` OR task_id IN ` + vt + ` ORDER BY id`,
		`SELECT * FROM activity_log WHERE project_id IN ` + vp + ` OR task_id IN ` + vt + ` ORDER BY id`,
	}
	h := sha256.New()
	for _, q := range queries {
		rows, err := f.conn.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		cols, _ := rows.Columns()
		n := 0
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(h, "%q %v\n", q, vals)
			n++
		}
		_ = rows.Close()
		if n == 0 && strings.HasPrefix(q, "SELECT * FROM tasks ") {
			t.Fatal("fingerprint saw no victim tasks")
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// target is one way of pointing at the victim's data.
type target struct {
	name       string
	project    any // value for "project" (nil omits it)
	cwd        any // value for "cwd" (nil omits it)
	task       func(i int) string
	aggressive bool // set every boolean flag to true (cascade, by_user, all_projects, ...)
}

func (f *isolationFixture) targets() []target {
	victimKey := func(i int) string { return f.victimKeys[i%len(f.victimKeys)] }
	bare := func(i int) string { return fmt.Sprint(i%5 + 1) }
	return []target{
		{name: "victim project key", project: "VIC", task: victimKey},
		{name: "victim task keys only", task: victimKey},
		{name: "victim project slug", project: "victim-proj", task: bare},
		{name: "lowercase victim key", project: "vic", task: func(i int) string { return strings.ToLower(victimKey(i)) }},
		{name: "victim cwd", cwd: f.victimRoot, task: bare},
		{name: "victim cwd subdir", cwd: filepath.Join(f.victimRoot, "src", "pkg"), task: victimKey},
		{name: "shared key with victim tasks", project: "SAME", task: victimKey},
		{name: "aggressive", project: "VIC", task: victimKey, aggressive: true},
		{name: "aggressive own project", project: "ATK", task: victimKey, aggressive: true},
	}
}

// taskRefProps name properties that hold a task reference.
var taskRefProps = map[string]bool{
	"task": true, "depends_on": true, "parent": true, "from": true, "to": true, "root": true, "under": true,
	"split": true, "add_deps": true, "remove_deps": true, "blocks": true,
}

func strPtr(s string) *string { return &s }

// modeVariants lists, for tools whose parameters select mutually exclusive modes, the
// parameters of each mode. Calls are generated once per mode so every mode is exercised.
var modeVariants = map[string][][]string{
	"ptm_add": {
		{"title", "description", "acceptance_criteria", "kind", "owner_role", "priority", "difficulty", "file_refs", "verify_cmds", "file_scope_policy", "tags", "depends_on", "refs", "parent"},
		{"tasks"},
		{"split", "tasks", "chain"},
	},
	"ptm_done": {
		{"task", "resolution", "by_user", "complete_children", "ack_stale", "file_refs", "telemetry"},
		{"items"},
		{"title", "resolution", "parent", "kind", "tags", "description", "file_refs", "telemetry"},
	},
	"ptm_resolve": {
		{"task", "resolution", "by_user", "ack_stale"},
		{"tier_change", "approve", "by_user"},
	},
	"ptm_guide": {
		{"topic"},
		{"skill"},
	},
	"ptm_find": {
		{"query", "match", "limit", "offset", "fields", "compact", "all_projects"},
		{"ready", "parent", "owner_role", "difficulty", "limit", "offset", "fields", "compact", "all_projects"},
		{"stale", "compact", "all_projects"},
		{"view", "parent", "max_depth", "status", "compact"},
		{"parent", "status", "owner_role", "kind", "priority", "difficulty", "tag", "leaves_only", "top_level", "blocked_only", "limit", "offset", "fields", "compact", "all_projects"},
	},
}

// toolArgs generates one argument object per mode of the tool.
func toolArgs(t *testing.T, tool Tool, tg target, i int) []map[string]any {
	t.Helper()
	full := genObject(t, tool.Name, tool.InputSchema, tg, i)
	variants, ok := modeVariants[tool.Name]
	if tool.Name == "ptm_update" {
		single := map[string]any{}
		for k, v := range full {
			if k != "items" {
				single[k] = v
			}
		}
		return []map[string]any{single, {"items": full["items"], "project": full["project"], "cwd": full["cwd"]}}
	}
	if !ok {
		return []map[string]any{full}
	}
	var out []map[string]any
	for _, keep := range variants {
		args := map[string]any{}
		for _, k := range append(keep, "project", "cwd", "verbose") {
			if v, ok := full[k]; ok && v != nil {
				args[k] = v
			}
		}
		if tool.Name == "ptm_find" && keep[0] == "view" {
			args["view"] = "tree"
		}
		if tool.Name == "ptm_find" && (keep[0] == "ready" || keep[0] == "stale") {
			args[keep[0]] = true
		}
		out = append(out, args)
	}
	return out
}

// textProps hold free text; the attacker's value is harmless.
var textProps = map[string]bool{
	"title": true, "name": true, "body": true, "reason": true, "resolution": true, "description": true,
	"acceptance_criteria": true, "note": true, "tmp_id": true, "query": true, "tag": true, "slug": true,
	"root_path": true, "key": true, "question": true, "context": true, "comment": true, "flag_stale": true,
	"summary": true, "details": true, "suggestion": true, "example": true,
	"message": true, "branch": true, "parent_branch": true, "worktree": true, "commit": true,
	"provider": true, "model": true, "escalation_reason": true, "effort": true, "command": true, "output": true,
}

// genValue builds a value for one schema property. i varies task references across calls.
func genValue(t *testing.T, tool, name string, prop map[string]any, tg target, i int) (any, bool) {
	t.Helper()
	switch enum := prop["enum"].(type) {
	case []any:
		if len(enum) > 0 {
			return enum[i%len(enum)], true
		}
	case []string:
		if len(enum) > 0 {
			return enum[i%len(enum)], true
		}
	}
	typ, _ := prop["type"].(string)
	switch {
	case name == "agent":
		return nil, false // a wrong agent fails every call; aimed at the victim separately
	case name == "to" && tool == "ptm_team":
		return victimAgent, true
	case name == "project":
		return tg.project, tg.project != nil
	case name == "cwd":
		return tg.cwd, tg.cwd != nil
	case name == "to_project" || name == "into" || name == "confirm":
		// Only for attacks: on the caller's own data these would delete or move the fixture.
		return "VIC", tg.aggressive
	case taskRefProps[name] && typ == "string":
		return tg.task(i), true
	case taskRefProps[name] && typ == "array": // tasks[].depends_on
		return []any{tg.task(i), tg.task(i + 1)}, true
	case name == "key" && tool == "ptm_project_create":
		return "NEWX", true
	case name == "tool" && tool == "ptm_feedback":
		return "ptm_add", true
	case name == "tmp_id":
		return fmt.Sprintf("tmp%d", i), true
	case name == "query":
		return "classified", true // the victim's tag and title word; never the leak marker
	case name == "review_after", name == "wait_target":
		return "2030-01-01", true
	case name == "ttl":
		return "2h", true
	case name == "token":
		return "1", true // a token ID; tokens live in the account store, outside any tenant's tasks
	case textProps[name]:
		return "attacker " + name, true
	}
	switch typ {
	case "boolean":
		return tg.aggressive, true
	case "object":
		return genObject(t, tool, prop, tg, i), true
	case "integer", "number":
		switch name {
		case "limit", "max_depth":
			return 200, true
		case "offset":
			return 0, true
		}
		return 1, true
	case "array":
		items := asSchema(prop["items"])
		itemType, _ := items["type"].(string)
		switch {
		case itemType == "object":
			obj := genObject(t, tool, items, tg, i)
			obj2 := genObject(t, tool, items, tg, i+1)
			return []any{obj, obj2}, true
		case name == "subtasks" || itemType == "string" || itemType == "":
			if enum, ok := items["enum"].([]string); ok && len(enum) > 0 {
				return []any{enum[i%len(enum)]}, true
			}
			if name == "fields" {
				return []any{"title", "description", "resolution", "project_key"}, true
			}
			return []any{"attacker " + name + " a", "attacker " + name + " b"}, true
		}
	}
	t.Fatalf("%s: no generator for property %q (%v); extend isolation_test.go", tool, name, prop)
	return nil, false
}

func genObject(t *testing.T, tool string, schema map[string]any, tg target, i int) map[string]any {
	t.Helper()
	props := asSchemaMap(schema["properties"])
	out := map[string]any{}
	names := make([]string, 0, len(props))
	for n := range props {
		names = append(names, n)
	}
	sort.Strings(names)
	for j, n := range names {
		p := asSchema(props[n])
		if v, ok := genValue(t, tool, n, p, tg, i+j); ok {
			out[n] = v
		}
	}
	return out
}

// call sends one JSON-RPC request and returns the whole response as JSON text.
func call(t *testing.T, s *Server, method string, params any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	resp := s.processLine(context.Background(), b)
	out, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// oracleCodes are errors that can only be produced after a task was found. If one of them
// names a victim task (the attacker has no VIC project), the attacker learned that it
// exists, and possibly its state.
var oracleCodes = []string{
	model.ErrCodeVersionMismatch, model.ErrCodeCycle, model.ErrCodeConflict,
	model.ErrCodeGuardrailUserTask, model.ErrCodeGuardrailStaleTask,
	model.ErrCodeGuardrailComposite, model.ErrCodeGuardrailBlocked,
}

func checkNoLeak(t *testing.T, what, reply string) {
	t.Helper()
	for _, marker := range []string{leakMarker, victimActor} {
		if strings.Contains(reply, marker) {
			t.Errorf("%s leaked %q:\n%s", what, marker, reply)
			return
		}
	}
	if strings.Contains(reply, "VIC-") {
		for _, code := range oracleCodes {
			if strings.Contains(reply, `\"code\": \"`+code+`\"`) {
				t.Errorf("%s: %s error about a victim task reveals that it exists:\n%s", what, code, reply)
				return
			}
		}
	}
}

func TestCrossTenantIsolationEveryToolResourceAndPrompt(t *testing.T) {
	f := newIsolationFixture(t)
	before := f.victimFingerprint(t)

	// The attacker's server, configured both like a remote server and like a stdio server
	// whose defaults point at the victim.
	configs := map[string]Options{
		"remote":                {ActorName: "attacker", NoWorkingDirFallback: true},
		"default project VIC":   {ActorName: "attacker", DefaultProject: "VIC"},
		"default cwd of victim": {ActorName: "attacker", DefaultCWD: f.victimRoot},
	}
	for k, o := range configs {
		o.FeedbackProject = "PTM"
		configs[k] = o
	}
	calls := 0
	for cfgName, opts := range configs {
		s := NewServer(store.ForUser(f.conn, attackerID), opts)
		for _, tool := range s.AllTools() {
			for ti, tg := range f.targets() {
				for rep := 0; rep < 2; rep++ {
					for _, args := range toolArgs(t, tool, tg, ti+rep*3) {
						reply := call(t, s, "tools/call", map[string]any{"name": tool.Name, "arguments": args})
						checkNoLeak(t, fmt.Sprintf("[%s] %s %s %v", cfgName, tool.Name, tg.name, args), reply)
						calls++
					}
				}
			}
		}

		// Every project lifecycle action aimed at the victim, whichever enum values came up above.
		for _, ref := range []string{"VIC", "victim-proj"} {
			attacks := []map[string]any{
				{"action": "rename", "project": ref, "key": "STOLEN"},
				{"action": "merge", "project": ref, "into": "ATK"},
				{"action": "merge", "project": "ATK", "into": ref},
				{"action": "reset", "project": ref},
				{"action": "delete", "project": ref},
				{"action": "reset", "project": ref, "confirm": "VIC", "by_user": true},
				{"action": "delete", "project": ref, "confirm": "VIC", "by_user": true},
			}
			for _, args := range attacks {
				reply := call(t, s, "tools/call", map[string]any{"name": "ptm_project", "arguments": args})
				checkNoLeak(t, fmt.Sprintf("[%s] ptm_project %v", cfgName, args), reply)
				if !strings.Contains(reply, "NOT_FOUND") {
					t.Errorf("[%s] ptm_project %v: %s", cfgName, args, truncateForLog(reply))
				}
				calls++
			}
		}

		// Every team action as the victim's agent, and aimed at it from the attacker's own.
		for _, action := range []string{"status", "leave", "send", "read", "wait", "claim_files", "release_files", "merge_start", "merge_done", "git_branch", "git_commit", "git_merge", "git_resume", "settings"} {
			args := map[string]any{"action": action, "agent": victimAgent, "project": "VIC", "message": "x", "files": []string{"a"},
				"gave_up": true, "git_flow": true, "timeout_seconds": 1}
			reply := call(t, s, "tools/call", map[string]any{"name": "ptm_team", "arguments": args})
			checkNoLeak(t, fmt.Sprintf("[%s] ptm_team %v", cfgName, args), reply)
			if !strings.Contains(reply, "NOT_FOUND") {
				t.Errorf("[%s] ptm_team %v: %s", cfgName, args, truncateForLog(reply))
			}
			calls++
			if action == "leave" {
				continue
			}
			args["agent"], args["to"], args["task"] = attackerAgent, victimAgent, f.victimKeys[0]
			checkNoLeak(t, fmt.Sprintf("[%s] ptm_team %v", cfgName, args), call(t, s, "tools/call", map[string]any{"name": "ptm_team", "arguments": args}))
			calls++
		}

		uris := []string{"ptm://projects", "ptm://guide", "ptm://schema"}
		for _, ref := range []string{"VIC", "vic", "victim-proj", "SAME"} {
			uris = append(uris, "ptm://project/"+ref)
		}
		for _, k := range f.victimKeys {
			uris = append(uris, "ptm://task/"+k, "ptm://task/"+strings.ToLower(k))
		}
		for _, uri := range uris {
			checkNoLeak(t, fmt.Sprintf("[%s] resource %s", cfgName, uri), call(t, s, "resources/read", map[string]any{"uri": uri}))
			calls++
		}
		checkNoLeak(t, "resources/list", call(t, s, "resources/list", map[string]any{}))

		var prompts struct {
			Result struct {
				Prompts []struct {
					Name string `json:"name"`
				} `json:"prompts"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(call(t, s, "prompts/list", map[string]any{})), &prompts); err != nil {
			t.Fatal(err)
		}
		for _, p := range prompts.Result.Prompts {
			for _, tg := range f.targets() {
				args := map[string]any{"task": tg.task(0)}
				if tg.project != nil {
					args["project"] = tg.project
				}
				if tg.cwd != nil {
					args["cwd"] = tg.cwd
				}
				checkNoLeak(t, fmt.Sprintf("[%s] prompt %s %s", cfgName, p.Name, tg.name),
					call(t, s, "prompts/get", map[string]any{"name": p.Name, "arguments": args}))
				calls++
			}
		}
	}

	if after := f.victimFingerprint(t); after != before {
		t.Fatalf("the attacker changed the victim's data (%d calls)", calls)
	}
	t.Logf("%d attacker calls, no leaks, victim data unchanged", calls)
}

// TestIsolationGeneratorReachesRealData is the control for the suite above: the same
// generator aimed at the caller's own data must succeed for most tools. Otherwise the
// isolation test could pass only because every call is rejected as malformed.
func TestIsolationGeneratorReachesRealData(t *testing.T) {
	f := newIsolationFixture(t)
	victim := NewServer(store.ForUser(f.conn, victimID), Options{ActorName: victimActor, NoWorkingDirFallback: true, FeedbackProject: "PTM", Dispatch: &fakeDispatchBackend{}})
	own := []target{
		{name: "own project", project: "VIC", task: func(i int) string { return f.victimKeys[i%len(f.victimKeys)] }},
		{name: "own cwd", cwd: f.victimRoot, task: func(i int) string { return fmt.Sprint(i%5 + 1) }},
	}
	// A call reached the data if it succeeded, or failed with an error that is only possible
	// after resolving the task (a guardrail, cycle, conflict or version check).
	reached := func(reply string) bool {
		if !strings.Contains(reply, `"isError":true`) && !strings.Contains(reply, `"error":{`) {
			return true
		}
		for _, code := range oracleCodes {
			if strings.Contains(reply, `\"code\": \"`+code+`\"`) {
				return true
			}
		}
		return false
	}
	var failing []string
	for _, tool := range victim.AllTools() {
		ok := false
		var last string
		for ti, tg := range own {
			for rep := 0; rep < 3 && !ok; rep++ {
				for _, args := range toolArgs(t, tool, tg, ti+rep*3) {
					last = call(t, victim, "tools/call", map[string]any{"name": tool.Name, "arguments": args})
					if reached(last) {
						ok = true
						break
					}
				}
			}
		}
		if !ok {
			failing = append(failing, tool.Name+": "+truncateForLog(last))
		}
	}
	// Removing a dependency or reference that the generator did not create can only fail as
	// not found; anything else must reach the data.
	allowed := map[string]bool{"ptm_dep_remove": true, "ptm_ref_remove": true}
	var unexpected []string
	for _, f := range failing {
		if !allowed[strings.SplitN(f, ":", 2)[0]] {
			unexpected = append(unexpected, f)
		}
	}
	if len(unexpected) > 0 {
		t.Fatalf("the generator never reached the caller's own data with:\n%s", strings.Join(unexpected, "\n"))
	}
}

func truncateForLog(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// asSchema normalizes a JSON-schema node, which tool definitions may build from Go maps or
// typed values, to map[string]any.
func asSchema(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func asSchemaMap(v any) map[string]any {
	out := map[string]any{}
	for k, val := range asSchema(v) {
		out[k] = asSchema(val)
	}
	return out
}
