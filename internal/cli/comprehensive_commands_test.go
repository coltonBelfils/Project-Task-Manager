package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestComprehensiveProjectCommands(t *testing.T) {
	env := newCLITestEnv(t)

	// Empty project list (human, --quiet, --json).
	out := env.mustRun("project", "list")
	if !strings.Contains(out, "No projects found") {
		t.Fatalf("expected empty project message, got %q", out)
	}
	if qOut := env.mustRun("--quiet", "proj", "ls"); strings.TrimSpace(qOut) != "" {
		t.Fatalf("expected empty quiet project list, got %q", qOut)
	}
	lsEnv := env.mustJSON("project", "list")
	var emptyProjs []model.ProjectSummary
	if err := json.Unmarshal(lsEnv.Data, &emptyProjs); err != nil || len(emptyProjs) != 0 {
		t.Fatalf("expected empty JSON project list, got %s (err=%v)", string(lsEnv.Data), err)
	}

	// Missing --key, invalid key, invalid --actor.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "NoKey")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "BadKey", "--key", "1")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "--actor", "invalid", "project", "create", "BadActor", "--key", "BAD")

	// Create projects across human, --quiet, and --json modes using -k and --key + alias `proj`.
	projDirA := t.TempDir()
	humanCreate := env.mustRun("project", "create", "Alpha App", "-k", "ALP", "--slug", "alpha-app", "--desc", "Alpha desc", "--path", projDirA)
	if !strings.Contains(humanCreate, "Created project ALP (Alpha App)") || !strings.Contains(humanCreate, "at ") {
		t.Fatalf("unexpected human project create output: %q", humanCreate)
	}

	quietCreate := env.mustRun("--quiet", "proj", "create", "Beta App", "--key", "BET")
	if strings.TrimSpace(quietCreate) != "BET" {
		t.Fatalf("expected quiet key BET, got %q", quietCreate)
	}

	jsonCreate := env.mustJSON("project", "create", "Gamma App", "--key", "GAM")
	var gam model.Project
	if err := json.Unmarshal(jsonCreate.Data, &gam); err != nil || gam.Key != "GAM" || gam.Slug != "gamma-app" {
		t.Fatalf("unexpected created GAM project: %s (err=%v)", string(jsonCreate.Data), err)
	}

	// Duplicate key / duplicate slug -> ExitConflict (4).
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "create", "Dup Key", "--key", "ALP")
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "create", "Dup Slug", "--key", "DUP", "--slug", "alpha-app")

	// project show: explicit key, slug, CWD auto-detect, -p, not found, human, --quiet, --json.
	showHuman := env.mustRun("project", "show", "ALP")
	if !strings.Contains(showHuman, "ALP") || !strings.Contains(showHuman, "Alpha App") || !strings.Contains(showHuman, "path:") {
		t.Fatalf("unexpected project show output: %q", showHuman)
	}
	showSlug := env.mustJSON("project", "show", "alpha-app")
	var sum model.ProjectSummary
	if err := json.Unmarshal(showSlug.Data, &sum); err != nil || sum.Key != "ALP" {
		t.Fatalf("project show by slug failed: %s (err=%v)", string(showSlug.Data), err)
	}
	showQuiet := env.mustRun("--quiet", "project", "show", "ALP")
	if strings.TrimSpace(showQuiet) != "ALP" {
		t.Fatalf("unexpected quiet project show: %q", showQuiet)
	}

	// CWD auto-detection for `project show` with no argument.
	origWD, _ := os.Getwd()
	if err := os.Chdir(projDirA); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	showCWD := env.mustJSON("project", "show")
	if err := json.Unmarshal(showCWD.Data, &sum); err != nil || sum.Key != "ALP" {
		t.Fatalf("project show via cwd failed: %s", string(showCWD.Data))
	}
	if err := os.Chdir(origWD); err != nil {
		t.Fatal(err)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "show")
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "project", "show", "NOPE")

	// project update: verify --name (shadowing fix!), --slug, --desc, --path, --path "" clear, human/--quiet/--json, conflicts.
	projDirB := t.TempDir()
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "update", "BET", "--path", projDirA)
	updJSON := env.mustJSON("--actor", "user", "--actor-name", "tester", "project", "update", "BET", "--name", "Beta Renamed", "--slug", "beta-renamed", "--desc", "Updated beta", "--path", projDirB)
	var bet model.Project
	if err := json.Unmarshal(updJSON.Data, &bet); err != nil {
		t.Fatal(err)
	}
	if bet.Name != "Beta Renamed" || bet.Slug != "beta-renamed" || bet.Description != "Updated beta" || bet.RootPath == "" {
		t.Fatalf("project update fields did not persist properly: %+v", bet)
	}

	updHuman := env.mustRun("project", "update", "BET", "--name", "Beta Human", "--path", "")
	if !strings.Contains(updHuman, "Updated project BET (Beta Human)") {
		t.Fatalf("unexpected human project update output: %q", updHuman)
	}
	updQuiet := env.mustRun("--quiet", "project", "update", "BET", "--desc", "Quiet desc")
	if strings.TrimSpace(updQuiet) != "BET" {
		t.Fatalf("unexpected quiet project update: %q", updQuiet)
	}
	checkBet := env.mustJSON("project", "show", "BET")
	var betSum model.ProjectSummary
	_ = json.Unmarshal(checkBet.Data, &betSum)
	if betSum.RootPath != "" || betSum.Name != "Beta Human" {
		t.Fatalf("expected cleared path and updated name, got %+v", betSum)
	}

	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "update", "BET", "--slug", "alpha-app")
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "project", "update", "MISSING", "--name", "X")

	// project archive & --unarchive + project list --archived.
	archHuman := env.mustRun("project", "archive", "GAM")
	if !strings.Contains(archHuman, "Project GAM archived=true") {
		t.Fatalf("unexpected human archive output: %q", archHuman)
	}
	listActive := env.mustJSON("project", "list")
	if strings.Contains(string(listActive.Data), `"GAM"`) {
		t.Fatalf("archived project GAM should not appear in active list: %s", string(listActive.Data))
	}
	listArchived := env.mustJSON("proj", "ls", "--archived")
	if !strings.Contains(string(listArchived.Data), `"GAM"`) {
		t.Fatalf("archived project GAM should appear with --archived: %s", string(listArchived.Data))
	}
	humanArchived := env.mustRun("project", "list", "--archived")
	if !strings.Contains(humanArchived, "[ARCHIVED]") {
		t.Fatalf("expected [ARCHIVED] badge in human list: %q", humanArchived)
	}
	unarchQuiet := env.mustRun("--quiet", "project", "archive", "GAM", "--unarchive")
	if strings.TrimSpace(unarchQuiet) != "GAM" {
		t.Fatalf("unexpected quiet unarchive: %q", unarchQuiet)
	}
	unarchJSON := env.mustJSON("project", "show", "GAM")
	var gamSum model.ProjectSummary
	_ = json.Unmarshal(unarchJSON.Data, &gamSum)
	if gamSum.Archived {
		t.Fatalf("expected GAM archived=false after --unarchive")
	}

	env.assertDBIntegrity(t)
}

