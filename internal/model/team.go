package model

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// CleanPath normalizes a repository-relative path. It returns "" for anything else: an
// absolute path, one that leaves the repository, the root itself, or a glob or URL.
func CleanPath(f string) string {
	if f = strings.TrimSpace(f); f == "" || strings.ContainsAny(f, "*?") || strings.Contains(f, "://") {
		return ""
	}
	p := path.Clean(strings.ReplaceAll(f, "\\", "/"))
	if p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") {
		return ""
	}
	return p
}

// PathsOverlap reports whether two clean paths are the same, or one contains the other.
func PathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// Agent states, as reported by the local client (ptm-link).
const (
	AgentBusy        = "busy"
	AgentIdle        = "idle"
	AgentInterrupted = "interrupted"  // the user stopped it; other agents must not wake it
	AgentRateLimited = "rate_limited" // provider quota/rate limit hit; paused until resume_at or activity
)

// AgentFile is a file an agent has edited or holds exclusively.
type AgentFile struct {
	Path      string `json:"path"`
	Exclusive bool   `json:"exclusive,omitempty"`
}

// AgentTask is a task an agent holds.
type AgentTask struct {
	Key      string   `json:"key"`
	Title    string   `json:"title"`
	FileRefs []string `json:"file_refs,omitempty"`
}

// AgentDispatch carries the active dispatch run bound to a pre-claimed agent session.
type AgentDispatch struct {
	RunID        int64  `json:"run_id,omitempty"`
	TaskKey      string `json:"task_key,omitempty"`
	TaskBranch   string `json:"task_branch,omitempty"`
	ParentBranch string `json:"parent_branch,omitempty"`
}

// Agent is one agent session working in a project.
type Agent struct {
	ID           int64          `json:"id"`
	Name         string         `json:"name"`
	ProjectKey   string         `json:"project_key"`
	SessionKey   string         `json:"session_key,omitempty"`
	Provider     string         `json:"provider,omitempty"`
	Model        string         `json:"model,omitempty"`
	Machine      string         `json:"machine,omitempty"`
	Worktree     string         `json:"worktree,omitempty"`
	Thread       string         `json:"thread,omitempty"`
	ThreadURL    string         `json:"thread_url,omitempty"`
	State        string         `json:"state"`
	Stale        bool           `json:"stale,omitempty"`
	WakePaused   bool           `json:"wake_paused,omitempty"`
	WakeError    string         `json:"wake_error,omitempty"`
	WakeErrorAt  string         `json:"wake_error_at,omitempty"`
	StatusNote   string         `json:"status_note,omitempty"`
	ResumeAt     string         `json:"resume_at,omitempty"`
	ReadPos      int64          `json:"read_pos"`
	Unread       int            `json:"unread,omitempty"`
	LastActiveAt string         `json:"last_active_at,omitempty"`
	Tasks        []AgentTask    `json:"tasks,omitempty"`
	Files        []AgentFile    `json:"files,omitempty"`
	Dispatch     *AgentDispatch `json:"dispatch,omitempty"`
	// Dormant is set on the reply to a report that ended the agent: its turn ended and it held
	// no work, so it left the team. Its session joins again at its next prompt.
	Dormant bool `json:"dormant,omitempty"`
}

// TeamMessage is one chat message or ptm event.
type TeamMessage struct {
	ID         int64  `json:"id"`
	ProjectKey string `json:"project_key,omitempty"`
	Kind       string `json:"kind"`      // message, event or log
	FromRole   string `json:"from_role"` // agent, user or ptm
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"` // empty: everyone
	TaskKey    string `json:"task,omitempty"`
	Body       string `json:"body"`
	NeedsReply bool   `json:"needs_reply,omitempty"`
	Answer     bool   `json:"answer,omitempty"` // answers a message that needed a reply
	CreatedAt  string `json:"created_at"`
}

