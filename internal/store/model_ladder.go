package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"ptm/internal/model"
)

// ladderSeed is what a default profile was last seeded with, kept in model_profiles.seed_json.
// A field of the row that differs from it was changed by the user or by recalibration, and a
// new ladder leaves it alone (PTM-920). "" in the column means the row is the user's.
type ladderSeed struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	Effort            string  `json:"effort"`
	Band              int     `json:"band"`
	Priority          int     `json:"priority"`
	CostWeight        float64 `json:"cost_weight"`
	ExpenseTier       *int    `json:"expense_tier"`
	Capabilities      any     `json:"capabilities"`
	Enabled           bool    `json:"enabled"`
	TrainsOnData      bool    `json:"trains_on_data"`
	NonCommercialOnly bool    `json:"non_commercial_only"`
	ZeroDataRetention bool    `json:"zero_data_retention"`
}

func seedOf(p model.ModelProfile) ladderSeed {
	var caps any
	if json.Unmarshal(p.Capabilities, &caps) != nil || caps == nil {
		caps = map[string]any{}
	}
	return ladderSeed{Provider: p.Provider, Model: p.ModelSlug, Effort: p.Effort, Band: p.Band, Priority: p.Priority,
		CostWeight: p.CostWeight, ExpenseTier: p.ExpenseTier, Capabilities: caps, Enabled: p.Enabled,
		TrainsOnData: p.TrainsOnData, NonCommercialOnly: p.NonCommercialOnly, ZeroDataRetention: p.ZeroDataRetention}
}

func (l ladderSeed) slot() model.SlotKey {
	return model.SlotKey{Provider: l.Provider, Model: l.Model, Effort: l.Effort}
}