func TestComprehensiveTaskCRUDAndHierarchyCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Alpha", "--key", "ALP")
	env.mustJSON("project", "create", "Beta", "--key", "BET")

	// add: all 6 kinds, both owners, priorities 0-3, all 5 difficulties, repeated & comma --files/--tag, --desc, --accept, --parent, --depends-on.
	for _, kind := range model.ValidKinds {
		e := env.mustJSON("-p", "ALP", "add", "Kind "+string(kind), "--kind", string(kind))
		tk := decodeTask(t, e.Data)
		if tk.Kind != kind {
			t.Fatalf("expected kind %s, got %s", kind, tk.Kind)
		}
	}
	for prio := 0; prio <= 3; prio++ {
		e := env.mustJSON("-p", "ALP", "add", "Prio task", "--priority", string(rune('0'+prio)))
		tk := decodeTask(t, e.Data)
		if int(tk.Priority) != prio {
			t.Fatalf("expected priority %d, got %d", prio, tk.Priority)
		}
	}
	for _, diff := range model.ValidDifficulties {
		e := env.mustJSON("-p", "ALP", "add", "Diff "+string(diff), "--difficulty", string(diff))
		tk := decodeTask(t, e.Data)
		if tk.Difficulty != diff {
			t.Fatalf("expected difficulty %s, got %s", diff, tk.Difficulty)
		}
	}

	// Human & quiet add + infer project from --parent without -p.
	addHuman := env.mustRun("-p", "ALP", "add", "Human task", "--for", "user", "--kind", "decision", "--desc", "Opt A vs B", "--accept", "User picks", "--files", "a.go", "--files", "b.go", "--files", "c.go", "--tag", "ui,api", "--tag", "core", "--depends-on", "ALP-1")
	if !strings.Contains(addHuman, "Created ALP-") || !strings.Contains(addHuman, "[USER]") {
		t.Fatalf("unexpected human add output: %q", addHuman)
	}
	addQuiet := env.mustRun("--quiet", "add", "Inferred child", "--parent", "ALP-1")
	childKey := strings.TrimSpace(addQuiet)
	if !strings.HasPrefix(childKey, "ALP-") {
		t.Fatalf("expected child key ALP-*, got %q", childKey)
	}

	// Cross-project dependency on add.
	crossBeta := decodeTask(t, env.mustJSON("-p", "BET", "add", "Beta cross dep", "--depends-on", childKey).Data)
	if len(crossBeta.BlockingDeps) != 1 || crossBeta.BlockingDeps[0].Key != childKey {
		t.Fatalf("expected cross-project dep on %s, got %+v", childKey, crossBeta.BlockingDeps)
	}

	// add validation errors.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "add", "No project")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALP", "add", "   ")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALP", "add", "Bad kind", "--kind", "bogus")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALP", "add", "Bad owner", "--for", "bot")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALP", "add", "Bad prio", "--priority", "9")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALP", "add", "Bad diff", "--difficulty", "nightmare")

	// show: canonical key, lowercase key, bare number with -p, human output, --json, not found.
	env.mustJSON("comment", childKey, "hello show")
	env.mustJSON("ref", "add", childKey, "ALP-2", "--type", "related", "--note", "ref note")
	showHuman := env.mustRun("-p", "ALP", "show", strings.TrimPrefix(childKey, "ALP-"))
	if !strings.Contains(showHuman, childKey) || !strings.Contains(showHuman, "Comments:") || !strings.Contains(showHuman, "References:") {
		t.Fatalf("unexpected human show output: %q", showHuman)
	}
	showLower := decodeTaskDetail(t, env.mustJSON("show", strings.ToLower(childKey)).Data)
	if showLower.Key != childKey {
		t.Fatalf("expected canonical %s, got %s", childKey, showLower.Key)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "show", "ALP-99999")

	// context: full dossier with ancestors, own & inherited deps (with resolution), unblocks, refs, comments.
	prereq := decodeTask(t, env.mustJSON("-p", "ALP", "add", "Resolved prereq", "--for", "user", "--kind", "decision", "--desc", "Choose X").Data)
	env.mustJSON("resolve", prereq.Key, "--by-user", "--resolution", "Chose X")
	parentCtx := decodeTask(t, env.mustJSON("-p", "ALP", "add", "Parent for context", "--depends-on", prereq.Key).Data)
	leafCtx := decodeTask(t, env.mustJSON("add", "Leaf for context", "--parent", parentCtx.Key, "--depends-on", childKey, "--files", "ctx.go", "--accept", "ctx test", "--desc", "Ctx desc").Data)
	downCtx := decodeTask(t, env.mustJSON("-p", "ALP", "add", "Downstream", "--depends-on", leafCtx.Key).Data)
	env.mustJSON("comment", leafCtx.Key, "context comment")
	env.mustJSON("ref", "add", leafCtx.Key, crossBeta.Key, "--type", "see_also", "--note", "cross ref")
	env.mustJSON("flag-update", leafCtx.Key, "--reason", "Check context warning")

	ctxHuman := env.mustRun("-p", "ALP", "context", strings.TrimPrefix(leafCtx.Key, "ALP-"))
	for _, want := range []string{"CONTEXT:", "Ancestors:", "Prerequisites:", "inherited via " + parentCtx.Key, "resolution: Chose X", "Completing this unblocks:", downCtx.Key, "References:", "Comments:", "WARNING NEEDS UPDATE"} {
		if !strings.Contains(ctxHuman, want) {
			t.Fatalf("human context output missing %q:\n%s", want, ctxHuman)
		}
	}
	ctxJSON := env.mustJSON("context", leafCtx.Key)
	var dossier model.ContextDossier
	if err := json.Unmarshal(ctxJSON.Data, &dossier); err != nil {
		t.Fatal(err)
	}
	if dossier.Task.Key != leafCtx.Key || len(dossier.Ancestors) != 1 || len(dossier.OwnDependencies) != 1 || len(dossier.InheritedDeps) != 1 || len(dossier.Unblocks) != 1 {
		t.Fatalf("unexpected context dossier structure: %+v", dossier)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "context", "ALP-99999")

	// tree: full project, subtree with root-id without -p, empty project, human & --json, not found.
	treeHuman := env.mustRun("-p", "ALP", "tree")
	if !strings.Contains(treeHuman, parentCtx.Key) || !strings.Contains(treeHuman, leafCtx.Key) {
		t.Fatalf("unexpected tree output: %q", treeHuman)
	}
	subTreeJSON := env.mustJSON("tree", parentCtx.Key)
	var nodes []*model.TaskNode
	if err := json.Unmarshal(subTreeJSON.Data, &nodes); err != nil || len(nodes) != 1 || nodes[0].Key != parentCtx.Key {
		t.Fatalf("unexpected subtree JSON: %s (err=%v)", string(subTreeJSON.Data), err)
	}
	env.mustJSON("project", "create", "EmptyProj", "--key", "EMP")
	if empOut := env.mustRun("-p", "EMP", "tree"); !strings.Contains(empOut, "(empty tree)") {
		t.Fatalf("expected (empty tree), got %q", empOut)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "tree", "ALP-99999")

	// update: every flag + --clear-update + --expected-version match & mismatch + user guardrail.
	updTask := decodeTask(t, env.mustJSON(
		"update", leafCtx.Key,
		"--title", "Renamed leaf",
		"--desc", "New desc",
		"--accept", "New accept",
		"--kind", "chore",
		"--for", "user",
		"--priority", "0",
		"--difficulty", "expert",
		"--files", "x.go", "--files", "y.go",
		"--tag", "t1,t2",
		"--clear-update",
		"--expected-version", "2", // flagged once -> v2
	).Data)
	if updTask.Title != "Renamed leaf" || updTask.Kind != model.KindChore || updTask.OwnerRole != model.OwnerUser || updTask.Priority != 0 || updTask.Difficulty != model.DifficultyExpert || updTask.NeedsUpdate || updTask.Version != 3 {
		t.Fatalf("update did not apply expected fields: %+v", updTask)
	}
	// Version mismatch -> ExitConflict (4) VERSION_MISMATCH.
	env.expectError(model.ExitConflict, model.ErrCodeVersionMismatch, "--json", "update", leafCtx.Key, "--title", "Stale write", "--expected-version", "1")
	// Agent cannot reassign user task to agent -> ExitGuardrail (5); --actor user succeeds; --resolution + --difficulty none.
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "update", leafCtx.Key, "--for", "agent")
	updHuman := env.mustRun("--actor", "user", "update", leafCtx.Key, "--for", "agent", "--difficulty", "none", "--resolution", "Manual note")
	if !strings.Contains(updHuman, "Updated "+leafCtx.Key) {
		t.Fatalf("unexpected human update output: %q", updHuman)
	}
	updQuiet := env.mustRun("--quiet", "update", leafCtx.Key, "--title", "Quiet title")
	if strings.TrimSpace(updQuiet) != leafCtx.Key {
		t.Fatalf("unexpected quiet update: %q", updQuiet)
	}

	// move: reparent, promote to top level (--parent none), cycle/self-parent (exit 4), cross-project (exit 2), missing --parent (exit 2).
	moveHuman := env.mustRun("move", leafCtx.Key, "--parent", "none")
	if !strings.Contains(moveHuman, "Moved "+leafCtx.Key+" to top level") {
		t.Fatalf("unexpected human move to top level: %q", moveHuman)
	}
	moveQuiet := env.mustRun("--quiet", "move", leafCtx.Key, "--parent", parentCtx.Key)
	if strings.TrimSpace(moveQuiet) != leafCtx.Key {
		t.Fatalf("unexpected quiet move: %q", moveQuiet)
	}
	moveJSON := decodeTask(t, env.mustJSON("move", leafCtx.Key, "--parent", "none").Data)
	if moveJSON.ParentKey != "" {
		t.Fatalf("expected top-level after move --parent none, got parent %q", moveJSON.ParentKey)
	}
	env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "move", leafCtx.Key, "--parent", leafCtx.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "move", leafCtx.Key, "--parent", crossBeta.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "move", leafCtx.Key)

	// split: unchained, chained (preserving commas in titles!), --for override, validation errors.
	splitParent := decodeTask(t, env.mustJSON("-p", "ALP", "add", "Split parent").Data)
	splitHuman := env.mustRun("split", splitParent.Key, "--into", "First, with comma", "--into", "Second step", "--chain", "--for", "agent")
	if !strings.Contains(splitHuman, "Split into 2 subtasks:") || !strings.Contains(splitHuman, "First, with comma") {
		t.Fatalf("unexpected human split output: %q", splitHuman)
	}
	splitQuiet := env.mustRun("--quiet", "split", splitParent.Key, "--into", "Third step", "--into", "Fourth step")
	if len(strings.Split(strings.TrimSpace(splitQuiet), "\n")) != 2 {
		t.Fatalf("expected 2 quiet keys from split, got %q", splitQuiet)
	}
	splitJSON := decodeTasks(t, env.mustJSON("split", splitParent.Key, "--into", "User step A", "--into", "User step B", "--for", "user").Data)
	if len(splitJSON) != 2 || splitJSON[0].OwnerRole != model.OwnerUser {
		t.Fatalf("expected 2 user subtasks from split, got %+v", splitJSON)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "split", splitParent.Key, "--into", "OnlyOne")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "split", splitParent.Key, "--into", "A", "--into", "B", "--for", "robot")
	cancelledParent := decodeTask(t, env.mustJSON("-p", "ALP", "add", "Cancelled split").Data)
	env.mustJSON("cancel", cancelledParent.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "split", cancelledParent.Key, "--into", "A", "--into", "B")

	env.assertDBIntegrity(t)
}

func TestComprehensiveLifecycleAndCommentCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Life", "--key", "LIF")

	addTask := func(args ...string) model.Task {
		t.Helper()
		return decodeTask(t, env.mustJSON(append([]string{"-p", "LIF", "add"}, args...)...).Data)
	}

	// Parent + children to test start bubbling, block dropping parent back to todo, unblock, done auto-complete.
	parent := addTask("Parent workflow")
	c1 := addTask("Child 1", "--parent", parent.Key)
	c2 := addTask("Child 2", "--parent", parent.Key)
	downstream := addTask("Downstream", "--depends-on", parent.Key)

	// start: human, --quiet, --json + guardrails (composite, blocked, stale, user, terminal).
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailComposite, "--json", "start", parent.Key)
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailBlocked, "--json", "start", downstream.Key)

	startHuman := env.mustRun("start", c1.Key)
	if !strings.Contains(startHuman, "Started "+c1.Key) {
		t.Fatalf("unexpected human start: %q", startHuman)
	}
	pDetail := decodeTaskDetail(t, env.mustJSON("show", parent.Key).Data)
	if pDetail.Status != model.StatusInProgress {
		t.Fatalf("expected parent to bubble to in_progress, got %s", pDetail.Status)
	}

	// block & unblock: blocking only in-progress child drops parent back to todo; unblock restores to todo; terminal blocked rejected.
	blockHuman := env.mustRun("block", c1.Key, "--reason", "Waiting on CI")
	if !strings.Contains(blockHuman, "Blocked "+c1.Key) {
		t.Fatalf("unexpected human block: %q", blockHuman)
	}
	pDetail = decodeTaskDetail(t, env.mustJSON("show", parent.Key).Data)
	if pDetail.Status != model.StatusTodo {
		t.Fatalf("expected parent to drop back to todo when c1 blocked, got %s", pDetail.Status)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "block", c1.Key) // missing --reason
	unblockHuman := env.mustRun("unblock", c1.Key)
	if !strings.Contains(unblockHuman, "Unblocked "+c1.Key) {
		t.Fatalf("unexpected human unblock: %q", unblockHuman)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "unblock", c1.Key) // not blocked anymore

	// quiet block/unblock + quiet start/done.
	if q := strings.TrimSpace(env.mustRun("--quiet", "block", c1.Key, "--reason", "q")); q != c1.Key {
		t.Fatalf("unexpected quiet block: %q", q)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "unblock", c1.Key)); q != c1.Key {
		t.Fatalf("unexpected quiet unblock: %q", q)
	}

	// release unblocked started task, then start --ack-stale on flagged task.
	env.mustJSON("release", c1.Key)
	env.mustJSON("flag-update", c1.Key, "--reason", "Check stale")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask, "--json", "start", c1.Key)
	startStale := decodeTask(t, env.mustJSON("start", c1.Key, "--ack-stale").Data)
	if startStale.Status != model.StatusInProgress {
		t.Fatalf("expected in_progress with --ack-stale, got %s", startStale.Status)
	}
	// done --ack-stale (human & quiet) + completing c2 auto-completes parent and unblocks downstream!
	doneC1 := env.mustRun("done", c1.Key, "--ack-stale", "--resolution", "C1 done")
	if !strings.Contains(doneC1, "Completed "+c1.Key) {
		t.Fatalf("unexpected human done: %q", doneC1)
	}
	// Already done rejected; cannot block terminal task.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "done", c1.Key, "--resolution", "again")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "block", c1.Key, "--reason", "nope")

	doneC2 := env.mustRun("done", c2.Key, "--resolution", "C2 done")
	if !strings.Contains(doneC2, "Auto-completed parents: "+parent.Key) || !strings.Contains(doneC2, "Newly unblocked: "+downstream.Key) {
		t.Fatalf("expected auto-complete and newly unblocked in done output: %q", doneC2)
	}

	// --complete-children with agent vs user child guardrail.
	comp := addTask("Composite complete")
	compAg := addTask("Agent child", "--parent", comp.Key)
	compUs := addTask("User child", "--parent", comp.Key, "--for", "user")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailComposite, "--json", "done", comp.Key)
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "done", comp.Key, "--complete-children")
	resComp := env.mustJSON("done", comp.Key, "--complete-children", "--by-user", "--resolution", "All finished")
	var cr model.CompleteResult
	_ = json.Unmarshal(resComp.Data, &cr)
	if cr.Task.Status != model.StatusDone {
		t.Fatalf("expected comp done, got %s", cr.Task.Status)
	}
	_ = compAg
	_ = compUs

	// resolve: missing/blank --resolution, user guardrail without --by-user, --by-user, --actor user, --ack-stale, quiet/human/json.
	u1 := addTask("Decision 1", "--for", "user", "--kind", "decision")
	u2 := addTask("Decision 2", "--for", "user", "--kind", "decision")
	w1 := addTask("Waits on u1", "--depends-on", u1.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "resolve", u1.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "resolve", u1.Key, "--resolution", "   ")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "resolve", u1.Key, "--resolution", "Guess")
	env.mustJSON("flag-update", u1.Key, "--reason", "Stale question")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailStaleTask, "--json", "resolve", u1.Key, "--by-user", "--resolution", "Picked A")
	resHuman := env.mustRun("resolve", u1.Key, "--by-user", "--ack-stale", "--resolution", "Picked A")
	if !strings.Contains(resHuman, "Resolved "+u1.Key) || !strings.Contains(resHuman, "Newly unblocked: "+w1.Key) {
		t.Fatalf("unexpected human resolve output: %q", resHuman)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "--actor", "user", "resolve", u2.Key, "--resolution", "Picked B")); q != u2.Key {
		t.Fatalf("unexpected quiet resolve: %q", q)
	}

	// cancel & reopen: warning without --flag-dependents, flagging with --flag-dependents, user guardrails, terminal rejection, reopen.
	cSrc := addTask("To cancel")
	cDep := addTask("Depends on cancel", "--depends-on", cSrc.Key)
	cancelHuman := env.mustRun("cancel", cSrc.Key, "--reason", "No longer needed")
	if !strings.Contains(cancelHuman, "Cancelled "+cSrc.Key) || !strings.Contains(cancelHuman, "Warning:") || !strings.Contains(cancelHuman, cDep.Key) {
		t.Fatalf("unexpected human cancel output: %q", cancelHuman)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "cancel", cSrc.Key) // already cancelled

	// Cancel with --flag-dependents.
	cSrc2 := addTask("To cancel 2")
	cDep2 := addTask("Depends on cancel 2", "--depends-on", cSrc2.Key)
	env.mustJSON("cancel", cSrc2.Key, "--reason", "Dropped", "--flag-dependents")
	if !decodeTaskDetail(t, env.mustJSON("show", cDep2.Key).Data).NeedsUpdate {
		t.Fatalf("expected %s to be flagged needs_update by --flag-dependents", cDep2.Key)
	}

	// User cancel guardrail vs --actor user.
	uCancel := addTask("User task cancel", "--for", "user")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "cancel", uCancel.Key)
	if q := strings.TrimSpace(env.mustRun("--quiet", "--actor", "user", "cancel", uCancel.Key)); q != uCancel.Key {
		t.Fatalf("unexpected quiet cancel: %q", q)
	}

	// reopen: human, quiet, json, already open rejection.
	reopenHuman := env.mustRun("reopen", cSrc.Key)
	if !strings.Contains(reopenHuman, "Reopened "+cSrc.Key) {
		t.Fatalf("unexpected human reopen: %q", reopenHuman)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "reopen", cSrc.Key)
	if q := strings.TrimSpace(env.mustRun("--quiet", "reopen", c1.Key)); q != c1.Key {
		t.Fatalf("unexpected quiet reopen: %q", q)
	}

	// delete & alias `rm`: composite without --cascade fails (exit 5), --cascade succeeds, user guardrail, warning on dependent.
	delParent := addTask("Delete parent")
	delChild := addTask("Delete child", "--parent", delParent.Key)
	delDep := addTask("Depends on deleted", "--depends-on", delChild.Key)
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailComposite, "--json", "delete", delParent.Key)
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "rm", delParent.Key, "--cascade")
	delHuman := env.mustRun("rm", delParent.Key, "--cascade", "--force")
	if !strings.Contains(delHuman, "Deleted "+delParent.Key) || !strings.Contains(delHuman, delDep.Key) {
		t.Fatalf("unexpected human rm --cascade output: %q", delHuman)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "show", delChild.Key)

	uDel := addTask("User task delete", "--for", "user")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "delete", uDel.Key)
	if q := strings.TrimSpace(env.mustRun("--quiet", "--actor", "user", "delete", uDel.Key)); q != uDel.Key {
		t.Fatalf("unexpected quiet delete: %q", q)
	}

	// comment: human, quiet, json, errors.
	cmtHuman := env.mustRun("--actor", "user", "--actor-name", "bob", "comment", delDep.Key, "Looks ready now")
	if !strings.Contains(cmtHuman, "Comment added to "+delDep.Key) {
		t.Fatalf("unexpected human comment: %q", cmtHuman)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "comment", delDep.Key, "Second comment")); q != delDep.Key {
		t.Fatalf("unexpected quiet comment: %q", q)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "comment", delDep.Key, "   ")
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "comment", "LIF-99999", "hi")

	env.assertDBIntegrity(t)
}

func TestComprehensiveDependencyAndReferenceCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "DepA", "--key", "DA")
	env.mustJSON("project", "create", "DepB", "--key", "DB")

	t1 := decodeTask(t, env.mustJSON("-p", "DA", "add", "T1").Data)
	t2 := decodeTask(t, env.mustJSON("-p", "DA", "add", "T2").Data)
	t3 := decodeTask(t, env.mustJSON("-p", "DA", "add", "T3").Data)
	b1 := decodeTask(t, env.mustJSON("-p", "DB", "add", "B1").Data)

	// dep add: human, quiet, json, idempotent repeat, bare numbers, cross-project.
	depHuman := env.mustRun("-p", "DA", "dep", "add", "2", "--on", "1")
	if !strings.Contains(depHuman, "Added dependency: "+t2.Key+" depends on "+t1.Key) {
		t.Fatalf("unexpected human dep add: %q", depHuman)
	}
	// Idempotent repeat succeeds.
	env.mustJSON("dep", "add", t2.Key, "--on", t1.Key)
	if q := strings.TrimSpace(env.mustRun("--quiet", "dep", "add", t3.Key, "--on", t2.Key)); q != t3.Key+" "+t2.Key {
		t.Fatalf("unexpected quiet dep add: %q", q)
	}
	env.mustJSON("dep", "add", b1.Key, "--on", t3.Key)

	// Cycle & validation errors on dep add.
	env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "dep", "add", t1.Key, "--on", t1.Key)
	env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "dep", "add", t1.Key, "--on", t2.Key) // 2-cycle
	env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "dep", "add", t1.Key, "--on", t3.Key) // 3-cycle
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "add", t1.Key)          // missing --on

	// Parent-child deadlock: parent depending on child -> ExitValidation (2); child depending on parent -> ExitConflict (4).
	pDead := decodeTask(t, env.mustJSON("-p", "DA", "add", "Deadlock Parent").Data)
	cDead := decodeTask(t, env.mustJSON("add", "Deadlock Child", "--parent", pDead.Key).Data)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "add", pDead.Key, "--on", cDead.Key)
	env.expectError(model.ExitConflict, model.ErrCodeCycle, "--json", "dep", "add", cDead.Key, "--on", pDead.Key)

	// Depending on cancelled task or done depending on unfinished -> ExitValidation (2).
	tDone := decodeTask(t, env.mustJSON("-p", "DA", "add", "Done task").Data)
	env.mustJSON("done", tDone.Key, "--resolution", "ok")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "add", tDone.Key, "--on", t1.Key)
	tCan := decodeTask(t, env.mustJSON("-p", "DA", "add", "Cancelled task").Data)
	env.mustJSON("cancel", tCan.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "add", t1.Key, "--on", tCan.Key)

	// dep tree: up (default) & down, human & json, stale badge, invalid direction.
	env.mustJSON("flag-update", t1.Key, "--reason", "Old spec")
	treeUp := env.mustRun("dep", "tree", b1.Key)
	if !strings.Contains(treeUp, "Prerequisites of "+b1.Key) || !strings.Contains(treeUp, t1.Key) || !strings.Contains(treeUp, "[NEEDS UPDATE]") {
		t.Fatalf("unexpected human dep tree up: %q", treeUp)
	}
	treeDown := env.mustRun("dep", "tree", t1.Key, "--direction", "down")
	if !strings.Contains(treeDown, "Dependents of "+t1.Key) || !strings.Contains(treeDown, b1.Key) {
		t.Fatalf("unexpected human dep tree down: %q", treeDown)
	}
	treeJSON := env.mustJSON("dep", "tree", b1.Key, "--direction", "up")
	var dt model.DepTreeNode
	if err := json.Unmarshal(treeJSON.Data, &dt); err != nil || dt.Key != b1.Key || len(dt.Children) != 1 {
		t.Fatalf("unexpected dep tree json: %s (err=%v)", string(treeJSON.Data), err)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "tree", t1.Key, "--direction", "sideways")

	// dep rm: human, quiet, json, missing edge -> ExitNotFound (3), missing --on -> ExitValidation (2).
	depRmHuman := env.mustRun("dep", "rm", b1.Key, "--on", t3.Key)
	if !strings.Contains(depRmHuman, "Removed dependency: "+b1.Key+" no longer depends on "+t3.Key) {
		t.Fatalf("unexpected human dep rm: %q", depRmHuman)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "dep", "rm", t3.Key, "--on", t2.Key)); q != t3.Key+" "+t2.Key {
		t.Fatalf("unexpected quiet dep rm: %q", q)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "dep", "rm", b1.Key, "--on", t3.Key)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dep", "rm", t2.Key)

	// ref add: all 5 relation types + default, with/without --note, cross-project, human/quiet/json, errors.
	for _, rt := range model.ValidRelationTypes {
		refEnv := env.mustJSON("ref", "add", t1.Key, t2.Key, "--type", string(rt), "--note", "note-"+string(rt))
		var payload map[string]any
		_ = json.Unmarshal(refEnv.Data, &payload)
		if payload["type"] != string(rt) {
			t.Fatalf("expected ref type %s, got %v", rt, payload)
		}
	}
	refHuman := env.mustRun("ref", "add", t1.Key, b1.Key)
	if !strings.Contains(refHuman, "Added reference: "+t1.Key+" -[related]-> "+b1.Key) {
		t.Fatalf("unexpected human ref add: %q", refHuman)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "ref", "add", t2.Key, b1.Key, "--type", "see_also")); q != t2.Key+" "+b1.Key {
		t.Fatalf("unexpected quiet ref add: %q", q)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "ref", "add", t1.Key, t2.Key, "--type", "bogus")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "ref", "add", t1.Key, t1.Key)

	// ref rm: specific --type removes only that type; omitted --type removes all remaining types.
	refRmHuman := env.mustRun("ref", "rm", t1.Key, t2.Key, "--type", "duplicates")
	if !strings.Contains(refRmHuman, "Removed reference "+t1.Key+" -> "+t2.Key) {
		t.Fatalf("unexpected human ref rm: %q", refRmHuman)
	}
	d12 := decodeTaskDetail(t, env.mustJSON("show", t1.Key).Data)
	countT2 := 0
	for _, r := range d12.References {
		if r.ToKey == t2.Key {
			countT2++
		}
	}
	if want := len(model.ValidRelationTypes) - 1; countT2 != want {
		t.Fatalf("expected %d remaining refs to %s after removing duplicates, got %d", want, t2.Key, countT2)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "ref", "rm", t1.Key, t2.Key)); q != t1.Key+" "+t2.Key {
		t.Fatalf("unexpected quiet ref rm: %q", q)
	}
	d12 = decodeTaskDetail(t, env.mustJSON("show", t1.Key).Data)
	for _, r := range d12.References {
		if r.ToKey == t2.Key {
			t.Fatalf("expected all refs %s -> %s removed, still found %+v", t1.Key, t2.Key, r)
		}
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "ref", "rm", t1.Key, t2.Key)

	env.assertDBIntegrity(t)
}

func TestComprehensiveStalenessCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "StaleProj", "--key", "STL")

	root := decodeTask(t, env.mustJSON("-p", "STL", "add", "Root").Data)
	childProp := decodeTask(t, env.mustJSON("add", "Child prop", "--parent", root.Key).Data)
	childDirect := decodeTask(t, env.mustJSON("add", "Child direct", "--parent", root.Key).Data)
	childDone := decodeTask(t, env.mustJSON("add", "Child done", "--parent", root.Key).Data)
	env.mustJSON("done", childDone.Key, "--resolution", "done early")
	downstream := decodeTask(t, env.mustJSON("-p", "STL", "add", "Downstream", "--depends-on", root.Key).Data)

	// Aliases: mark-stale, needs-update; --include-done; --cascade-dependents.
	env.mustJSON("mark-stale", childDirect.Key, "--reason", "Direct child reason")
	flagHuman := env.mustRun("needs-update", root.Key, "--reason", "Root changed", "--include-done", "--cascade-dependents")
	for _, want := range []string{"Flagged", root.Key, "Preserved existing direct flags on: " + childDirect.Key, "Downstream dependents potentially affected: " + downstream.Key} {
		if !strings.Contains(flagHuman, want) {
			t.Fatalf("expected %q in flag-update output:\n%s", want, flagHuman)
		}
	}
	if !decodeTaskDetail(t, env.mustJSON("show", childDone.Key).Data).NeedsUpdate {
		t.Fatalf("expected done child to be flagged via --include-done")
	}
	if !decodeTaskDetail(t, env.mustJSON("show", downstream.Key).Data).NeedsUpdate {
		t.Fatalf("expected downstream to be flagged via --cascade-dependents")
	}
	// Missing --reason -> validation error.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "flag-update", root.Key)

	// stale: --direct-only vs all, human & json.
	staleDirect := env.mustJSON("-p", "STL", "stale", "--direct-only")
	var directGroups []model.StaleGroup
	_ = json.Unmarshal(staleDirect.Data, &directGroups)
	for _, g := range directGroups {
		for _, tk := range g.Tasks {
			if tk.NeedsUpdateSource != model.StaleDirect {
				t.Fatalf("stale --direct-only returned non-direct task %s (%s)", tk.Key, tk.NeedsUpdateSource)
			}
		}
	}
	staleHuman := env.mustRun("-p", "STL", "stale")
	if !strings.Contains(staleHuman, "Origin "+root.Key) || !strings.Contains(staleHuman, childProp.Key) {
		t.Fatalf("unexpected human stale output: %q", staleHuman)
	}

	// clear-update: --recursive preserves childDirect (SkippedDirect), then --force-all clears it, --note adds comment.
	clearHuman := env.mustRun("clear-update", root.Key, "--recursive", "--note", "Refreshed root")
	if !strings.Contains(clearHuman, "Skipped children with separate staleness origins: "+childDirect.Key) {
		t.Fatalf("expected Skipped children in clear-update output:\n%s", clearHuman)
	}
	// Re-flag root and clear with --recursive --force-all.
	env.mustJSON("flag-update", root.Key, "--reason", "Again")
	clearForce := env.mustJSON("clear-update", root.Key, "--recursive", "--force-all", "--note", "Force cleared")
	var cuRes model.ClearUpdateResult
	_ = json.Unmarshal(clearForce.Data, &cuRes)
	if len(cuRes.SkippedDirect) != 0 {
		t.Fatalf("expected no skipped children with --force-all, got %+v", cuRes)
	}
	if len(decodeTaskDetail(t, env.mustJSON("show", root.Key).Data).Comments) == 0 {
		t.Fatalf("expected --note to add a comment on %s", root.Key)
	}

	// Quiet flag-update & clear-update + AutoCompleted on parent when all children done.
	env.mustJSON("clear-update", downstream.Key)
	qFlag := env.mustRun("--quiet", "flag-update", downstream.Key, "--reason", "q")
	if strings.TrimSpace(qFlag) != downstream.Key {
		t.Fatalf("unexpected quiet flag-update: %q", qFlag)
	}
	qClear := env.mustRun("--quiet", "clear-update", downstream.Key)
	if strings.TrimSpace(qClear) != downstream.Key {
		t.Fatalf("unexpected quiet clear-update: %q", qClear)
	}

	// Verify AutoCompleted in clear-update when parent was held open only by needs_update.
	pAuto := decodeTask(t, env.mustJSON("-p", "STL", "add", "Auto parent").Data)
	cAuto := decodeTask(t, env.mustJSON("add", "Auto child", "--parent", pAuto.Key).Data)
	env.mustJSON("flag-update", pAuto.Key, "--reason", "Hold parent")
	env.mustJSON("clear-update", cAuto.Key)
	env.mustJSON("done", cAuto.Key, "--resolution", "done")
	clearAutoOut := env.mustRun("clear-update", pAuto.Key)
	if !strings.Contains(clearAutoOut, "Auto-completed: "+pAuto.Key) {
		t.Fatalf("expected Auto-completed in clear-update output: %q", clearAutoOut)
	}

	// Empty stale message on clean project.
	env.mustJSON("project", "create", "Clean", "--key", "CLN")
	if emptyStale := env.mustRun("-p", "CLN", "stale"); !strings.Contains(emptyStale, "No tasks marked needs_update") {
		t.Fatalf("expected empty stale message, got %q", emptyStale)
	}

	env.assertDBIntegrity(t)
}

