// Package risk is ptm's risk-gradient autonomy policy (PTM-296): it classifies commands and
// other actions, and says which of them need the user. It is shared by the server (store,
// dispatch) and ptm-link, so it imports only model.
package risk

import (
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// Action classes the policy grades (spec §5.7).
const (
	// R0 by default: autonomous, silent.
	ClassInspect          = "inspect"
	ClassVerify           = "verify"
	ClassWorktreeSetup    = "worktree_setup"
	ClassEdit             = "edit"
	ClassCheckpointCommit = "checkpoint_commit"
	ClassProbe            = "probe"
	// R1 by default: autonomous with live visibility.
	ClassDispatchLeaf    = "dispatch_leaf"
	ClassScript          = "script"
	ClassMerge           = "merge"
	ClassPush            = "push" // non-force
	ClassWorktreeCleanup = "worktree_cleanup"
	ClassFailover        = "failover"
	// R2 by default: soft configurable gate.
	ClassEscalateStrong     = "escalate_strong"
	ClassParallelBatch      = "parallel_batch" // more than soft_parallel_runs at once
	ClassDispatchUnverified = "dispatch_unverified"
	ClassScopeOverride      = "scope_override"
	// R3: hard for:user gate.
	ClassDeploy      = "deploy"
	ClassDestructive = "destructive"
	ClassHighCost    = "high_cost"
)

var defaultLevels = map[string]string{
	ClassInspect: model.RiskR0, ClassVerify: model.RiskR0, ClassWorktreeSetup: model.RiskR0,
	ClassEdit: model.RiskR0, ClassCheckpointCommit: model.RiskR0, ClassProbe: model.RiskR0,

	ClassDispatchLeaf: model.RiskR1, ClassScript: model.RiskR1, ClassMerge: model.RiskR1,
	ClassPush: model.RiskR1, ClassWorktreeCleanup: model.RiskR1, ClassFailover: model.RiskR1,

	ClassEscalateStrong: model.RiskR2, ClassParallelBatch: model.RiskR2,
	ClassDispatchUnverified: model.RiskR2, ClassScopeOverride: model.RiskR2,

	ClassDeploy: model.RiskR3, ClassDestructive: model.RiskR3, ClassHighCost: model.RiskR3,
}

// safetyFloor is the lowest level a class can be configured to. Nothing in
// autonomy_policy_json, an agent message or a prompt can lower a class below it. Destructive
// operations are locked at R3 for good; deploys and cost caps are R3 by the user's current
// decision (PTM-264 amendment) and may be relaxed here later, in code, by the user's decision.
var safetyFloor = map[string]string{
	ClassDestructive: model.RiskR3,
	ClassDeploy:      model.RiskR3,
	ClassHighCost:    model.RiskR3,
}

// Gate is what must happen before an action proceeds.
type Gate string

const (
	GateSilent       Gate = "silent"        // R0: proceed
	GateVisible      Gate = "visible"       // R1 (and R2 in auto mode): proceed, show it live and log it
	GateConfirm      Gate = "confirm"       // R2 outside auto mode: user confirms in the UI
	GateUserApproval Gate = "user_approval" // R3: blocking for:user task resolved by the user
)

func rank(level string) int {
	switch level {
	case model.RiskR0:
		return 0
	case model.RiskR1:
		return 1
	case model.RiskR2:
		return 2
	case model.RiskR3:
		return 3
	}
	return -1
}

// Policy grades actions for one project.
type Policy struct {
	mode      string
	softPar   int
	maxPar    int
	budgetUSD float64
	overrides map[string]string
	warnings  []string
}

// NewPolicy builds the project's policy from its settings. Overrides below the safety floor
// are clamped up to it (and reported in Warnings); unknown classes and levels are an error.
func NewPolicy(s model.DispatchSettings) (*Policy, error) {
	p := &Policy{mode: s.Mode, softPar: s.SoftParallelRuns, maxPar: s.MaxParallelRuns, budgetUSD: s.DailyBudgetUSD, overrides: map[string]string{}}
	if p.mode == "" {
		p.mode = model.DispatchManual
	}
	if p.softPar <= 0 {
		p.softPar = 3
	}
	if p.maxPar <= 0 {
		p.maxPar = 5
	}
	if raw := strings.TrimSpace(string(s.AutonomyPolicy)); raw != "" && raw != "null" {
		var m map[string]string
		if err := json.Unmarshal(s.AutonomyPolicy, &m); err != nil {
			return nil, fmt.Errorf("autonomy_policy: %w", err)
		}
		for class, level := range m {
			if _, ok := defaultLevels[class]; !ok {
				return nil, fmt.Errorf("autonomy_policy: unknown action class %q", class)
			}
			if rank(level) < 0 {
				return nil, fmt.Errorf("autonomy_policy[%q]: unknown level %q", class, level)
			}
			if floor, ok := safetyFloor[class]; ok && rank(level) < rank(floor) {
				p.warnings = append(p.warnings, fmt.Sprintf("%s cannot go below %s; kept at %s", class, floor, floor))
				level = floor
			}
			p.overrides[class] = level
		}
	}
	return p, nil
}

// Warnings lists overrides the safety floor refused.
func (p *Policy) Warnings() []string { return p.warnings }

// Level returns the configured level of an action class. Unknown classes are R3: the policy
// fails closed.
func (p *Policy) Level(class string) string {
	if l, ok := p.overrides[class]; ok {
		return l
	}
	if l, ok := defaultLevels[class]; ok {
		return l
	}
	return model.RiskR3
}

// GateFor maps a level to its gate under the project's dispatch mode.
func (p *Policy) GateFor(level string) Gate {
	switch level {
	case model.RiskR0:
		return GateSilent
	case model.RiskR1:
		return GateVisible
	case model.RiskR2:
		if p.mode == model.DispatchAuto {
			return GateVisible
		}
		return GateConfirm
	}
	return GateUserApproval
}

// Action is something a dispatch wants to do.
type Action struct {
	Class string // optional when Command or Shell is given
	// Command (argv) or Shell (a sh -c string) to classify; the riskier of Class and the
	// command's own class wins.
	Command []string
	Shell   string
	// Batch and cost context, for dispatch actions.
	ParallelRuns     int
	EstimatedCostUSD float64
	SpentTodayUSD    float64
	// CostUnknown: the run's model has no price, so its cost cannot be checked against the
	// daily budget. A free model is never unknown: it costs nothing.
	CostUnknown bool
	// UnpricedToday names today's usage that has no price and so is missing from SpentTodayUSD
	// ("" when all of it is counted).
	UnpricedToday string
}

// Decision is the policy's verdict on an action.
type Decision struct {
	Class  string `json:"class"`
	Level  string `json:"level"`
	Gate   Gate   `json:"gate"`
	Reason string `json:"reason"`
}

// Allowed reports whether the action may proceed without anyone's confirmation.
func (d Decision) Allowed() bool { return d.Gate == GateSilent || d.Gate == GateVisible }

// Evaluate grades an action: its class, the class of any command it runs, the batch size and
// the budget, keeping the riskiest.
func (p *Policy) Evaluate(a Action) Decision {
	class, reason := a.Class, ""
	if class == "" {
		class = ClassScript
	}
	consider := func(c, why string) {
		if rank(p.Level(c)) > rank(p.Level(class)) {
			class, reason = c, why
		}
	}
	if len(a.Command) > 0 {
		if c, why := ClassifyCommand(a.Command); c != "" {
			consider(c, why)
		}
	}
	if a.Shell != "" {
		if c, why := ClassifyShell(a.Shell); c != "" {
			consider(c, why)
		}
	}
	if a.ParallelRuns > p.maxPar {
		consider(ClassHighCost, fmt.Sprintf("%d parallel runs exceed the hard cap of %d", a.ParallelRuns, p.maxPar))
	} else if a.ParallelRuns > p.softPar {
		consider(ClassParallelBatch, fmt.Sprintf("%d parallel runs exceed the soft cap of %d", a.ParallelRuns, p.softPar))
	}
	// The budget gates only actions that cost something: a free model or a script still runs
	// once the day's budget is spent.
	switch {
	case p.budgetUSD <= 0:
	case a.CostUnknown:
		consider(ClassHighCost, fmt.Sprintf("the model has no price, so it cannot be checked against the daily budget of $%.2f", p.budgetUSD))
	case a.EstimatedCostUSD > 0 && a.SpentTodayUSD+a.EstimatedCostUSD > p.budgetUSD:
		consider(ClassHighCost, fmt.Sprintf("would exceed the daily budget of $%.2f ($%.2f spent today, about $%.2f for this run)",
			p.budgetUSD, a.SpentTodayUSD, a.EstimatedCostUSD))
	case a.EstimatedCostUSD > 0 && a.UnpricedToday != "":
		// Unknown is not free: with part of the day's spend unknown, the budget cannot say yes.
		consider(ClassHighCost, fmt.Sprintf("cannot be checked against the daily budget of $%.2f: today's usage of %s has no price, so what was spent is unknown. Set a price for it (0 if it costs nothing)",
			p.budgetUSD, a.UnpricedToday))
	}
	if reason == "" {
		reason = class
	}
	level := p.Level(class)
	return Decision{Class: class, Level: level, Gate: p.GateFor(level), Reason: reason}
}

// ClassifyCommand returns the risk class of one argv, or "" when it is ordinary script work.
// It recognizes destructive git and file operations and deploys.
func ClassifyCommand(argv []string) (class, reason string) {
	if len(argv) == 0 {
		return "", ""
	}
	name, args := unwrap(argv)
	switch name {
	case "":
		return "", ""
	case "sh", "bash", "zsh", "dash", "ksh":
		if script, ok := shellScript(args); ok {
			return ClassifyShell(script)
		}
	case "eval":
		return ClassifyShell(strings.Join(args, " "))
	}
	has := func(flags ...string) bool {
		for _, a := range args {
			for _, f := range flags {
				if a == f || (strings.HasPrefix(f, "--") && strings.HasPrefix(a, f+"=")) {
					return true
				}
			}
		}
		return false
	}
	shortFlag := func(letter byte) bool {
		for _, a := range args {
			if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.IndexByte(a[1:], letter) >= 0 {
				return true
			}
		}
		return false
	}
	switch name {
	case "git":
		sub, rest := gitSubcommand(args)
		args = rest
		switch sub {
		case "push":
			if has("--force", "-f", "--force-with-lease", "--force-if-includes", "--delete", "-d", "--mirror", "--prune") {
				return ClassDestructive, "git push that forces, deletes or prunes"
			}
			for _, a := range args {
				if !strings.HasPrefix(a, "-") && (strings.HasPrefix(a, "+") || strings.HasPrefix(a, ":")) {
					return ClassDestructive, "git push with a forced or deleting refspec"
				}
			}
			return ClassPush, "git push"
		case "reset":
			if has("--hard", "--merge", "--keep") {
				return ClassDestructive, "git reset that discards changes"
			}
		case "clean":
			if shortFlag('f') || has("--force") {
				return ClassDestructive, "git clean -f deletes untracked files"
			}
		case "branch":
			if has("-d", "--delete", "-M") || shortFlag('D') {
				return ClassDestructive, "git branch deletion or forced rename"
			}
			if has("-f", "--force") {
				return ClassDestructive, "git branch -f moves a branch, dropping commits"
			}
		case "tag":
			if has("-d", "--delete") {
				return ClassDestructive, "git tag deletion"
			}
		case "checkout", "switch":
			if has("-f", "--force", "--discard-changes", "--") {
				return ClassDestructive, "git checkout that discards changes"
			}
		case "restore":
			return ClassDestructive, "git restore discards changes"
		case "worktree":
			if len(args) > 0 && (args[0] == "remove" || args[0] == "prune") && has("--force", "-f") {
				return ClassDestructive, "forced git worktree removal"
			}
		case "update-ref":
			if has("-d") {
				return ClassDestructive, "git ref deletion"
			}
		case "filter-branch", "filter-repo":
			return ClassDestructive, "git history rewrite"
		case "stash":
			if len(args) > 0 && (args[0] == "drop" || args[0] == "clear") {
				return ClassDestructive, "git stash drop/clear"
			}
		case "merge":
			return ClassMerge, "git merge"
		case "commit":
			return ClassCheckpointCommit, "git commit"
		}
		return "", ""
	case "rm", "rmdir", "shred", "unlink", "dd", "mkfs", "truncate":
		return ClassDestructive, name + " deletes or overwrites data"
	case "find":
		if has("-delete") {
			return ClassDestructive, "find -delete"
		}
		for i, a := range args {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir":
				if c, why := ClassifyCommand(args[i+1:]); c != "" {
					return c, "find " + a + ": " + why
				}
			}
		}
	case "sqlite3":
		joined := strings.ToUpper(strings.Join(args, " "))
		if strings.Contains(joined, "DROP ") || strings.Contains(joined, "DELETE ") {
			return ClassDestructive, "database deletion"
		}
	case "make":
		for _, a := range args {
			if isDeployTarget(a) {
				return ClassDeploy, "make " + a
			}
		}
	case "kubectl", "helm", "terraform", "pulumi", "flyctl", "fly", "vercel", "netlify", "firebase", "wrangler", "serverless", "sls", "cdk", "eb", "gcloud", "az":
		for _, a := range args {
			if a == "apply" || a == "deploy" || a == "install" || a == "upgrade" || a == "up" || a == "destroy" || a == "delete" || a == "publish" {
				return ClassDeploy, name + " " + a
			}
		}
	case "aws":
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "deploy") || strings.Contains(joined, "update-function-code") || strings.Contains(joined, "s3 sync") || strings.Contains(joined, "s3 rm") {
			return ClassDeploy, "aws deploy"
		}
	case "npm", "pnpm", "yarn", "cargo", "twine", "gem":
		if len(args) > 0 && (args[0] == "publish" || args[0] == "upload" || args[0] == "push") {
			return ClassDeploy, name + " " + args[0]
		}
		if len(args) > 1 && (args[0] == "run" || args[0] == "run-script") && isDeployTarget(args[1]) {
			return ClassDeploy, name + " run " + args[1]
		}
	case "docker", "podman":
		if len(args) > 0 && (args[0] == "push" || len(args) > 1 && args[1] == "push") {
			return ClassDeploy, name + " push"
		}
	case "gh":
		if len(args) > 1 && args[1] == "delete" {
			return ClassDestructive, "gh " + args[0] + " delete"
		}
		if len(args) > 1 && args[0] == "release" && (args[1] == "create" || args[1] == "upload" || args[1] == "edit") {
			return ClassDeploy, "gh release " + args[1]
		}
	case "systemctl":
		for _, a := range args {
			if a == "restart" || a == "stop" || a == "start" || a == "reload" || a == "enable" || a == "disable" {
				return ClassDeploy, "systemctl " + a
			}
		}
	}
	if strings.Contains(name, "deploy") {
		return ClassDeploy, name
	}
	return "", ""
}

