package risk

import (
	"encoding/json"
	"testing"

	"ptm/internal/model"
)

func policy(t *testing.T, mode, overrides string) *Policy {
	t.Helper()
	s := model.DefaultDispatchSettings("P")
	s.Mode = mode
	if overrides != "" {
		s.AutonomyPolicy = json.RawMessage(overrides)
	}
	p, err := NewPolicy(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultLevelsAndGates(t *testing.T) {
	p := policy(t, model.DispatchManual, "")
	for class, want := range map[string]string{
		ClassVerify: model.RiskR0, ClassCheckpointCommit: model.RiskR0, ClassEdit: model.RiskR0,
		ClassDispatchLeaf: model.RiskR1, ClassMerge: model.RiskR1, ClassPush: model.RiskR1, ClassFailover: model.RiskR1,
		ClassEscalateStrong: model.RiskR2, ClassParallelBatch: model.RiskR2, ClassDispatchUnverified: model.RiskR2,
		ClassDeploy: model.RiskR3, ClassDestructive: model.RiskR3, ClassHighCost: model.RiskR3,
		"made_up_class": model.RiskR3, // fails closed
	} {
		if got := p.Level(class); got != want {
			t.Errorf("Level(%s) = %s, want %s", class, got, want)
		}
	}
	auto := policy(t, model.DispatchAuto, "")
	for _, c := range []struct {
		p     *Policy
		level string
		gate  Gate
	}{
		{p, model.RiskR0, GateSilent}, {p, model.RiskR1, GateVisible}, {p, model.RiskR2, GateConfirm}, {p, model.RiskR3, GateUserApproval},
		{auto, model.RiskR2, GateVisible}, {auto, model.RiskR3, GateUserApproval},
		{policy(t, model.DispatchSupervised, ""), model.RiskR2, GateConfirm},
	} {
		if got := c.p.GateFor(c.level); got != c.gate {
			t.Errorf("mode %s GateFor(%s) = %s, want %s", c.p.mode, c.level, got, c.gate)
		}
	}
}

func TestOverridesCannotBreachSafetyFloor(t *testing.T) {
	p := policy(t, model.DispatchAuto, `{"merge":"R2","escalate_strong":"R1","destructive":"R0","deploy":"R1","high_cost":"R2"}`)
	if p.Level(ClassMerge) != model.RiskR2 || p.Level(ClassEscalateStrong) != model.RiskR1 {
		t.Fatalf("ordinary overrides not applied: merge=%s escalate=%s", p.Level(ClassMerge), p.Level(ClassEscalateStrong))
	}
	for _, c := range []string{ClassDestructive, ClassDeploy, ClassHighCost} {
		if p.Level(c) != model.RiskR3 {
			t.Errorf("%s lowered to %s", c, p.Level(c))
		}
	}
	if len(p.Warnings()) != 3 {
		t.Fatalf("warnings = %v", p.Warnings())
	}
	// Destructive commands stay behind the user gate even in auto mode with hostile overrides.
	d := p.Evaluate(Action{Class: ClassPush, Command: []string{"git", "push", "--force", "origin", "main"}})
	if d.Class != ClassDestructive || d.Gate != GateUserApproval || d.Allowed() {
		t.Fatalf("force push = %+v", d)
	}
	for _, bad := range []string{`{"nope":"R1"}`, `{"merge":"R5"}`, `[`} {
		s := model.DefaultDispatchSettings("P")
		s.AutonomyPolicy = json.RawMessage(bad)
		if _, err := NewPolicy(s); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestClassifyCommand(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"go", "test", "./..."}, ""},
		{[]string{"make", "test"}, ""},
		{[]string{"git", "status"}, ""},
		{[]string{"git", "commit", "-m", "wip"}, ClassCheckpointCommit},
		{[]string{"git", "merge", "--no-ff", "ptm-1"}, ClassMerge},
		{[]string{"git", "push", "origin", "main"}, ClassPush},
		{[]string{"git", "-C", "/repo", "push", "origin", "HEAD:main"}, ClassPush},
		{[]string{"git", "push", "-f"}, ClassDestructive},
		{[]string{"git", "push", "--force-with-lease=main"}, ClassDestructive},
		{[]string{"git", "push", "origin", "+main"}, ClassDestructive},
		{[]string{"git", "push", "origin", ":old"}, ClassDestructive},
		{[]string{"git", "push", "--delete", "origin", "x"}, ClassDestructive},
		{[]string{"git", "reset", "--hard", "HEAD~1"}, ClassDestructive},
		{[]string{"git", "reset", "--soft", "HEAD~1"}, ""},
		{[]string{"git", "clean", "-fdx"}, ClassDestructive},
		{[]string{"git", "branch", "-D", "x"}, ClassDestructive},
		{[]string{"git", "branch", "new"}, ""},
		{[]string{"git", "checkout", "-b", "new"}, ""},
		{[]string{"git", "checkout", "--", "file.go"}, ClassDestructive},
		{[]string{"git", "worktree", "remove", "--force", "../wt"}, ClassDestructive},
		{[]string{"git", "worktree", "remove", "../wt"}, ""},
		{[]string{"git", "stash", "drop"}, ClassDestructive},
		{[]string{"rm", "-rf", "build"}, ClassDestructive},
		{[]string{"/usr/bin/sudo", "rm", "x"}, ClassDestructive},
		{[]string{"env", "FOO=1", "make", "deploy"}, ClassDeploy},
		{[]string{"make", "install"}, ClassDeploy},
		{[]string{"make", "publish-link"}, ClassDeploy},
		{[]string{"./scripts/aws-deploy.sh"}, ClassDeploy},
		{[]string{"terraform", "apply"}, ClassDeploy},
		{[]string{"terraform", "plan"}, ""},
		{[]string{"npm", "publish"}, ClassDeploy},
		{[]string{"sqlite3", "ptm.db", "DROP TABLE tasks"}, ClassDestructive},
		{[]string{"sh", "-c", "go vet ./... && git push --force"}, ClassDestructive},
		// Wrappers whose options take an argument (PTM-838).
		{[]string{"sudo", "-u", "root", "rm", "-rf", "/"}, ClassDestructive},
		{[]string{"sudo", "-nu", "root", "rm", "x"}, ClassDestructive},
		{[]string{"sudo", "--user", "root", "--", "rm", "x"}, ClassDestructive},
		{[]string{"nice", "-n", "5", "rm", "-rf", "/"}, ClassDestructive},
		{[]string{"nice", "-n5", "rm", "x"}, ClassDestructive},
		{[]string{"env", "-C", "/tmp", "rm", "-rf", "/"}, ClassDestructive},
		{[]string{"env", "-u", "X", "rm", "y"}, ClassDestructive},
		{[]string{"env", "-", "rm", "y"}, ClassDestructive},
		{[]string{"env", "-S", "rm -rf y"}, ClassDestructive},
		{[]string{"xargs", "-n", "1", "rm", "-rf"}, ClassDestructive},
		{[]string{"xargs", "-I{}", "rm", "{}"}, ClassDestructive},
		{[]string{"xargs", "-0", "-P", "4", "rm"}, ClassDestructive},
		{[]string{"timeout", "10", "rm", "-rf", "y"}, ClassDestructive},
		{[]string{"timeout", "-s", "KILL", "10", "make", "deploy"}, ClassDeploy},
		{[]string{"timeout", "10", "go", "test", "./..."}, ""},
		{[]string{"sudo"}, ""},
		// Clustered shell flags.
		{[]string{"sh", "-ec", "rm -rf /"}, ClassDestructive},
		{[]string{"bash", "-lc", "kubectl apply -f x"}, ClassDeploy},
		{[]string{"bash", "-o", "pipefail", "-c", "rm x"}, ClassDestructive},
		{[]string{"bash", "-c", "-e", "rm x"}, ClassDestructive},
		{[]string{"bash", "check.sh", "-c", "rm x"}, ""}, // the script's own arguments
		// find's own commands.
		{[]string{"find", ".", "-execdir", "rm", "{}", "+"}, ClassDestructive},
		{[]string{"find", ".", "-ok", "rm", "{}", ";"}, ClassDestructive},
		{[]string{"find", ".", "-name", "format.go", "-exec", "echo", "{}", ";"}, ""},
		{[]string{"docker", "push", "a/b"}, ClassDeploy},
		{[]string{"docker", "build", "."}, ""},
		{[]string{"npm", "run", "deploy"}, ClassDeploy},
		{[]string{"npm", "run", "test"}, ""},
		{[]string{"gh", "release", "create", "v1"}, ClassDeploy},
		{[]string{"gh", "repo", "delete", "x"}, ClassDestructive},
		{[]string{"gh", "pr", "view", "1"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got, _ := ClassifyCommand(c.argv); got != c.want {
			t.Errorf("ClassifyCommand(%q) = %q, want %q", c.argv, got, c.want)
		}
	}
}

func TestClassifyShellFindsHiddenSteps(t *testing.T) {
	cases := map[string]string{
		"go test ./... && go vet ./...":            "",
		"make test; make deploy":                   ClassDeploy,
		"echo ok | xargs rm -f":                    ClassDestructive,
		"true || git reset --hard origin/main":     ClassDestructive,
		"echo $(git push -f origin main)":          ClassDestructive,
		"FOO=bar git push origin main":             ClassPush,
		"cd sub && 'rm' -r x":                      ClassDestructive,
		"make deploy\ngo test":                     ClassDeploy,
		"if true; then git clean -f; fi":           ClassDestructive,
		"git push origin main && git push --force": ClassDestructive,
		// Quoted text is data (PTM-858).
		`echo "a; rm -rf b"`:                      "",
		`grep -E 'x|rm y' f`:                      "",
		`git commit -m "drop the rm -rf; (done)"`: ClassCheckpointCommit,
		"go test ./... # then rm -rf out":         "",
		"git stash apply stash@{0}":               "",
		// ... but it still runs in a substitution, an eval or another shell.
		`echo "$(rm -rf b)"`:         ClassDestructive,
		"echo \"`rm -rf b`\"":        ClassDestructive,
		`echo "$(echo ")"; rm x)"`:   ClassDestructive,
		`diff <(rm x) y`:             ClassDestructive,
		`eval "rm -rf b"`:            ClassDestructive,
		`bash -c 'cd x && rm -rf b'`: ClassDestructive,
		`bash -c "bash -c 'rm b'"`:   ClassDestructive,
		// Spellings of the same command.
		`r"m" x`:               ClassDestructive,
		`\rm x`:                ClassDestructive,
		"rm\\\n x":             ClassDestructive,
		`>/dev/null 2>&1 rm x`: ClassDestructive,
		`FOO="a b" rm x`:       ClassDestructive,
		`{ rm x; }`:            ClassDestructive,
		`{rm,-rf,x}`:           ClassDestructive,
		`(rm x)`:               ClassDestructive,
		`exec rm x`:            ClassDestructive,
		`git push "--force"`:   ClassDestructive,
		// A quote that does not close errs toward the riskier reading.
		`echo "a; rm -rf b`: ClassDestructive,
		`echo $(rm x`:       ClassDestructive,
	}
	for s, want := range cases {
		if got, _ := ClassifyShell(s); got != want {
			t.Errorf("ClassifyShell(%q) = %q, want %q", s, got, want)
		}
	}
}

func TestAgentNeedsApproval(t *testing.T) {
	tier := func(v int) *int { return &v }
	cases := []struct {
		name     string
		proj     int
		agent    int
		tier     *int
		wantLine int
		wantAsk  bool
	}{
		{"default E3 autonomous", 5, 4, tier(3), 4, false},
		{"default E4 asks", 5, 4, tier(4), 4, true},
		{"default E5 asks", 5, 4, tier(5), 4, true},
		{"default unknown asks", 5, 4, nil, 4, true},
		{"agent 0 asks even E0", 5, 0, tier(0), 0, true},
		{"agent 6 defers to project 5", 5, 6, tier(4), 5, false},
		{"agent 6 defers to project 5 asks at 5", 5, 6, tier(5), 5, true},
		{"agent 6 defers to project 6 never asks", 6, 6, tier(5), 6, false},
		{"project tighter than agent wins", 2, 4, tier(2), 2, true},
		{"project zero defaults to 5", 0, 6, tier(4), 5, false},
		{"project zero defaults to 5 asks at 5", 0, 6, tier(5), 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := model.DefaultDispatchSettings("P")
			s.ApproveFromExpense = tc.proj
			s.AgentApproveFromExpense = tc.agent
			if got := EffectiveAgentApproveFromExpense(s); got != tc.wantLine {
				t.Fatalf("EffectiveAgentApproveFromExpense = %d, want %d", got, tc.wantLine)
			}
			if got := AgentNeedsApproval(s, tc.tier); got != tc.wantAsk {
				t.Fatalf("AgentNeedsApproval = %v, want %v", got, tc.wantAsk)
			}
		})
	}
}

func TestEvaluateBatchAndBudget(t *testing.T) {
	s := model.DefaultDispatchSettings("P")
	s.Mode = model.DispatchAuto
	s.DailyBudgetUSD = 10
	p, err := NewPolicy(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		a     Action
		class string
		gate  Gate
	}{
		{Action{Class: ClassDispatchLeaf, ParallelRuns: 3}, ClassDispatchLeaf, GateVisible},
		{Action{Class: ClassDispatchLeaf, ParallelRuns: 4}, ClassParallelBatch, GateVisible}, // R2 in auto proceeds visibly
		{Action{Class: ClassDispatchLeaf, ParallelRuns: 6}, ClassHighCost, GateUserApproval},
		{Action{Class: ClassDispatchLeaf, SpentTodayUSD: 8, EstimatedCostUSD: 3}, ClassHighCost, GateUserApproval},
		{Action{Class: ClassDispatchLeaf, SpentTodayUSD: 2, EstimatedCostUSD: 3}, ClassDispatchLeaf, GateVisible},
		{Action{Class: ClassDispatchLeaf, SpentTodayUSD: 12}, ClassDispatchLeaf, GateVisible}, // free: over budget still runs
		{Action{Class: ClassDispatchLeaf, CostUnknown: true}, ClassHighCost, GateUserApproval},
		// Usage nobody can price makes today's spend unknown: a run that costs money asks (PTM-904).
		{Action{Class: ClassDispatchLeaf, EstimatedCostUSD: 1, UnpricedToday: "agy/x (5 tokens)"}, ClassHighCost, GateUserApproval},
		{Action{Class: ClassDispatchLeaf, UnpricedToday: "agy/x (5 tokens)"}, ClassDispatchLeaf, GateVisible}, // free still runs
		{Action{Class: ClassVerify, Shell: "go test ./..."}, ClassVerify, GateSilent},
		{Action{Class: ClassVerify, Shell: "go test ./... && git push -f"}, ClassDestructive, GateUserApproval},
		{Action{Class: ClassVerify}, ClassVerify, GateSilent},
		{Action{Shell: "make deploy"}, ClassDeploy, GateUserApproval},
		{Action{}, ClassScript, GateVisible},
	} {
		d := p.Evaluate(c.a)
		if d.Class != c.class || d.Gate != c.gate {
			t.Errorf("Evaluate(%+v) = %+v, want %s/%s", c.a, d, c.class, c.gate)
		}
	}
	sup := policy(t, model.DispatchSupervised, "")
	if d := sup.Evaluate(Action{Class: ClassDispatchLeaf, ParallelRuns: 4}); d.Gate != GateConfirm || d.Allowed() {
		t.Fatalf("supervised batch = %+v", d)
	}
}

func TestNeedsApprovalByExpenseTier(t *testing.T) {
	s := model.DefaultDispatchSettings("PTM")
	tier := func(n int) *int { return &n }
	if NeedsApproval(s, tier(0)) || NeedsApproval(s, tier(4)) || !NeedsApproval(s, tier(5)) || !NeedsApproval(s, nil) {
		t.Fatal("default approval line should be expense tier 5, and an unknown tier asks")
	}
	s.ApproveFromExpense = 6
	if NeedsApproval(s, tier(5)) || NeedsApproval(s, nil) {
		t.Fatal("approve_from_expense 6 never asks")
	}
}