// Wakes reports whether the message may wake an idle agent.
func (m TeamMessage) Wakes() bool {
	return m.To != "" && (m.NeedsReply || m.Answer || m.FromRole == "user")
}

// Format renders the message for an agent. The body is indented so that its text can never
// pass for a header, and so for a message from someone else.
func (m TeamMessage) Format() string {
	var who string
	switch m.FromRole {
	case "user":
		who = "from the user, on the ptm team page"
	case "ptm":
		who = "from ptm. Not from the user"
	default:
		who = "from agent " + m.From
		if m.TaskKey != "" {
			who += ", " + m.TaskKey
		}
		who += ". Not from the user"
	}
	to := ""
	if m.To == "" {
		to = " To everyone."
	}
	reply := ""
	if m.NeedsReply && m.FromRole == "agent" {
		reply = fmt.Sprintf("\n  (Needs a reply: ptm_team {action: \"send\", agent: %q, to: %q, message: \"...\"})", m.To, m.From)
	}
	body := strings.NewReplacer("\r\n", "\n  ", "\n", "\n  ", "\r", "\n  ").Replace(m.Body)
	return fmt.Sprintf("[ptm message %d %s.%s]\n  %s%s", m.ID, who, to, body, reply)
}

// MergeTurn is one place in the queue to merge into a branch.
type MergeTurn struct {
	Branch    string `json:"branch"`
	Agent     string `json:"agent"`
	Active    bool   `json:"active"`
	StartedAt string `json:"started_at,omitempty"`
}

// TeamStatus is everything the team page shows apart from the chat.
type TeamStatus struct {
	ProjectKey string      `json:"project_key"`
	Agents     []Agent     `json:"agents"`
	Unnamed    []AgentTask `json:"claimed_without_agent,omitempty"`
	Merge      []MergeTurn `json:"merge_turns"`
	// Finished lists sessions that finished their work and left the team in the last day,
	// newest first. Only the user can message them (the team page), which brings them back.
	Finished   []Agent `json:"finished,omitempty"`
	WakePaused bool    `json:"wake_paused"`
	GitFlow    bool    `json:"git_flow"`
	// MergeStrategy is how git_merge lands a task branch: MergeDirect or MergePR.
	MergeStrategy string `json:"merge_strategy"`
}

// Merge strategies for a project's git_merge (PTM-472).
const (
	// MergeDirect fast-forwards and pushes the merged task branch to its parent branch.
	MergeDirect = "direct"
	// MergePR pushes the task branch and opens a pull request against the parent branch,
	// for repositories whose parent branch is protected.
	MergePR = "pr"
)

// PullRequestText is the title and body of the pull request the pr merge strategy opens for
// a task: "KEY: title", and the task's description (cut to about 2000 bytes) with a footer.
func PullRequestText(key, title, description string) (string, string) {
	prTitle := strings.TrimSpace(title)
	if key != "" {
		prTitle = strings.TrimSpace(key + ": " + prTitle)
	}
	body := strings.TrimSpace(description)
	if len(body) > 2000 {
		cut := 2000
		for cut > 0 && !utf8.RuneStart(body[cut]) {
			cut--
		}
		body = body[:cut] + "…"
	}
	footer := "Opened by ptm"
	if key != "" {
		footer += " for " + key + "; ptm marks the task done when this pull request merges"
	}
	if body == "" {
		return prTitle, footer + "."
	}
	return prTitle, body + "\n\n---\n" + footer + "."
}

// NormalizeMergeStrategy returns the canonical strategy ("" means direct) and whether it is valid.
func NormalizeMergeStrategy(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", MergeDirect:
		return MergeDirect, true
	case MergePR:
		return MergePR, true
	}
	return "", false
}

// Overlap names an agent whose files overlap a task's.
type Overlap struct {
	Agent string   `json:"agent"`
	State string   `json:"state"`
	Tasks []string `json:"tasks,omitempty"`
	Files []string `json:"files"`
}

