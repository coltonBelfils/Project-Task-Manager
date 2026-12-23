package store

import (
	"context"
	"fmt"
	"sort"

	"ptm/internal/model"
)

// ListProjectAttempts returns recent execution attempts for a project (or across all non-archived projects).
func (s *Store) ListProjectAttempts(ctx context.Context, projectKey string, allProjects bool, limit int) ([]model.TaskAttempt, error) {
	var out []model.TaskAttempt
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE " + ownedBy
		args := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where += " AND ta.project_id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
		}
		q := `
			SELECT ` + taskAttemptSelectCols + `
			FROM task_attempts ta
			JOIN projects p ON p.id = ta.project_id
			LEFT JOIN tasks t ON t.id = ta.task_id
			` + where + `
			ORDER BY ta.started_at DESC, ta.id DESC
		`
		if limit > 0 {
			q += " LIMIT ?"
			args = append(args, limit)
		}
		var err error
		out, err = queryTaskAttemptsTx(ctx, tx, q, args...)
		if err != nil {
			return err
		}
		return priceAttemptsTx(ctx, tx, out)
	})
	return out, err
}

// effAcc accumulates one EfficiencyStats group.
type effAcc struct {
	s      model.EfficiencyStats
	tasks  map[int64]bool
	closed int
}

func (a *effAcc) add(taskID int64, outcome string, open bool, a2 attemptMeasures) {
	if a.tasks == nil {
		a.tasks = map[int64]bool{}
	}
	s := &a.s
	s.Attempts++
	a.tasks[taskID] = true
	switch outcome {
	case model.AttemptDone:
		s.Done++
	case model.AttemptReleased:
		s.Releases++
	}
	if !open {
		a.closed++
	}
	if a2.escalated {
		s.Escalated++
	}
	if a2.verifyAttempts > 0 {
		s.Verified++
		if a2.verifyAttempts == 1 && a2.verifyPassed {
			s.FirstPass++
		}
	}
	s.DurationMs += a2.duration
	s.InputTokens += a2.in
	s.OutputTokens += a2.out
	s.CachedTokens += a2.cached
}

func (a *effAcc) stats() model.EfficiencyStats {
	s := a.s
	s.Tasks = len(a.tasks)
	s.Retries = s.Attempts - s.Tasks
	rate := func(n, d int) *float64 {
		if d == 0 {
			return nil
		}
		r := float64(int(float64(n)/float64(d)*1000+0.5)) / 1000
		return &r
	}
	s.FirstPassRate = rate(s.FirstPass, s.Verified)
	s.DoneRate = rate(s.Done, a.closed)
	if s.Done > 0 {
		s.TokensPerDone = (s.InputTokens + s.OutputTokens) / int64(s.Done)
	}
	return s
}

type attemptMeasures struct {
	duration, in, out, cached int64
	verifyAttempts            int
	verifyPassed, escalated   bool
}

// EfficiencyReport aggregates task attempt telemetry for a project (or all non-archived
// projects) by task difficulty and provider/model: first-pass verification rate, retries,
// releases, escalations, and token and duration totals.
func (s *Store) EfficiencyReport(ctx context.Context, projectKey string, allProjects bool) (model.EfficiencyReport, error) {
	type key struct {
		diff                    model.Difficulty
		provider, model, effort string
		band                    int // -1 = not dispatched
	}
	total := &effAcc{}
	var usage []model.UsageDelta
	groups := map[key]*effAcc{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE " + ownedBy
		args := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where += " AND ta.project_id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
		}
		var projectID int64
		if !allProjects {
			projectID = args[len(args)-1].(int64)
		}
		var err error
		if usage, err = modelUsageTx(ctx, tx, projectID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT ta.task_id, ta.task_difficulty, ta.provider, ta.model, ta.effort, COALESCE(ta.band, -1), ta.outcome, ta.ended_at IS NULL,
			       ta.duration_ms, ta.input_tokens, ta.output_tokens, ta.cached_tokens,
			       ta.verify_attempts, COALESCE(ta.verify_passed, 0), ta.escalated
			FROM task_attempts ta
			JOIN projects p ON p.id = ta.project_id
			`+where, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				taskID                 int64
				diff, prov, mod, outc  string
				effort                 string
				band                   int
				open, passed, escalate int
				m                      attemptMeasures
			)
			if err := rows.Scan(&taskID, &diff, &prov, &mod, &effort, &band, &outc, &open, &m.duration, &m.in, &m.out, &m.cached,
				&m.verifyAttempts, &passed, &escalate); err != nil {
				return err
			}
			m.verifyPassed, m.escalated = passed != 0, escalate != 0
			k := key{model.Difficulty(diff), prov, mod, effort, band}
			g := groups[k]
			if g == nil {
				g = &effAcc{}
				groups[k] = g
			}
			g.add(taskID, outc, open != 0, m)
			total.add(taskID, outc, open != 0, m)
		}
		return rows.Err()
	})
	if err != nil {
		return model.EfficiencyReport{}, err
	}
	rep := model.EfficiencyReport{EfficiencyStats: total.stats(), Rows: []model.EfficiencyRow{}, Usage: usage}
	for k, g := range groups {
		row := model.EfficiencyRow{Difficulty: k.diff, Provider: k.provider, Model: k.model, Effort: k.effort, EfficiencyStats: g.stats()}
		if k.band >= 0 {
			b := k.band
			row.Band = &b
		}
		rep.Rows = append(rep.Rows, row)
	}
	rank := func(d model.Difficulty) int {
		for i, v := range model.ValidDifficulties {
			if v == d {
				return i
			}
		}
		return len(model.ValidDifficulties)
	}
	sort.Slice(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if rank(a.Difficulty) != rank(b.Difficulty) {
			return rank(a.Difficulty) < rank(b.Difficulty)
		}
		if a.Attempts != b.Attempts {
			return a.Attempts > b.Attempts
		}
		return a.Provider+"/"+a.Model+"/"+a.Effort+"/"+bandLabel(a.Band) < b.Provider+"/"+b.Model+"/"+b.Effort+"/"+bandLabel(b.Band)
	})
	return rep, nil
}

func bandLabel(b *int) string {
	if b == nil {
		return "-"
	}
	return fmt.Sprint(*b)
}
