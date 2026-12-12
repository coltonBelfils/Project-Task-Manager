package model

import (
	"reflect"
	"testing"
)

func TestReadinessGaps(t *testing.T) {
	ready := Task{Kind: KindTask, Status: StatusTodo, OwnerRole: OwnerAgent, IsLeaf: true, Difficulty: DifficultyEasy,
		Description: "Rename the flag.", FileRefs: []string{"internal/cli/task.go"}, VerifyCmds: []string{"make test"}}
	if gaps := ReadinessGaps(ready); gaps != nil || !WorkerReady(ready) {
		t.Fatalf("expected ready, got gaps %v", gaps)
	}

	bare := ready
	bare.Description, bare.FileRefs, bare.VerifyCmds = " ", []string{"internal/store", "internal/cli/"}, nil
	bare.AcceptanceCriteria = "works"
	if got, want := ReadinessGaps(bare), []string{GapDescription, GapFileRefs, GapVerification}; !reflect.DeepEqual(got, want) {
		t.Fatalf("gaps = %v, want %v", got, want)
	}
	if WorkerReady(bare) {
		t.Fatal("bare task should not be worker ready")
	}

	concrete := bare
	concrete.Description = "x"
	concrete.FileRefs = []string{"internal/store", "Store.Lint"}
	concrete.AcceptanceCriteria = "go test ./internal/store passes with the new case"
	if gaps := ReadinessGaps(concrete); gaps != nil {
		t.Fatalf("symbol ref + concrete criteria should be ready, got %v", gaps)
	}
	for _, ref := range []string{"Makefile", "cmd/ptm/main.go:42", "docs/AGENT_GUIDE.md#team",
		"VERSION", "README", "CHANGELOG", "NOTICE", "AUTHORS", "CODEOWNERS", "COPYING", ".github/CODEOWNERS",
		"Vagrantfile", "Brewfile", "Containerfile"} {
		if !hasSpecificFileRef([]string{ref}) {
			t.Errorf("%q should count as specific", ref)
		}
	}
	for _, ref := range []string{"internal/store", "cmd", "docs/", "A", "Docs"} {
		if hasSpecificFileRef([]string{ref}) {
			t.Errorf("%q should not count as specific", ref)
		}
	}

	// PTM-441: a trivial task whose only file_ref is VERSION is worker-ready.
	version := Task{Kind: KindChore, Status: StatusTodo, OwnerRole: OwnerAgent, IsLeaf: true, Difficulty: DifficultyTrivial,
		Description: "Bump the version.", FileRefs: []string{"VERSION"}, AcceptanceCriteria: "VERSION reads 1.2.3 and make test passes"}
	if gaps := ReadinessGaps(version); gaps != nil || !WorkerReady(version) {
		t.Fatalf("VERSION-only task should be worker ready, got gaps %v", gaps)
	}

	ineligible := []func(*Task){
		func(t *Task) { t.Difficulty = DifficultyHard },
		func(t *Task) { t.Difficulty = DifficultyNone },
		func(t *Task) { t.Kind = KindEpic },
		func(t *Task) { t.Kind = KindDecision },
		func(t *Task) { t.IsLeaf = false },
		func(t *Task) { t.OwnerRole = OwnerUser },
		func(t *Task) { t.Status = StatusDone },
	}
	for i, mut := range ineligible {
		tk := bare
		mut(&tk)
		if gaps := ReadinessGaps(tk); gaps != nil || WorkerReady(tk) {
			t.Errorf("case %d: ineligible task got gaps %v", i, gaps)
		}
	}
	if c := CompactTaskOf(ready); !c.WorkerReady {
		t.Error("compact form should mark worker_ready")
	}
}