func TestComprehensiveWorkflowQueryCommands(t *testing.T) {
	env, fx := seedRichFixture(t)

	// next: --limit, -p, --all-projects, human & --json.
	nextHuman := env.mustRun("-p", "ALPHA", "next", "--limit", "5")
	for _, section := range []string{"ACTION NEEDED FROM USER", "NEEDS UPDATE", "IN PROGRESS:", "READY FOR AGENT:", "OTHER OPEN USER TASKS:"} {
		if !strings.Contains(nextHuman, section) {
			t.Fatalf("next human output missing section %q:\n%s", section, nextHuman)
		}
	}
	nextAll := env.mustJSON("--all-projects", "next", "--limit", "50")
	var nr model.NextReport
	if err := json.Unmarshal(nextAll.Data, &nr); err != nil {
		t.Fatal(err)
	}
	if len(nr.BlockingUser) == 0 || len(nr.NeedsUpdate) == 0 || len(nr.InProgress) == 0 || len(nr.ReadyAgent) == 0 {
		t.Fatalf("expected non-empty sections in next --all-projects, got %+v", nr)
	}

	// ready: human, --quiet, --json, --under without -p, --all-projects, invalid enums.
	readyHuman := env.mustRun("-p", "ALPHA", "ready", "--for", "agent")
	if !strings.Contains(readyHuman, fx.ReadyAgentLeaf) {
		t.Fatalf("expected %s in ready output: %q", fx.ReadyAgentLeaf, readyHuman)
	}
	readyQuiet := env.mustRun("--quiet", "ready", "--under", fx.EpicSubParent)
	if strings.TrimSpace(readyQuiet) != fx.ReadyAgentLeaf {
		t.Fatalf("expected quiet ready --under %s to yield %s, got %q", fx.EpicSubParent, fx.ReadyAgentLeaf, readyQuiet)
	}
	readyAll := decodeTasks(t, env.mustJSON("--all-projects", "ready", "--for", "agent").Data)
	foundBeta := false
	for _, tk := range readyAll {
		if tk.Key == fx.BetaReadyLeaf {
			foundBeta = true
		}
		if tk.ProjectKey == fx.ArchKey {
			t.Fatalf("archived project task %s must not appear in --all-projects ready", tk.Key)
		}
	}
	if !foundBeta {
		t.Fatalf("expected %s in --all-projects ready", fx.BetaReadyLeaf)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALPHA", "ready", "--for", "robot")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ALPHA", "ready", "--difficulty", "impossible")

	// user-queue & alias `inbox`: -p, --all-projects, human & --json, empty queue message.
	uqHuman := env.mustRun("-p", "ALPHA", "inbox")
	if !strings.Contains(uqHuman, fx.UserDecision) || !strings.Contains(uqHuman, fx.DepOnUserLeaf) {
		t.Fatalf("unexpected inbox output: %q", uqHuman)
	}
	uqJSON := env.mustJSON("--all-projects", "user-queue")
	var uqItems []model.UserQueueItem
	if err := json.Unmarshal(uqJSON.Data, &uqItems); err != nil || len(uqItems) == 0 {
		t.Fatalf("unexpected user-queue JSON: %s (err=%v)", string(uqJSON.Data), err)
	}
	if emptyUQ := env.mustRun("-p", "BETA", "user-queue"); !strings.Contains(emptyUQ, "User queue is empty") {
		t.Fatalf("expected empty user queue in BETA, got %q", emptyUQ)
	}

	// search: FTS term, exact key, bare number in active project, --all-projects, empty results, human & --json.
	sTitle := decodeTasks(t, env.mustJSON("-p", "ALPHA", "search", "lexer").Data)
	if len(sTitle) == 0 || sTitle[0].Key != fx.ReadyAgentLeaf {
		t.Fatalf("expected %s from search 'lexer', got %+v", fx.ReadyAgentLeaf, sTitle)
	}
	sBare := decodeTasks(t, env.mustJSON("-p", "ALPHA", "search", strings.TrimPrefix(fx.ReadyAgentLeaf, "ALPHA-")).Data)
	if len(sBare) == 0 || sBare[0].Key != fx.ReadyAgentLeaf {
		t.Fatalf("expected bare number search to match %s, got %+v", fx.ReadyAgentLeaf, sBare)
	}
	sAll := decodeTasks(t, env.mustJSON("--all-projects", "search", "scheduler").Data)
	if len(sAll) == 0 || sAll[0].Key != fx.BetaReadyLeaf {
		t.Fatalf("expected --all-projects search to find %s, got %+v", fx.BetaReadyLeaf, sAll)
	}
	if emptySearch := env.mustRun("-p", "ALPHA", "search", "zzznonexistenttokenzzz"); !strings.Contains(emptySearch, "(no tasks)") {
		t.Fatalf("expected (no tasks) for unmatched search, got %q", emptySearch)
	}

	// status: -p, --all-projects, human & --json.
	stHuman := env.mustRun("-p", "ALPHA", "status")
	if !strings.Contains(stHuman, "ALPHA") || !strings.Contains(stHuman, "ready(agent):") {
		t.Fatalf("unexpected human status: %q", stHuman)
	}
	stJSON := env.mustJSON("-p", "ALPHA", "status")
	var alphaSum model.ProjectSummary
	if err := json.Unmarshal(stJSON.Data, &alphaSum); err != nil || alphaSum.Key != "ALPHA" || alphaSum.TotalTasks == 0 {
		t.Fatalf("unexpected status JSON: %s", string(stJSON.Data))
	}
	stAllJSON := env.mustJSON("--all-projects", "status")
	var allSums []model.ProjectSummary
	if err := json.Unmarshal(stAllJSON.Data, &allSums); err != nil || len(allSums) != 2 {
		t.Fatalf("expected 2 non-archived projects in status --all-projects, got %s", string(stAllJSON.Data))
	}

	// lint: dirty project (ALPHA) detects DEPENDENCY_CANCELLED, POSSIBLE_NON_ATOMIC, USER_DECISION_EMPTY_DESC; clean project (BETA) passes.
	lintHuman := env.mustRun("-p", "ALPHA", "lint")
	for _, code := range []string{"DEPENDENCY_CANCELLED", "POSSIBLE_NON_ATOMIC", "USER_DECISION_EMPTY_DESC"} {
		if !strings.Contains(lintHuman, code) {
			t.Fatalf("expected lint issue %s in ALPHA lint output:\n%s", code, lintHuman)
		}
	}
	lintAll := env.mustJSON("--all-projects", "lint")
	var issues []model.LintIssue
	if err := json.Unmarshal(lintAll.Data, &issues); err != nil || len(issues) < 3 {
		t.Fatalf("unexpected lint JSON: %s", string(lintAll.Data))
	}
	if cleanLint := env.mustRun("-p", "BETA", "lint"); !strings.Contains(cleanLint, "Lint passed: no issues found.") {
		t.Fatalf("expected clean lint on BETA, got %q", cleanLint)
	}
}

