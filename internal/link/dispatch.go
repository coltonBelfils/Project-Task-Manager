package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"ptm/internal/dispatch"
	linkgit "ptm/internal/link/git"
	"ptm/internal/link/providerkeys"
	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// Dispatch commands (script.run, runner.*) sent by the Pi over the team stream, and the
// capability snapshot that tells the Pi what this machine can run. See
// docs/superpowers/specs/2026-12-10-ptm-dispatch-design.md §5.1-5.2.

const (
	// maxDispatchWorkers bounds the long dispatch commands (script.run, runner.launch) running
	// at once. They have their own slots, so a 30-minute test run never holds up a git merge or
	// a runner.cancel.
	maxDispatchWorkers = 4
	// capabilitiesEvery is how often a connected ptm-link reports its snapshot again.
	capabilitiesEvery = 15 * time.Minute
	// ErrCodeDispatchDisabled answers dispatch commands on a machine that opted out.
	ErrCodeDispatchDisabled = "DISPATCH_DISABLED"
)

// NoDispatch reports whether this computer opted out of dispatched work, and why:
// ~/.config/ptm/link-no-dispatch exists or $PTM_LINK_NO_DISPATCH is set.
func NoDispatch() (bool, string) {
	if os.Getenv("PTM_LINK_NO_DISPATCH") != "" {
		return true, "$PTM_LINK_NO_DISPATCH is set"
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		if _, err := os.Stat(filepath.Join(home, ".config", "ptm", "link-no-dispatch")); err == nil {
			return true, "~/.config/ptm/link-no-dispatch exists"
		}
	}
	return false, ""
}

// longDispatchCommand reports whether kind takes a dispatch worker slot.
func longDispatchCommand(kind string) bool {
	return kind == model.LinkCmdScriptRun || kind == model.LinkCmdRunnerLaunch
}

// controlCommand reports whether kind only stops, messages or looks at a run. Such a command is
// short and must not wait behind verifications and merges, so it takes no slot (PTM-919).
func controlCommand(kind string) bool {
	switch kind {
	case model.LinkCmdRunnerCancel, model.LinkCmdRunnerDeliver, model.LinkCmdRunnerInspect:
		return true
	}
	return false
}

// runnerFor returns the adapter's runner. The script runner is always there.
func (d *Daemon) runnerFor(adapter string) (runner.Runner, error) {
	if adapter == "" {
		adapter = runner.AdapterT3
	}
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	d.initRunnersLocked()
	if r := d.runners[adapter]; r != nil {
		return r, nil
	}
	return nil, newCmdError("UNSUPPORTED_ADAPTER", fmt.Sprintf("runner adapter %q is not available on %s", adapter, d.Machine), "")
}

func (d *Daemon) initRunnersLocked() {
	if d.runners != nil {
		return
	}
	d.runners = map[string]runner.Runner{}
	for k, r := range d.Runners {
		if r != nil {
			d.runners[k] = r
		}
	}
	if d.runners[runner.AdapterScript] == nil {
		d.runners[runner.AdapterScript] = runner.NewScriptRunner()
	}
	if d.runners[runner.AdapterOpenAICompat] == nil {
		r := newOpenAICompatRunner()
		r.ProbeModels = !d.NoProviderProbe
		r.StateDir = d.RunStateDir
		d.runners[runner.AdapterOpenAICompat] = r
	}
}

// newOpenAICompatRunner calls the free and near-free OpenAI-compatible providers in
// providerkeys.Presets with keys from this machine's environment or providers.env, read at
// each launch so a key added later needs no restart. The model's run_command gets the same
// risk guard as script.run, without the R3 approval escape: a model never runs a
// destructive or deploy command. It also runs confined (see runner.Sandbox).
func newOpenAICompatRunner() *runner.OpenAICompatRunner {
	providers := map[string]runner.OpenAIProvider{}
	for name, p := range providerkeys.Presets {
		op := runner.OpenAIProvider{Provider: p.Provider, BaseURL: p.BaseURL, KeyEnv: p.KeyEnv}
		if name == "openrouter" {
			// OpenRouter attributes requests by app title; no referer, so nothing names the user.
			op.Headers = map[string]string{"X-Title": "ptm"}
		}
		providers[name] = op
	}
	r := runner.NewOpenAICompatRunner(providers)
	r.LookupKey = func(env string) (string, bool) {
		keys, _ := providerkeys.Load() // an unreadable or unsafe file still leaves the environment
		return keys.Get(env)
	}
	r.CommandGuard = func(argv []string) error { return guardRisk(argv, "", false) }
	// Without a working sandbox (bubblewrap or Seatbelt) the model gets no run_command: its commands could
	// otherwise reach the network or read ptm's keys and token.
	r.Sandbox = runner.DetectSandbox()
	return r
}