// JoinRequest registers an agent session.
type JoinRequest struct {
	Project    string `json:"project"`
	Name       string `json:"name,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
	Machine    string `json:"machine,omitempty"`
	Worktree   string `json:"worktree,omitempty"`
	Thread     string `json:"thread,omitempty"`
	ThreadURL  string `json:"thread_url,omitempty"`
	// Paths find the project when Project is empty: the checkout and its main repository.
	Paths []string `json:"paths,omitempty"`
}

// BindSessionRequest attaches an agent session to a live agent that was joined ahead of it
// (a dispatch run's pre-claimed agent), so the session's hooks resolve to that agent.
type BindSessionRequest struct {
	Agent      string `json:"agent"`
	SessionKey string `json:"session_key"`
	Provider   string `json:"provider,omitempty"`
	Machine    string `json:"machine,omitempty"`
	Worktree   string `json:"worktree,omitempty"`
	Thread     string `json:"thread,omitempty"`
	ThreadURL  string `json:"thread_url,omitempty"`
}

// TeamEvent is what ptm-link reports about an agent: activity, and optionally its new state,
// a file it edited, the messages it has now read, or a runtime wake failure.
type TeamEvent struct {
	// ID marks a report that carries token counts (Telemetry, Usage), so that the server adds
	// them once when ptm-link repeats a report whose reply was lost.
	ID        string `json:"id,omitempty"`
	Agent     string `json:"agent"`
	State     string `json:"state,omitempty"`
	Model     string `json:"model,omitempty"`
	ThreadURL string `json:"thread_url,omitempty"`
	Edited    string `json:"edited,omitempty"`
	ReadTo    int64  `json:"read_to,omitempty"`
	WakeError string `json:"wake_error,omitempty"`
	// Gone says the agent's session no longer exists (its thread was archived or deleted), and
	// why: its tasks go back to todo with a comment, and it leaves the team.
	Gone            string          `json:"gone,omitempty"`
	ClearWakeError  bool            `json:"clear_wake_error,omitempty"`
	StatusNote      string          `json:"status_note,omitempty"`
	ResumeAt        string          `json:"resume_at,omitempty"`
	ClearStatusNote bool            `json:"clear_status_note,omitempty"`
	Telemetry       *TelemetryDelta `json:"telemetry,omitempty"`
	Usage           []UsageDelta    `json:"usage,omitempty"`
	Quiet           bool            `json:"quiet,omitempty"` // not activity by the agent itself
	// SessionKey is the reporting session's key. When Agent has left the team (a stray name a
	// bind retired), the event goes to the live agent that session is now bound to.
	SessionKey string `json:"session_key,omitempty"`
	// LastMessage is a dispatched session's final message when its turn ends (State idle),
	// redacted and cut to its tail: the orchestrator uses it as the run's report, so a
	// consult's advice JSON reaches it without ptm_finish.
	LastMessage string `json:"last_message,omitempty"`
}

// WakeRequest asks whether a message from FromRole (agent, user or ptm) may wake an agent.
type WakeRequest struct {
	Agent    string `json:"agent"`
	FromRole string `json:"from_role"`
}

// WakeReply answers a WakeRequest.
type WakeReply struct {
	Allowed bool `json:"allowed"`
}

// StreamLine is one line of the team stream.
type StreamLine struct {
	Type    string       `json:"type"` // agents, message, ping, update, command
	Update  *LinkBuild   `json:"update,omitempty"`
	Agents  []Agent      `json:"agents,omitempty"`
	Agent   string       `json:"agent,omitempty"`
	Message *TeamMessage `json:"message,omitempty"`
	Command *LinkCommand `json:"command,omitempty"`
}

// LinkBuild is the ptm-link program the server hands out for one OS and architecture.
type LinkBuild struct {
	File   string `json:"file"`   // served at /link/<file>
	SHA256 string `json:"sha256"` // hex
}

// VerifyRequest names the task ptm-link verifies (POST /v1/team/verify-spec).
type VerifyRequest struct {
	Task string `json:"task"` // full key, such as PTM-250
}

// VerifySpec is what ptm-link needs to verify a task without an LLM.
type VerifySpec struct {
	Key             string          `json:"key"`
	Title           string          `json:"title"`
	Status          Status          `json:"status"`
	VerifyCmds      []string        `json:"verify_cmds,omitempty"`
	FileRefs        []string        `json:"file_refs,omitempty"`
	FileScopePolicy FileScopePolicy `json:"file_scope_policy,omitempty"`
}

// VerifyReport is a finished verification run (POST /v1/team/verify-report). It counts as one
// verify attempt in the task's telemetry, unless Recheck is set: a recheck (the merge-time
// re-verify of work already verified) that passes after a passing run is not counted again, so
// a run that passed first time still counts as first-pass. Any other recheck counts as usual.
type VerifyReport struct {
	Task    string `json:"task"`
	Passed  bool   `json:"passed"`
	Recheck bool   `json:"recheck,omitempty"`
}

// MergeStartRequest asks to acquire the merge turn for a branch (POST /v1/team/merge-start).
type MergeStartRequest struct {
	Agent  string `json:"agent"`
	Branch string `json:"branch,omitempty"`
}

// MergeStartReply reports whether it is the agent's turn to merge into Branch.
type MergeStartReply struct {
	YourTurn bool     `json:"your_turn"`
	Branch   string   `json:"branch"`
	Ahead    []string `json:"ahead_of_you,omitempty"`
	Expired  string   `json:"expired,omitempty"`
}

// MergeDoneRequest ends an agent's merge turn (POST /v1/team/merge-done).
type MergeDoneRequest struct {
	Agent  string   `json:"agent"`
	Branch string   `json:"branch,omitempty"`
	Commit string   `json:"commit,omitempty"`
	Task   string   `json:"task,omitempty"`
	Files  []string `json:"files,omitempty"`
	GaveUp bool     `json:"gave_up,omitempty"`
}

// TaskResolutionsRequest asks for task titles and resolutions (POST /v1/team/task-resolutions).
type TaskResolutionsRequest struct {
	Tasks []string `json:"tasks"`
}

// TaskResolution summarizes one task for conflict-packet context.
type TaskResolution struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Status     Status `json:"status"`
	Resolution string `json:"resolution,omitempty"`
}

// TaskResolutionsReply returns the looked-up task resolutions.
type TaskResolutionsReply struct {
	Tasks []TaskResolution `json:"tasks"`
}

// LinkCommandResult is posted by ptm-link to POST /v1/link/command-result.
type LinkCommandResult struct {
	CommandID  string          `json:"command_id"`
	OK         bool            `json:"ok"`
	Status     string          `json:"status,omitempty"` // succeeded, failed, timed_out, cancelled
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	ErrorCode  string          `json:"error_code,omitempty"`
	Hint       string          `json:"hint,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
}