func TestComprehensiveDocsSchemaAndServeCommands(t *testing.T) {
	env := newCLITestEnv(t)

	// guide & alias `agent-guide`: core guide, every topic plus older topic names, human & --json,
	// invalid topic -> ExitValidation (2).
	fullGuide := env.mustRun("agent-guide")
	if !strings.Contains(fullGuide, "ptm — Agent Guide") || !strings.Contains(fullGuide, "## Core") {
		t.Fatalf("unexpected full guide output: %q", fullGuide[:min(len(fullGuide), 120)])
	}
	topics := []string{"core", "planning", "user", "notes", "staleness", "replanning", "reference", "cli", "remote", "all",
		"workflow", "user-tasks", "needs-update", "relations", "atomicity", "json", "projects", "mcp"}
	for _, topic := range topics {
		gHuman := env.mustRun("guide", "--topic", topic)
		if strings.TrimSpace(gHuman) == "" {
			t.Fatalf("empty human guide for topic %q", topic)
		}
		gJSON := env.mustJSON("guide", "--topic", topic)
		var payload map[string]string
		if err := json.Unmarshal(gJSON.Data, &payload); err != nil || payload["topic"] != topic || payload["content"] == "" {
			t.Fatalf("unexpected guide JSON for topic %q: %s", topic, string(gJSON.Data))
		}
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "guide", "--topic", "unknown-topic")

	// schema: commands, enums, exit codes.
	sEnv := env.mustJSON("schema")
	var schema struct {
		CLI       string         `json:"cli"`
		Enums     map[string]any `json:"enums"`
		ExitCodes map[string]any `json:"exit_codes"`
	}
	if err := json.Unmarshal(sEnv.Data, &schema); err != nil || schema.CLI != "ptm" {
		t.Fatalf("unexpected schema: %s", string(sEnv.Data))
	}
	for _, enumKey := range []string{"kind", "status", "owner_role", "priority", "difficulty", "relation_type", "stale_source"} {
		if _, ok := schema.Enums[enumKey]; !ok {
			t.Fatalf("schema missing enum %q", enumKey)
		}
	}
	for _, exitKey := range []string{"0", "1", "2", "3", "4", "5"} {
		if _, ok := schema.ExitCodes[exitKey]; !ok {
			t.Fatalf("schema missing exit code %q", exitKey)
		}
	}

	// init-agent-docs: all formats + invalid format.
	for _, fm := range []string{"", "agents-md", "agents", "skill", "skill-md"} {
		args := []string{"init-agent-docs"}
		if fm != "" {
			args = append(args, "--format", fm)
		}
		out := env.mustRun(args...)
		if strings.TrimSpace(out) == "" {
			t.Fatalf("empty init-agent-docs for format %q", fm)
		}
		jArgs := append([]string{"--json"}, args...)
		jEnv := env.mustJSON(jArgs...)
		var p map[string]string
		if err := json.Unmarshal(jEnv.Data, &p); err != nil || p["content"] == "" {
			t.Fatalf("unexpected init-agent-docs json for %q: %s", fm, string(jEnv.Data))
		}
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "init-agent-docs", "--format", "rst")

	// serve: nil ServeFn -> ExitGeneral (1); wired ServeFn receives exact flags & store.
	env.expectError(model.ExitGeneral, model.ErrCodeGeneral, "--json", "serve")

	var gotHost, gotWebDir string
	var gotPort int
	var gotOpen bool
	var gotStore *store.Store
	stubServe := func(ctx context.Context, st *store.Store, fb feedback.Opener, host string, port int, webDir string, openBrowser bool) error {
		if fb == nil {
			t.Error("serve got no feedback opener")
		}
		gotStore = st
		gotHost = host
		gotPort = port
		gotWebDir = webDir
		gotOpen = openBrowser
		return nil
	}
	code, _, _, stderr := env.runWithServe(stubServe, "serve", "--host", "127.0.0.1", "--port", "9999", "--web-dir", "/tmp/web", "--open")
	if code != model.ExitOK || stderr != "" {
		t.Fatalf("serve with stub failed: code=%d stderr=%s", code, stderr)
	}
	if gotStore == nil || gotHost != "127.0.0.1" || gotPort != 9999 || gotWebDir != "/tmp/web" || !gotOpen {
		t.Fatalf("serve flags not forwarded properly: host=%q port=%d webDir=%q open=%v store=%v", gotHost, gotPort, gotWebDir, gotOpen, gotStore)
	}
	errServe := func(context.Context, *store.Store, feedback.Opener, string, int, string, bool) error {
		return errors.New("bind failed")
	}
	code, _, _, _ = env.runWithServe(errServe, "--json", "serve")
	if code != model.ExitGeneral {
		t.Fatalf("expected ExitGeneral on serve error, got %d", code)
	}

	// Unknown command / unknown flag (human & json).
	ukEnv := env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "no-such-cmd")
	if ukEnv.Error == nil || !strings.Contains(ukEnv.Error.Message, "unknown command") {
		t.Fatalf("expected unknown command validation error, got %+v", ukEnv.Error)
	}
	code, _, _, errOut := env.run("project", "list", "--unknown-flag")
	if code != model.ExitValidation || !strings.Contains(errOut, "ptm project list --help") {
		t.Fatalf("expected validation exit code and CommandPath hint in stderr, got code=%d stderr=%q", code, errOut)
	}
	// Missing required flag and wrong arg count are Cobra errors too: exit 2, VALIDATION_ERROR (PTM-86).
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "NoKey")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create")
}