// ProbeProviders checks every preset provider's key on this machine now, with GET /models (no
// chat quota). Providers without a key report no_key. Results never hold a key. The error
// reports an unreadable or unsafe providers.env; the environment's keys are still probed.
func ProbeProviders(ctx context.Context) ([]runner.ProviderProbe, error) {
	_, err := providerkeys.Load()
	return newOpenAICompatRunner().Probes(ctx, true), err
}

// FormatProviderProbes prints one line per provider: status, chat model count and key variable
// (never the key). withModels adds each provider's models.
func FormatProviderProbes(probes []runner.ProviderProbe, withModels bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-12s %-13s %6s  %s\n", "PROVIDER", "STATUS", "MODELS", "KEY")
	for _, p := range probes {
		status := p.Status
		if p.HTTPStatus != 0 && p.Status != runner.ProbeOK {
			status = fmt.Sprintf("%s (%d)", p.Status, p.HTTPStatus)
		}
		count := "-"
		if p.Status == runner.ProbeOK || p.ModelsTotal > 0 {
			count = fmt.Sprint(p.ModelsTotal)
		}
		key := "none needed"
		if p.KeyEnv != "" {
			key = p.KeyEnv + " (set)"
			if p.Status == runner.ProbeNoKey {
				key = p.KeyEnv + " (not set)"
			}
		}
		fmt.Fprintf(&b, "%-12s %-13s %6s  %s\n", p.Provider, status, count, key)
		if withModels {
			for _, m := range p.Models {
				fmt.Fprintf(&b, "    %s\n", m)
			}
			if p.ModelsTotal > len(p.Models) {
				fmt.Fprintf(&b, "    ... and %d more\n", p.ModelsTotal-len(p.Models))
			}
		}
	}
	return b.String()
}

func (d *Daemon) allRunners() []runner.Runner {
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	d.initRunnersLocked()
	keys := make([]string, 0, len(d.runners))
	for k := range d.runners {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]runner.Runner, 0, len(keys))
	for _, k := range keys {
		out = append(out, d.runners[k])
	}
	return out
}

// guardRisk refuses a destructive or deploy command unless the Pi says the user approved it
// (approved_r3). The Pi gates these already; this keeps a faulty orchestrator from running one.
func guardRisk(argv []string, shell string, approved bool) error {
	if approved {
		return nil
	}
	class, why := dispatch.ClassifyCommand(argv)
	if shell != "" {
		class, why = dispatch.ClassifyShell(shell)
	}
	if class == dispatch.ClassDestructive || class == dispatch.ClassDeploy {
		return newCmdError("APPROVAL_REQUIRED", fmt.Sprintf("refusing a %s command without the user's approval: %s", class, why),
			"Dispatch it as an R3 run so the user approves it first.")
	}
	return nil
}