func isDeployTarget(t string) bool {
	switch {
	case t == "install", t == "deploy", t == "release", t == "publish", t == "rollout":
		return true
	case strings.HasPrefix(t, "deploy"), strings.HasPrefix(t, "publish"), strings.HasPrefix(t, "release"), strings.HasSuffix(t, "-deploy"):
		return true
	}
	return false
}

// gitSubcommand skips git's global options (-C dir, -c k=v, --git-dir=...) to its subcommand.
func gitSubcommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a, args[i+1:]
		}
	}
	return "", nil
}

// NeedsApproval reports whether a run of a model at this expense tier needs the user's
// approval under settings. An unknown (nil) tier asks, unless the line is set to never.
func NeedsApproval(settings model.DispatchSettings, tier *int) bool {
	line := settings.ApproveFromExpense
	if line == 0 {
		line = model.DefaultApproveFromExpense
	}
	return line <= model.ExpenseMax && (tier == nil || *tier >= line)
}

// EffectiveAgentApproveFromExpense returns the tighter of the project's approval line and its
// agent-initiated approval line. Unlike ApproveFromExpense, 0 is meaningful (even E0 asks).
func EffectiveAgentApproveFromExpense(settings model.DispatchSettings) int {
	proj := settings.ApproveFromExpense
	if proj == 0 {
		proj = model.DefaultApproveFromExpense
	}
	return min(proj, settings.AgentApproveFromExpense)
}

// AgentNeedsApproval reports whether an agent-spawned run at this expense tier needs the user's
// approval under settings.
func AgentNeedsApproval(settings model.DispatchSettings, tier *int) bool {
	line := EffectiveAgentApproveFromExpense(settings)
	return line <= model.ExpenseMax && (tier == nil || *tier >= line)
}

// TrainingAllowed reports whether a profile with this trains_on_data flag may run a project's
// tasks: only if the project opted in with allow_training_free_tiers (PTM-306).
func TrainingAllowed(settings model.DispatchSettings, trainsOnData bool) bool {
	return !trainsOnData || settings.AllowTrainingFreeTiers
}