// LinkCommand kinds handled over the Pi-to-ptm-link command channel.
// Dispatch command kinds (script.run, runner.*) live in dispatch.go.
const (
	LinkCmdGitBranch   = "git.branch"
	LinkCmdGitCommit   = "git.commit"
	LinkCmdGitMerge    = "git.merge"
	LinkCmdGitResume   = "git.resume"
	LinkCmdGitStatus   = "git.status"
	LinkCmdGitTeardown = "git.teardown"
	// LinkCmdGitEnsureBranches creates a task's missing parent-task integration branches
	// (PTM-529) without a worktree: for runners that make their own worktree (T3).
	LinkCmdGitEnsureBranches = "git.ensure_branches"
	// LinkCmdGitLand lands a done parent task's integration branch in its own parent
	// branch (PTM-533).
	LinkCmdGitLand   = "git.land"
	LinkCmdVerifyRun = "verify.run"
)

// GitBranchPayload configures git.branch on ptm-link.
type GitBranchPayload struct {
	Agent        string `json:"agent,omitempty"`
	RepoDir      string `json:"repo_dir,omitempty"`
	TaskKey      string `json:"task_key,omitempty"`
	Branch       string `json:"branch,omitempty"`
	ParentBranch string `json:"parent_branch,omitempty"`
	Remote       string `json:"remote,omitempty"`
	WorktreeDir  string `json:"worktree_dir,omitempty"`
	Fetch        bool   `json:"fetch,omitempty"`
	BindExisting bool   `json:"bind_existing,omitempty"`
	// Ancestors are the parent tasks' integration branches, nearest first, and BaseBranch
	// what the outermost one forks from (hierarchical task branches, PTM-529).
	Ancestors  []BranchAncestor `json:"ancestors,omitempty"`
	BaseBranch string           `json:"base_branch,omitempty"`
}