func TestMCPCLICommand(t *testing.T) {
	env := newCLITestEnv(t)
	projDir := t.TempDir()

	env.mustJSON("project", "create", "Lowlight", "--key", "LOW", "--path", projDir)
	env.mustJSON("-p", "LOW", "add", "Trivial agent task", "--for", "agent", "--difficulty", "trivial")
	env.mustJSON("-p", "LOW", "add", "Hard agent task", "--for", "agent", "--difficulty", "hard")
	env.mustJSON("-p", "LOW", "add", "User decision", "--for", "user", "--kind", "decision")

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ptm_ready","arguments":{"owner_role":"agent","difficulty":"trivial"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ptm_start","arguments":{"task":"LOW-3"}}}`,
	}, "\n") + "\n"

	runMCP := func(args ...string) []string {
		t.Helper()
		var out, errOut bytes.Buffer
		app := NewApp(&out, &errOut, nil)
		app.In = strings.NewReader(input)
		root := app.NewRootCmd()
		root.SetArgs(append([]string{"--db", env.dbPath}, args...))
		root.SilenceErrors = true
		root.SilenceUsage = true
		if err := root.Execute(); err != nil {
			t.Fatalf("mcp execute %v failed: %v (stderr=%q)", args, err, errOut.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", errOut.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 4 {
			t.Fatalf("expected 4 JSON-RPC responses (notification omitted), got %d: %q", len(lines), out.String())
		}
		return lines
	}

	// Test --cwd forwarding and --actor agent guardrail enforcement.
	lines := runMCP("mcp", "--cwd", projDir, "--actor", "agent")

	var readyResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &readyResp); err != nil {
		t.Fatal(err)
	}
	if readyResp.Result.IsError {
		t.Fatalf("ptm_ready failed: %+v", readyResp)
	}
	var readyPage struct {
		Tasks []model.CompactTask `json:"tasks"`
		Total int                 `json:"total"`
	}
	if err := json.Unmarshal([]byte(readyResp.Result.Content[0].Text), &readyPage); err != nil {
		t.Fatal(err)
	}
	readyTasks := readyPage.Tasks
	if len(readyTasks) != 1 || readyTasks[0].Key != "LOW-1" {
		t.Fatalf("expected only trivial task LOW-1, got %+v", readyTasks)
	}

	var startResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &startResp); err != nil {
		t.Fatal(err)
	}
	if !startResp.Result.IsError || !strings.Contains(startResp.Result.Content[0].Text, model.ErrCodeGuardrailUserTask) {
		t.Fatalf("expected agent guardrail error on LOW-3, got %+v", startResp)
	}

	// Test -p forwarding and --actor user override.
	userLines := runMCP("-p", "LOW", "--actor", "user", "mcp")
	var userStartResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(userLines[3]), &userStartResp); err != nil {
		t.Fatal(err)
	}
	if userStartResp.Result.IsError {
		t.Fatalf("expected user actor to be allowed to start LOW-3, got %+v", userStartResp)
	}
}
