package store

import (
	"context"
	"sort"

	"ptm/internal/model"
)

// costReportTierChanges is how many tier moves a cost report lists.
const costReportTierChanges = 50

func addUSD(dst **float64, v float64) {
	if *dst == nil {
		*dst = new(float64)
	}
	**dst += v
}

func addCostAttempt(s *model.CostRowStats, a model.TaskAttempt) {
	s.Attempts++
	if a.Outcome == model.AttemptDone {
		s.Done++
	}
	s.InputTokens += a.InputTokens
	s.OutputTokens += a.OutputTokens
	s.CachedTokens += a.CachedTokens
	s.CacheWriteTokens += a.CacheWriteTokens
	switch a.CostBasis {
	case model.CostReported:
		addUSD(&s.ReportedUSD, *a.CostUSD)
	case model.CostEstimate:
		addUSD(&s.EstimatedUSD, *a.CostUSD)
	case model.CostUnpriced:
		s.Unpriced++
	}
}

func finishCostStats(s *model.CostRowStats) {
	if s.Done == 0 || (s.ReportedUSD == nil && s.EstimatedUSD == nil) {
		return
	}
	var total float64
	for _, v := range []*float64{s.ReportedUSD, s.EstimatedUSD} {
		if v != nil {
			total += *v
		}
	}
	per := total / float64(s.Done)
	s.CostPerDone = &per
}

func costTotal(s model.CostRowStats) float64 {
	var t float64
	for _, v := range []*float64{s.ReportedUSD, s.EstimatedUSD} {
		if v != nil {
			t += *v
		}
	}
	return t
}

// CostReport totals the task attempts of a project (or of all non-archived projects) per
// provider, model and effort level, priced as their attempts are (priceAttemptsTx), with each
// model's current expense tier and the tier moves that apply.
func (s *Store) CostReport(ctx context.Context, projectKey string, allProjects bool) (model.CostReport, error) {
	rep := model.CostReport{Rows: []model.CostRow{}, Note: model.CostReportNote}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE " + ownedBy // on projects p
		args := []any{tx.userID}
		var projectID int64
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			projectID = p.ID
			where += " AND p.id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
		}
		atts, err := queryTaskAttemptsTx(ctx, tx, `SELECT `+taskAttemptSelectCols+`
			FROM task_attempts ta JOIN projects p ON p.id = ta.project_id
			LEFT JOIN tasks t ON t.id = ta.task_id `+where, args...)
		if err != nil {
			return err
		}
		if err := priceAttemptsTx(ctx, tx, atts); err != nil {
			return err
		}
		book, err := priceBookTx(ctx, tx)
		if err != nil {
			return err
		}
		if rep.UnpricedModels, err = unpricedModelsTx(ctx, tx, book, where, args...); err != nil {
			return err
		}
		groups := map[model.SlotKey]*model.CostRow{}
		for _, a := range atts {
			k := attemptSlot(a.Provider, a.Model, a.Effort)
			row := groups[k]
			if row == nil {
				row = &model.CostRow{Provider: k.Provider, Model: k.Model, Effort: k.Effort}
				groups[k] = row
			}
			addCostAttempt(&row.CostRowStats, a)
			addCostAttempt(&rep.CostRowStats, a)
		}
		finishCostStats(&rep.CostRowStats)

		profiles, _, err := tierProfilesTx(ctx, tx)
		if err != nil {
			return err
		}
		pending, err := pendingTierChangesTx(ctx, tx)
		if err != nil {
			return err
		}
		// A project's own profile for a slot wins over the global one.
		tierOf := map[model.SlotKey]int64{}
		ownOf := map[model.SlotKey]bool{}
		for id, p := range profiles {
			own := p.projectID != nil && *p.projectID == projectID && projectID != 0
			if p.projectID != nil && !own {
				continue
			}
			k := p.slot.Slot
			if cur, ok := tierOf[k]; ok && (ownOf[k] && !own || ownOf[k] == own && cur < id) {
				continue
			}
			tierOf[k], ownOf[k] = id, own
		}
		for k, row := range groups {
			finishCostStats(&row.CostRowStats)
			if id, ok := tierOf[k]; ok {
				row.ExpenseTier = profiles[id].slot.Tier
				if pc, ok := pending[id]; ok {
					to := int(pc[1])
					row.PendingTier = &to
				}
			}
			rep.Rows = append(rep.Rows, *row)
		}

		chWhere, chArgs := ``, []any{}
		if !allProjects {
			chWhere, chArgs = `AND (c.project_id IS NULL OR c.project_id = ?)`, append(chArgs, projectID)
		}
		rep.TierChanges, err = queryTierChangesTx(ctx, tx, chWhere+` ORDER BY c.id DESC LIMIT ?`,
			append(chArgs, costReportTierChanges)...)
		return err
	})
	if err != nil {
		return model.CostReport{}, err
	}
	sort.Slice(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if ca, cb := costTotal(a.CostRowStats), costTotal(b.CostRowStats); ca != cb {
			return ca > cb
		}
		if a.Attempts != b.Attempts {
			return a.Attempts > b.Attempts
		}
		return a.Provider+"/"+a.Model+"/"+a.Effort < b.Provider+"/"+b.Model+"/"+b.Effort
	})
	return rep, nil
}