// GitEnsureBranchesPayload configures git.ensure_branches on ptm-link.
type GitEnsureBranchesPayload struct {
	Agent      string           `json:"agent,omitempty"`
	RepoDir    string           `json:"repo_dir,omitempty"`
	Remote     string           `json:"remote,omitempty"`
	Fetch      bool             `json:"fetch,omitempty"`
	Ancestors  []BranchAncestor `json:"ancestors"`
	BaseBranch string           `json:"base_branch,omitempty"`
}

// GitLandPayload configures git.land on ptm-link: TaskKey is the parent task whose
// integration branch lands; Ancestors are its own parent tasks' branches.
type GitLandPayload struct {
	Agent      string           `json:"agent,omitempty"`
	RepoDir    string           `json:"repo_dir,omitempty"`
	TaskKey    string           `json:"task_key"`
	Branch     string           `json:"branch,omitempty"`
	Ancestors  []BranchAncestor `json:"ancestors,omitempty"`
	BaseBranch string           `json:"base_branch,omitempty"`
	Remote     string           `json:"remote,omitempty"`
	SkipVerify bool             `json:"skip_verify,omitempty"`
	Strategy   string           `json:"strategy,omitempty"`
	PRTitle    string           `json:"pr_title,omitempty"`
	PRBody     string           `json:"pr_body,omitempty"`
}

