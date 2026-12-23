package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

const (
	// claimStaleAfter is how long an agent can be inactive before others may take its tasks.
	claimStaleAfter = 2 * time.Hour
	// mergeTurnExpiry is how long an inactive agent keeps the merge turn.
	mergeTurnExpiry = 15 * time.Minute
	// agentHiddenAfter hides inactive agents that hold nothing; agentGoneAfter frees their name.
	agentHiddenAfter = 24 * time.Hour
	agentGoneAfter   = 7 * 24 * time.Hour
	// idleGrace is how long an idle agent that holds no work may stay before the sweep ends it
	// (its own idle report ends it at once); it covers a join racing its first claim.
	idleGrace = 2 * time.Minute
	// nameCooldown keeps a new agent from taking a name that a session left so recently that it
	// may still be using it.
	nameCooldown     = time.Hour
	messageRetention = 30 * 24 * time.Hour
	// maxWakesPerHour is the runaway guard on agents waking one agent.
	maxWakesPerHour = 60
	maxMessageRunes = 4000
	defaultBranch   = "main"
)

type agentCtxKey struct{}

// WithAgent names the agent a context acts as, for claims, authorship and discovered_from.
func WithAgent(ctx context.Context, name string) context.Context {
	if name = strings.TrimSpace(name); name == "" {
		return ctx
	}
	return context.WithValue(ctx, agentCtxKey{}, name)
}

// AgentFrom returns the agent name set by WithAgent, or "".
func AgentFrom(ctx context.Context) string {
	name, _ := ctx.Value(agentCtxKey{}).(string)
	return name
}

func ago(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return "at an unknown time"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
}

// FormatAgo formats an RFC3339Nano timestamp as a human-readable relative age.
func FormatAgo(ts string) string { return ago(ts) }

func formatUntilAt(ts string, now time.Time) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	d := t.Sub(now)
	switch {
	case d <= 0:
		return "now"
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	default:
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m == 0 {
			return fmt.Sprintf("in %dh", h)
		}
		return fmt.Sprintf("in %dh %dm", h, m)
	}
}

// FormatUntil formats an RFC3339Nano future timestamp as a human-readable countdown.
func FormatUntil(ts string) string { return formatUntilAt(ts, time.Now()) }

func projectIDTx(ctx context.Context, tx *Tx, key string) (int64, error) {
	p, err := resolveProjectTx(ctx, tx, key)
	return p.ID, err
}

// TeamStatus returns who is working in a project, the merge queue and the team settings.
func (s *Store) TeamStatus(ctx context.Context, project string) (model.TeamStatus, error) {
	out := model.TeamStatus{Merge: []model.MergeTurn{}}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		out.ProjectKey = p.Key
		if out.Agents, err = listAgentsTx(ctx, tx, p.Key); err != nil {
			return err
		}
		if out.Unnamed, err = unnamedInProgressLeavesTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.Finished, err = finishedAgentsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.WakePaused, out.GitFlow, out.MergeStrategy, err = teamSettingsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.PendingLandings, err = pendingLandingsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		turns, err := mergeTurnsTx(ctx, tx, p.ID)
		for _, t := range turns {
			out.Merge = append(out.Merge, t.MergeTurn)
		}
		return err
	})
	return out, err
}

func teamSettingsTx(ctx context.Context, tx *Tx, projectID int64) (wakePaused, gitFlow bool, mergeStrategy string, err error) {
	gitFlow = true
	mergeStrategy = model.MergeDirect
	err = tx.QueryRowContext(ctx, `SELECT wake_paused, git_flow, merge_strategy FROM project_settings WHERE project_id = ?`, projectID).Scan(&wakePaused, &gitFlow, &mergeStrategy)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// MergeStrategy returns the project's merge strategy (model.MergeDirect or model.MergePR).
func (s *Store) MergeStrategy(ctx context.Context, project string) (string, error) {
	strategy := model.MergeDirect
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		_, _, strategy, err = teamSettingsTx(ctx, tx, p.ID)
		return err
	})
	return strategy, err
}

// SetTeamSettings changes a project's team settings; nil leaves one as it is. Each value
// that actually changes is logged as team_settings_changed with its old and new value.
func (s *Store) SetTeamSettings(ctx context.Context, project string, wakePaused, gitFlow *bool, mergeStrategy *string, actorRole model.OwnerRole, actorName string) error {
	var newStrategy string
	if mergeStrategy != nil {
		v, ok := model.NormalizeMergeStrategy(*mergeStrategy)
		if !ok {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid merge_strategy %q", *mergeStrategy),
				"Use direct (push the merge to the parent branch) or pr (open a pull request).")
		}
		newStrategy = v
	}
	return s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveWritableProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		w, g, m, err := teamSettingsTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		changes := map[string]any{}
		var strategyChange []string
		if mergeStrategy != nil && newStrategy != m {
			changes["merge_strategy"] = map[string]string{"from": m, "to": newStrategy}
			strategyChange = []string{m, newStrategy}
			m = newStrategy
		}
		if wakePaused != nil && *wakePaused != w {
			changes["wake_paused"] = map[string]bool{"from": w, "to": *wakePaused}
			w = *wakePaused
		}
		if gitFlow != nil && *gitFlow != g {
			changes["git_flow"] = map[string]bool{"from": g, "to": *gitFlow}
			g = *gitFlow
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_settings(project_id, wake_paused, git_flow, merge_strategy) VALUES (?, ?, ?, ?)
			ON CONFLICT(project_id) DO UPDATE SET wake_paused = excluded.wake_paused, git_flow = excluded.git_flow,
			merge_strategy = excluded.merge_strategy`, p.ID, w, g, m); err != nil {
			return err
		}
		if len(changes) == 0 {
			return nil
		}
		role, name := normalizeActor(actorRole, actorName)
		if err := logActivityTx(ctx, tx, p.ID, nil, role, name, "team_settings_changed", changes); err != nil {
			return err
		}
		var lines []string
		for _, k := range []string{"git_flow", "wake_paused"} {
			if c, ok := changes[k].(map[string]bool); ok {
				lines = append(lines, fmt.Sprintf("- %s: %t → %t", k, c["from"], c["to"]))
			}
		}
		if strategyChange != nil {
			lines = append(lines, fmt.Sprintf("- merge_strategy: %s → %s", strategyChange[0], strategyChange[1]))
		}
		return s.flagAgentChangeTx(ctx, tx, p.Key, role, name, "team settings", "Changed team settings:\n"+strings.Join(lines, "\n"))
	})
}

type (
	systemCtxKey       struct{}
	byUserCtxKey       struct{}
	orchestratorCtxKey struct{}
)