// ScriptRunResult is the result of script.run: compact, with the output's tail only on failure.
type ScriptRunResult struct {
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	Cancelled  bool   `json:"cancelled,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Excerpt    string `json:"excerpt,omitempty"`
	Error      string `json:"error,omitempty"`
}

// executeDispatch runs a script.run or runner.* command. A script that runs and fails is a
// successful command whose result says ok: false, as with verify.run.
func (d *Daemon) executeDispatch(ctx context.Context, cmd model.LinkCommand) (any, error) {
	if d.NoDispatch && model.StartsDispatchedWork(cmd.Kind) {
		return nil, newCmdError(ErrCodeDispatchDisabled, fmt.Sprintf("%s does not accept dispatched work", d.Machine),
			"This computer has ~/.config/ptm/link-no-dispatch or $PTM_LINK_NO_DISPATCH.")
	}
	switch cmd.Kind {
	case model.LinkCmdScriptRun:
		var p model.ScriptRunPayload
		if err := json.Unmarshal(payloadBytes(cmd.Payload), &p); err != nil {
			return nil, newCmdError(model.ErrCodeValidation, fmt.Sprintf("invalid script.run payload: %v", err), "")
		}
		dir := firstNonEmpty(p.Dir, p.RepoPath)
		if dir == "" && p.Agent != "" {
			dir = d.sessionCheckout(p.Agent)
		}
		if dir == "" {
			dir = d.projectRepo(cmd.ProjectKey)
		}
		switch {
		case dir == "":
			return nil, newCmdError(model.ErrCodeValidation, "script.run needs dir, repo_path, a known agent or a project checked out here", "")
		case (len(p.Command) == 0) == (strings.TrimSpace(p.Shell) == ""):
			return nil, newCmdError(model.ErrCodeValidation, "script.run takes either command (argv) or shell", "")
		}
		if err := guardRisk(p.Command, p.Shell, p.ApprovedR3); err != nil {
			return nil, err
		}
		timeout := commandTimeout(cmd)
		if p.TimeoutSec > 0 {
			timeout = min(timeout, time.Duration(p.TimeoutSec)*time.Second)
		}
		res := runner.RunScript(ctx, runner.ScriptSpec{Dir: dir, Argv: p.Command, Shell: p.Shell, Env: p.Env, Timeout: timeout})
		return ScriptRunResult{OK: res.OK(), ExitCode: res.ExitCode, TimedOut: res.TimedOut, Cancelled: res.Cancelled,
			DurationMS: res.DurationMS, Excerpt: res.Excerpt, Error: res.Err}, nil

	case model.LinkCmdRunnerLaunch:
		var p model.RunnerLaunchPayload
		if err := json.Unmarshal(payloadBytes(cmd.Payload), &p); err != nil {
			return nil, newCmdError(model.ErrCodeValidation, fmt.Sprintf("invalid runner.launch payload: %v", err), "")
		}
		r, err := d.runnerFor(p.Adapter)
		if err != nil {
			return nil, err
		}
		if p.Adapter == runner.AdapterScript {
			shell := ""
			if p.Options["shell"] == "true" && len(p.Command) == 1 {
				shell = p.Command[0]
			}
			if err := guardRisk(p.Command, shell, p.ApprovedR3); err != nil {
				return nil, err
			}
		}
		spec := runner.LaunchSpec{
			RunID: p.RunID, ProjectKey: firstNonEmpty(p.ProjectKey, cmd.ProjectKey), TaskKey: firstNonEmpty(p.TaskKey, cmd.TaskKey),
			Title: p.Title, RepoPath: p.RepoPath, WorktreePath: p.WorktreePath, ParentBranch: p.ParentBranch,
			TaskBranch: p.TaskBranch, StartPoint: p.StartPoint, Provider: p.Provider, Model: p.Model, Effort: p.Effort, Options: p.Options,
			Prompt: p.Prompt, Command: p.Command, Env: p.Env, TimeoutSec: p.TimeoutSec,
		}
		if spec.RunID == 0 {
			spec.RunID = cmd.RunID
		}
		if w := p.WorkerMCP; w != nil && w.Token != "" {
			wm := *w
			if wm.URL == "" {
				wm.URL = d.Client.BaseURL() + wm.Path
			}
			spec.WorkerMCP = &wm
		}
		if spec.RepoPath == "" && spec.WorktreePath == "" {
			spec.RepoPath = d.projectRepo(spec.ProjectKey)
		}
		h, err := r.Launch(ctx, spec)
		if err != nil {
			return nil, runnerError(err)
		}
		if err := d.adoptRunnerWorktree(ctx, r, p.Agent, spec, h); err != nil {
			return nil, err
		}
		return model.RunnerHandle(h), nil

	case model.LinkCmdRunnerInspect, model.LinkCmdRunnerDeliver, model.LinkCmdRunnerCancel:
		var p struct { // the widest of the three: {handle, text, reason}
			model.RunnerDeliverPayload
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(payloadBytes(cmd.Payload), &p); err != nil {
			return nil, newCmdError(model.ErrCodeValidation, fmt.Sprintf("invalid %s payload: %v", cmd.Kind, err), "")
		}
		if p.Handle.ExternalID == "" {
			return nil, newCmdError(model.ErrCodeValidation, cmd.Kind+" needs handle.external_id", "")
		}
		r, err := d.runnerFor(p.Handle.Adapter)
		if err != nil {
			return nil, err
		}
		h := runner.Handle(p.Handle)
		switch cmd.Kind {
		case model.LinkCmdRunnerInspect:
			st, err := r.Inspect(ctx, h)
			if err != nil {
				return nil, runnerError(err)
			}
			return withResumeAt(st, time.Now()), nil
		case model.LinkCmdRunnerDeliver:
			if strings.TrimSpace(p.Text) == "" {
				return nil, newCmdError(model.ErrCodeValidation, "runner.deliver needs text", "")
			}
			if err := r.Deliver(ctx, h, p.Text); err != nil {
				return nil, runnerError(err)
			}
			return model.RunnerDeliverResult{Delivered: true}, nil
		default:
			if err := r.Cancel(ctx, h, p.Reason); err != nil {
				return nil, runnerError(err)
			}
			mode := h.CancelMode
			if mode == "" {
				mode = r.Capabilities(ctx).CancelMode
			}
			return model.RunnerCancelResult{Cancelled: true, CancelMode: mode}, nil
		}

	case model.LinkCmdRunnerProbe:
		return d.ReportCapabilities(ctx)
	}
	return nil, newCmdError("UNSUPPORTED_COMMAND", fmt.Sprintf("unsupported link command %q", cmd.Kind), "")
}

// withResumeAt reads a rate-limited run's reset time from what the provider said, when the
// runner did not report one.
func withResumeAt(st runner.RunStatus, now time.Time) runner.RunStatus {
	if st.State != runner.StateRateLimited || st.ResumeAt != "" {
		return st
	}
	if at, ok := parseResumeAt(st.Excerpt+"\n"+st.Error, now); ok {
		st.ResumeAt = at.UTC().Format(time.RFC3339)
	}
	return st
}

// adoptRunnerWorktree records a worktree the runner created itself (T3 does, from the launch's
// start point) in the git engine as the task branch's worktree with its parent branch, so
// checkpoint, verify, merge and teardown work on it as on one ptm made (PTM-413). If that
// fails the run is stopped: its worktree could never merge.
func (d *Daemon) adoptRunnerWorktree(ctx context.Context, r runner.Runner, agent string, spec runner.LaunchSpec, h runner.Handle) error {
	if spec.WorktreePath != "" || spec.ParentBranch == "" || h.WorktreePath == "" || spec.RepoPath == "" {
		return nil
	}
	_, err := d.GitPrepareWorktree(ctx, agent, linkgit.PrepareWorktreeOptions{
		RepoDir: spec.RepoPath, WorktreeDir: h.WorktreePath, BindExisting: true,
		TaskKey: spec.TaskKey, Branch: h.Branch, ParentBranch: spec.ParentBranch,
	})
	if err == nil {
		return nil
	}
	msg := fmt.Sprintf("could not adopt the runner's worktree %s on %s: %v", h.WorktreePath, h.Branch, err)
	if cerr := r.Cancel(ctx, h, runner.StopSetupFailed); cerr != nil {
		msg += " (stopping the run also failed: " + cerr.Error() + ")"
	} else {
		msg += "; the run was stopped"
	}
	return errors.New(msg)
}

func runnerError(err error) error {
	switch {
	case errors.Is(err, runner.ErrUnsupported):
		return newCmdError("UNSUPPORTED", err.Error(), "")
	case errors.Is(err, runner.ErrUnknownHandle):
		return newCmdError(model.ErrCodeNotFound, err.Error(), "")
	}
	return err
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// projectRepo returns this machine's checkout of project: one an agent here works in, else the
// project's registered root if it exists here.
func (d *Daemon) projectRepo(project string) string {
	if project == "" {
		return ""
	}
	for _, r := range d.knownRepos() {
		if strings.EqualFold(r.ProjectKey, project) {
			return r.RootPath
		}
	}
	return ""
}

// knownRepos lists the repositories this machine has checked out that belong to ptm projects:
// those its agents work in, and the projects' registered roots that exist here.
func (d *Daemon) knownRepos() []model.MachineRepo {
	seen := map[string]bool{}
	var out []model.MachineRepo
	add := func(root, project string) {
		root = canonicalRoot(root)
		if root == "" || project == "" || seen[root] {
			return
		}
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			return
		}
		seen[root] = true
		out = append(out, model.MachineRepo{RootPath: root, ProjectKey: project})
	}
	d.mu.Lock()
	for _, s := range d.sessions {
		add(mainCheckout(firstNonEmpty(s.repo, s.root)), s.project)
	}
	d.mu.Unlock()
	d.cmdMu.Lock()
	projects := d.projects
	d.cmdMu.Unlock()
	for _, p := range projects {
		add(p.RootPath, p.Key)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RootPath < out[j].RootPath })
	return out
}

// mainCheckout is the main checkout of the repository that the checkout at root belongs to: a
// linked worktree is some agent's own. It is root itself when there is no other.
func mainCheckout(root string) string {
	if root == "" {
		return ""
	}
	if _, git := checkout(root); filepath.Base(git) == ".git" {
		return filepath.Dir(git)
	}
	return root
}

// defaultBranch is the branch origin/HEAD names, or "" when the clone does not say.
func defaultBranch(ctx context.Context, root string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/")
}

// Capabilities is this machine's snapshot: its adapters and what they launch, its checkouts,
// and whether it takes dispatched work.
func (d *Daemon) Capabilities(ctx context.Context) model.MachineCapabilities {
	var adapters []runner.Capabilities
	var providers []runner.ProviderOffering
	seen := map[string]bool{}
	for _, r := range d.allRunners() {
		c := r.Capabilities(ctx)
		adapters = append(adapters, c)
		for _, p := range c.Providers {
			if !seen[p.Provider] {
				seen[p.Provider] = true
				providers = append(providers, p)
			}
		}
	}
	repos := d.knownRepos()
	for i := range repos {
		repos[i].DefaultBranch = defaultBranch(ctx, repos[i].RootPath)
	}
	m := model.MachineCapabilities{Machine: d.Machine, OS: runtime.GOOS, Arch: runtime.GOARCH,
		MaxConcurrency: maxDispatchWorkers, DispatchEnabled: !d.NoDispatch}
	m.Adapters, _ = json.Marshal(adapters)
	if providers == nil {
		providers = []runner.ProviderOffering{}
	}
	m.Providers, _ = json.Marshal(providers)
	if repos == nil {
		repos = []model.MachineRepo{}
	}
	m.Repos, _ = json.Marshal(repos)
	return m
}

// ReportCapabilities sends the snapshot to the server. The reply lists the projects' roots; if
// that reveals checkouts the snapshot missed, it sends the snapshot once more.
func (d *Daemon) ReportCapabilities(ctx context.Context) (model.MachineCapabilities, error) {
	var last model.MachineCapabilities
	for try := 0; try < 2; try++ {
		m := d.Capabilities(ctx)
		var reply model.LinkCapabilitiesReply
		if err := d.Client.call(ctx, "/v1/link/capabilities", 15*time.Second, m, &reply); err != nil {
			return m, err
		}
		last = reply.Machine
		d.cmdMu.Lock()
		d.projects = reply.Projects
		d.cmdMu.Unlock()
		if len(d.knownRepos()) <= countRepos(m.Repos) {
			break
		}
	}
	return last, nil
}

func countRepos(raw json.RawMessage) int {
	var r []model.MachineRepo
	_ = json.Unmarshal(raw, &r)
	return len(r)
}

// reportCapabilitiesLoop reports the snapshot when the stream connects (kick) and every
// capabilitiesEvery while connected.
func (d *Daemon) reportCapabilitiesLoop(ctx context.Context) {
	t := time.NewTicker(capabilitiesEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.capsKick:
		case <-t.C:
			d.mu.Lock()
			online := d.online
			d.mu.Unlock()
			if !online {
				continue
			}
		}
		if strings.TrimSpace(d.Client.Server) == "" {
			continue
		}
		if _, err := d.ReportCapabilities(ctx); err != nil && ctx.Err() == nil {
			d.Logf("capabilities: %v", err)
		}
	}
}

// kickCapabilities asks reportCapabilitiesLoop to report now.
func (d *Daemon) kickCapabilities() {
	select {
	case d.capsKick <- struct{}{}:
	default:
	}
}