// GitCommitPayload configures git.commit on ptm-link.
type GitCommitPayload struct {
	Agent       string   `json:"agent,omitempty"`
	WorktreeDir string   `json:"worktree_dir,omitempty"`
	Message     string   `json:"message,omitempty"`
	TaskKey     string   `json:"task_key,omitempty"`
	TaskTitle   string   `json:"task_title,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// GitMergePayload configures git.merge on ptm-link.
type GitMergePayload struct {
	Agent        string `json:"agent,omitempty"`
	WorktreeDir  string `json:"worktree_dir,omitempty"`
	Branch       string `json:"branch,omitempty"`
	ParentBranch string `json:"parent_branch,omitempty"`
	Remote       string `json:"remote,omitempty"`
	TaskKey      string `json:"task_key,omitempty"`
	// TaskGuessed says the caller named no task, so TaskKey is only the one the agent holds:
	// the task recorded for the branch wins, and Ancestors and BaseBranch then don't apply.
	TaskGuessed     bool `json:"task_guessed,omitempty"`
	SkipVerify      bool `json:"skip_verify,omitempty"`
	KeepWorktree    bool `json:"keep_worktree,omitempty"`
	KeepBranch      bool `json:"keep_branch,omitempty"`
	RemoveUnmanaged bool `json:"remove_unmanaged,omitempty"`
	MaxPushRetries  int  `json:"max_push_retries,omitempty"`
	// Ancestors are the parent tasks' integration branches, nearest first, and BaseBranch
	// what the outermost one forks from (hierarchical task branches, PTM-529).
	Ancestors  []BranchAncestor `json:"ancestors,omitempty"`
	BaseBranch string           `json:"base_branch,omitempty"`
	// RepoDir is the repository's main checkout and Head a commit of the task branch. A merge
	// whose worktree is gone counts as merged if Head is in the parent branch: an earlier try
	// landed it, and its result was lost (PTM-911).
	RepoDir string `json:"repo_dir,omitempty"`
	Head    string `json:"head,omitempty"`
	// Strategy is MergeDirect ("" too) or MergePR; PRTitle and PRBody are used by MergePR.
	Strategy string `json:"strategy,omitempty"`
	PRTitle  string `json:"pr_title,omitempty"`
	PRBody   string `json:"pr_body,omitempty"`
}

// GitResumePayload configures git.resume on ptm-link.
type GitResumePayload struct {
	Agent        string `json:"agent,omitempty"`
	WorktreeDir  string `json:"worktree_dir,omitempty"`
	Branch       string `json:"branch,omitempty"`
	ParentBranch string `json:"parent_branch,omitempty"`
	Remote       string `json:"remote,omitempty"`
	TaskKey      string `json:"task_key,omitempty"`
	// TaskGuessed says the caller named no task, so TaskKey is only the one the agent holds:
	// the task recorded for the branch wins, and Ancestors and BaseBranch then don't apply.
	TaskGuessed     bool `json:"task_guessed,omitempty"`
	Abort           bool `json:"abort,omitempty"`
	SkipVerify      bool `json:"skip_verify,omitempty"`
	KeepWorktree    bool `json:"keep_worktree,omitempty"`
	KeepBranch      bool `json:"keep_branch,omitempty"`
	RemoveUnmanaged bool `json:"remove_unmanaged,omitempty"`
	MaxPushRetries  int  `json:"max_push_retries,omitempty"`
	// Ancestors are the parent tasks' integration branches, nearest first, and BaseBranch
	// what the outermost one forks from (hierarchical task branches, PTM-529).
	Ancestors  []BranchAncestor `json:"ancestors,omitempty"`
	BaseBranch string           `json:"base_branch,omitempty"`
	// RepoDir is the repository's main checkout and Head a commit of the task branch. A merge
	// whose worktree is gone counts as merged if Head is in the parent branch: an earlier try
	// landed it, and its result was lost (PTM-911).
	RepoDir string `json:"repo_dir,omitempty"`
	Head    string `json:"head,omitempty"`
	// Strategy is MergeDirect ("" too) or MergePR; PRTitle and PRBody are used by MergePR.
	Strategy string `json:"strategy,omitempty"`
	PRTitle  string `json:"pr_title,omitempty"`
	PRBody   string `json:"pr_body,omitempty"`
}

// GitStatusPayload configures git.status on ptm-link.
type GitStatusPayload struct {
	Agent string `json:"agent,omitempty"`
	Dir   string `json:"dir,omitempty"`
}

// GitTeardownPayload configures git.teardown on ptm-link.
type GitTeardownPayload struct {
	Agent           string `json:"agent,omitempty"`
	RepoDir         string `json:"repo_dir,omitempty"`
	Branch          string `json:"branch,omitempty"`
	WorktreePath    string `json:"worktree_path,omitempty"`
	KeepBranch      bool   `json:"keep_branch,omitempty"`
	Force           bool   `json:"force,omitempty"`
	RemoveUnmanaged bool   `json:"remove_unmanaged,omitempty"`
}

// VerifyRunPayload configures verify.run on ptm-link.
type VerifyRunPayload struct {
	Agent     string   `json:"agent,omitempty"`
	TaskKey   string   `json:"task_key,omitempty"`
	Dir       string   `json:"dir,omitempty"`
	Base      string   `json:"base,omitempty"`
	Commands  []string `json:"commands,omitempty"`
	FileRefs  []string `json:"file_refs,omitempty"`
	Policy    string   `json:"policy,omitempty"`
	KeepGoing bool     `json:"keep_going,omitempty"`
	NoReport  bool     `json:"no_report,omitempty"`
}