// jsonText is v as JSON with sorted object keys, so equal values have equal text.
func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func ladderVersion(ladder []model.ModelProfile) string {
	h := sha256.New()
	for _, p := range ladder {
		_, _ = h.Write([]byte(jsonText(seedOf(p)) + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

var currentLadderVersion = sync.OnceValue(func() string { return ladderVersion(seedProfiles()) })

// ladderBehindTx reports whether the user's default profiles are from another ladder.
func ladderBehindTx(ctx context.Context, tx *Tx, version string) (bool, error) {
	var have string
	err := tx.QueryRowContext(ctx, `SELECT version FROM model_ladder_state WHERE owner_id = ?`, tx.userID).Scan(&have)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return have != version, nil
}

// EnsureDefaultModelProfiles brings the user's default profiles to the current ladder.
// Idempotent: a default the user deleted stays disabled and is not brought back.
func (s *Store) EnsureDefaultModelProfiles(ctx context.Context) error {
	return s.withTx(ctx, func(tx *Tx) error { return ensureModelLadderTx(ctx, tx) })
}

func ensureModelLadderTx(ctx context.Context, tx *Tx) error {
	if behind, err := ladderBehindTx(ctx, tx, currentLadderVersion()); err != nil || !behind {
		return err
	}
	return syncModelLadderTx(ctx, tx, seedProfiles())
}

// syncModelLadderTx brings the user's default profiles to ladder: it adds the rungs they never
// had, disables those no longer in it, and updates each field that still has its seeded value.
// What the user or recalibration changed stays, and every change is logged. With the user already
// at this ladder it does nothing.
func syncModelLadderTx(ctx context.Context, tx *Tx, ladder []model.ModelProfile) error {
	version := ladderVersion(ladder)
	if behind, err := ladderBehindTx(ctx, tx, version); err != nil || !behind {
		return err
	}
	rows, seeds, err := seededProfilesTx(ctx, tx)
	if err != nil {
		return err
	}
	now := nowUTC()
	log := func(l ladderSeed, change string) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO model_ladder_changes(owner_id, version, provider, model_slug, effort, change, created_at)
			VALUES (?,?,?,?,?,?,?)`, tx.userID, version, l.Provider, l.Model, l.Effort, change, now)
		return err
	}
	wanted := map[model.SlotKey]model.ModelProfile{}
	for _, p := range ladder {
		wanted[seedOf(p).slot()] = p
	}
	had := map[model.SlotKey]bool{}
	for i, row := range rows {
		had[seeds[i].slot()] = true
		if seedOf(row).slot() != seeds[i].slot() {
			continue // the user made it another model: theirs now
		}
		want, ok := wanted[seeds[i].slot()]
		seed, change := seedOf(want), ""
		if ok {
			change = followSeed(&row, seeds[i], want)
		} else if seed = seeds[i]; row.Enabled && seed.Enabled {
			// Recorded as seeded disabled, so it is enabled again if the model returns.
			row.Enabled, seed.Enabled = false, false
			change = "no longer in the ladder: disabled"
		}
		if change == "" && jsonText(seed) == jsonText(seeds[i]) {
			continue
		}
		if change != "" {
			row.UpdatedAt = now
			if err := log(seed, change); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_profiles SET band = ?, priority = ?, cost_weight = ?, expense_tier = ?,
			capabilities_json = ?, enabled = ?, trains_on_data = ?, non_commercial_only = ?, zero_data_retention = ?,
			seed_json = ?, updated_at = ? WHERE id = ?`, row.Band, row.Priority, row.CostWeight, row.ExpenseTier,
			string(row.Capabilities), boolInt(row.Enabled), boolInt(row.TrainsOnData), boolInt(row.NonCommercialOnly),
			boolInt(row.ZeroDataRetention), jsonText(seed), row.UpdatedAt, row.ID); err != nil {
			return err
		}
	}
	for _, p := range ladder {
		seed := seedOf(p)
		if had[seed.slot()] {
			continue
		}
		// Ignored when the user has a profile of their own for this model and effort.
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO model_profiles(owner_id, project_id, band, provider, model_slug,
			effort, options_json, locality, priority, cost_weight, capabilities_json, enabled, source, created_at, updated_at, expense_tier,
			trains_on_data, non_commercial_only, zero_data_retention, seed_json)
			VALUES (?, NULL, ?, ?, ?, ?, '{}', 'cloud', ?, ?, ?, ?, 'default', ?, ?, ?, ?, ?, ?, ?)`,
			tx.userID, p.Band, p.Provider, p.ModelSlug, p.Effort, p.Priority, p.CostWeight, jsonText(seed.Capabilities), boolInt(p.Enabled),
			now, now, p.ExpenseTier, boolInt(p.TrainsOnData), boolInt(p.NonCommercialOnly), boolInt(p.ZeroDataRetention), jsonText(seed))
		if err != nil {
			return err
		}
		// A first seeding is no change to an existing ladder.
		if n, _ := res.RowsAffected(); n > 0 && len(rows) > 0 {
			if err := log(seed, fmt.Sprintf("added at band %d", p.Band)); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_ladder_state(owner_id, version, updated_at) VALUES (?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET version = excluded.version, updated_at = excluded.updated_at`, tx.userID, version, now)
	return err
}

// seededProfilesTx lists the user's profiles that came from a ladder, with their seeds.
func seededProfilesTx(ctx context.Context, tx *Tx) ([]model.ModelProfile, []ladderSeed, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+modelProfileCols+`, mp.seed_json FROM model_profiles mp
		LEFT JOIN projects p ON p.id = mp.project_id WHERE mp.owner_id = ? AND mp.seed_json != '' ORDER BY mp.id`, tx.userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []model.ModelProfile
	var seeds []ladderSeed
	for rows.Next() {
		var text string
		m, err := scanModelProfile(scanPlus{rows, &text})
		if err != nil {
			return nil, nil, err
		}
		var seed ladderSeed
		if err := json.Unmarshal([]byte(text), &seed); err != nil {
			return nil, nil, fmt.Errorf("model profile %d: seed_json: %w", m.ID, err)
		}
		out, seeds = append(out, m), append(seeds, seed)
	}
	return out, seeds, rows.Err()
}

// scanPlus scans one more column after those a scan function knows.
type scanPlus struct {
	rowScanner
	extra any
}

func (s scanPlus) Scan(dest ...any) error { return s.rowScanner.Scan(append(dest, s.extra)...) }

// followSeed gives row every value of want where row still has the value it was seeded with, and
// says what it changed.
func followSeed(row *model.ModelProfile, seeded ladderSeed, want model.ModelProfile) string {
	var changes []string
	follow := func(name string, cur, was, now any, set func()) {
		c, w := jsonText(cur), jsonText(now)
		if c != jsonText(was) || c == w {
			return
		}
		set()
		if name != "capabilities" {
			name += " " + c + " → " + w
		}
		changes = append(changes, name)
	}
	cur, next := seedOf(*row), seedOf(want)
	follow("band", cur.Band, seeded.Band, next.Band, func() { row.Band = want.Band })
	follow("priority", cur.Priority, seeded.Priority, next.Priority, func() { row.Priority = want.Priority })
	follow("cost weight", cur.CostWeight, seeded.CostWeight, next.CostWeight, func() { row.CostWeight = want.CostWeight })
	follow("expense tier", cur.ExpenseTier, seeded.ExpenseTier, next.ExpenseTier, func() { row.ExpenseTier = want.ExpenseTier })
	follow("capabilities", cur.Capabilities, seeded.Capabilities, next.Capabilities, func() { row.Capabilities = json.RawMessage(jsonText(next.Capabilities)) })
	follow("enabled", cur.Enabled, seeded.Enabled, next.Enabled, func() { row.Enabled = want.Enabled })
	follow("trains on data", cur.TrainsOnData, seeded.TrainsOnData, next.TrainsOnData, func() { row.TrainsOnData = want.TrainsOnData })
	follow("non-commercial only", cur.NonCommercialOnly, seeded.NonCommercialOnly, next.NonCommercialOnly, func() { row.NonCommercialOnly = want.NonCommercialOnly })
	follow("zero data retention", cur.ZeroDataRetention, seeded.ZeroDataRetention, next.ZeroDataRetention, func() { row.ZeroDataRetention = want.ZeroDataRetention })
	return strings.Join(changes, ", ")
}

// forgetLadderVersionTx makes the next listing look at the ladder again, for a change that may
// have freed a default's slot.
func forgetLadderVersionTx(ctx context.Context, tx *Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM model_ladder_state WHERE owner_id = ?`, tx.userID)
	return err
}

// ListLadderChanges returns what new ladders changed in the user's default profiles, newest first.
func (s *Store) ListLadderChanges(ctx context.Context, limit int) ([]model.LadderChange, error) {
	if limit <= 0 {
		limit = 100
	}
	out := []model.LadderChange{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, version, provider, model_slug, effort, change, created_at
			FROM model_ladder_changes WHERE owner_id = ? ORDER BY id DESC LIMIT ?`, tx.userID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c model.LadderChange
			if err := rows.Scan(&c.ID, &c.Version, &c.Provider, &c.ModelSlug, &c.Effort, &c.Change, &c.CreatedAt); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}
