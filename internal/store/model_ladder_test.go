package store

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
)

func ladderRow(band int, slug, effort string, tier int) model.ModelProfile {
	return model.ModelProfile{Band: band, Provider: "claude", ModelSlug: slug, Effort: effort, ExpenseTier: &tier,
		Priority: 10, CostWeight: 10, Locality: "cloud", Enabled: true}
}

// syncLadder brings s's user to ladder and returns the rows by "slug/effort" ("provider:" first when not claude) and what it logged.
func syncLadder(t *testing.T, s *Store, ladder []model.ModelProfile) (map[string]model.ModelProfile, []string) {
	t.Helper()
	ctx := context.Background()
	rows := map[string]model.ModelProfile{}
	var before int64
	if old, err := s.ListLadderChanges(ctx, 1); err != nil {
		t.Fatal(err)
	} else if len(old) > 0 {
		before = old[0].ID
	}
	if err := s.withTx(ctx, func(tx *Tx) error {
		if err := syncModelLadderTx(ctx, tx, ladder); err != nil {
			return err
		}
		q, err := tx.QueryContext(ctx, `SELECT `+modelProfileCols+` FROM model_profiles mp LEFT JOIN projects p ON p.id = mp.project_id WHERE mp.owner_id = ?`, tx.userID)
		if err != nil {
			return err
		}
		defer q.Close()
		for q.Next() {
			m, err := scanModelProfile(q)
			if err != nil {
				return err
			}
			key := m.ModelSlug + "/" + m.Effort
			if m.Provider != "claude" {
				key = m.Provider + ":" + key
			}
			rows[key] = m
		}
		return q.Err()
	}); err != nil {
		t.Fatal(err)
	}
	changes, err := s.ListLadderChanges(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for _, c := range changes {
		if c.ID > before {
			log = append(log, c.ModelSlug+"/"+c.Effort+": "+c.Change)
		}
	}
	slices.Sort(log)
	return rows, log
}

// save edits a profile as the user does.
func saveProfile(t *testing.T, s *Store, p model.ModelProfile, edit func(*model.ModelProfile)) {
	t.Helper()
	edit(&p)
	if _, err := s.SaveModelProfile(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func setProfile(t *testing.T, s *Store, id int64, set string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE model_profiles SET `+set+` WHERE id = ?`, append(args, id)...); err != nil {
		t.Fatal(err)
	}
}

// PTM-920: a changed ladder reaches a user who already has the old one, without undoing what the
// user or recalibration changed.
func TestLadderUpgrade(t *testing.T) {
	s := newTestStore(t)
	old := []model.ModelProfile{
		ladderRow(3, "same", "low", 2), ladderRow(4, "old", "low", 3), ladderRow(4, "off", "low", 3),
		ladderRow(5, "tuned", "low", 3), ladderRow(5, "moved", "low", 3), ladderRow(6, "gone-off", "low", 3),
		ladderRow(6, "mine", "low", 3),
	}
	rows, log := syncLadder(t, s, old)
	if len(rows) != len(old) || len(log) != 0 {
		t.Fatalf("first seeding: %d rows, log %q", len(rows), log)
	}
	setProfile(t, s, rows["tuned/low"].ID, "band = 6, expense_tier = 1") // recalibrated
	for _, slug := range []string{"off/low", "gone-off/low"} {
		if err := s.DeleteModelProfile(context.Background(), rows[slug].ID); err != nil {
			t.Fatal(err)
		}
	}
	// The user made this default into another model of theirs.
	saveProfile(t, s, rows["mine/low"], func(p *model.ModelProfile) { p.ModelSlug = "my-own" })

	moved := ladderRow(7, "moved", "low", 4)
	moved.CostWeight, moved.Priority, moved.TrainsOnData = 20, 5, true
	moved.Capabilities = json.RawMessage(`{"quota":{"rpm":5}}`)
	tuned := ladderRow(7, "tuned", "low", 4)
	tuned.CostWeight = 12
	off := ladderRow(5, "off", "low", 3)
	next := []model.ModelProfile{ladderRow(3, "same", "low", 2), ladderRow(4, "new", "low", 3), off, tuned, moved, ladderRow(8, "mine", "low", 3)}

	rows, log = syncLadder(t, s, next)
	if p := rows["new/low"]; !p.Enabled || p.Band != 4 || p.Source != "default" {
		t.Errorf("the new model is missing: %+v", p)
	}
	if rows["old/low"].Enabled || rows["old/low"].ID == 0 {
		t.Errorf("the removed model should stay, disabled: %+v", rows["old/low"])
	}
	if p := rows["off/low"]; p.Enabled || p.Band != 5 {
		t.Errorf("a row the user disabled stays disabled, with the new band: %+v", p)
	}
	if p := rows["tuned/low"]; p.Band != 6 || *p.ExpenseTier != 1 || p.CostWeight != 12 {
		t.Errorf("a recalibrated band and tier are kept, the rest follows the ladder: %+v", p)
	}
	if p := rows["moved/low"]; p.Band != 7 || *p.ExpenseTier != 4 || p.CostWeight != 20 || p.Priority != 5 || !p.TrainsOnData || !strings.Contains(string(p.Capabilities), "rpm") {
		t.Errorf("an untouched row follows the ladder: %+v", p)
	}
	if p := rows["my-own/low"]; !p.Enabled || p.Band != 6 {
		t.Errorf("a default the user turned into another model is theirs: %+v", p)
	}
	if _, ok := rows["mine/low"]; ok {
		t.Error("the default the user replaced came back")
	}
	if want := []string{
		"moved/low: band 5 → 7, priority 10 → 5, cost weight 10 → 20, expense tier 3 → 4, capabilities, trains on data false → true",
		"new/low: added at band 4",
		"off/low: band 4 → 5",
		"old/low: no longer in the ladder: disabled",
		"tuned/low: cost weight 10 → 12",
	}; !slices.Equal(log, want) {
		t.Errorf("log\n%s\nwant\n%s", strings.Join(log, "\n"), strings.Join(want, "\n"))
	}

	// Nor does it go when the ladder drops the model it once was.
	if rows, log = syncLadder(t, s, next[:len(next)-1]); !rows["my-own/low"].Enabled || len(log) != 0 {
		t.Errorf("without the model it was: %+v, log %q", rows["my-own/low"], log)
	}
	next = next[:len(next)-1]

	// A second run changes nothing, not even with the version forgotten.
	for range 2 {
		again, log := syncLadder(t, s, next)
		for k, p := range again {
			if p.UpdatedAt != rows[k].UpdatedAt {
				t.Errorf("%s changed again", k)
			}
		}
		if len(again) != len(rows) || len(log) != 0 {
			t.Errorf("second run: %d rows, log %q", len(again), log)
		}
		if _, err := s.db.Exec(`DELETE FROM model_ladder_state`); err != nil {
			t.Fatal(err)
		}
	}

	// Back in the ladder: what ptm disabled returns, what the user disabled does not.
	rows, _ = syncLadder(t, s, append(slices.Clone(next), old[1], old[5]))
	if !rows["old/low"].Enabled || rows["gone-off/low"].Enabled {
		t.Errorf("returning models: old %+v, gone-off %+v", rows["old/low"], rows["gone-off/low"])
	}

	// A row that left the ladder and that the user turned on again stays on.
	rows, _ = syncLadder(t, s, next)
	saveProfile(t, s, rows["old/low"], func(p *model.ModelProfile) { p.Enabled = true })
	rows, _ = syncLadder(t, s, append(slices.Clone(next), ladderRow(9, "later", "low", 3)))
	if !rows["old/low"].Enabled {
		t.Error("the user's choice to keep a removed model was undone")
	}
}

// A database seeded before ladder versions existed knows what each row was seeded with, so the
// first upgrade keeps the user's changes too.
func TestLadderUpgradeFromBeforeVersions(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE model_profiles SET seed_json = ''`, `DELETE FROM model_ladder_state`,
		`UPDATE model_profiles SET band = 1 WHERE provider = 'claude' AND model_slug = 'claude-opus-5-5' AND effort = 'high'`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	sqlText, err := os.ReadFile("../db/migrations/042_model_ladder.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, seeds, ok := strings.Cut(string(sqlText), "-- seeds\n")
	if !ok {
		t.Fatal("no seeds section in the migration")
	}
	if _, err := s.db.Exec(seeds); err != nil {
		t.Fatal(err)
	}
	next := []model.ModelProfile{}
	for _, p := range seedProfiles() {
		if p.ModelSlug == "claude-opus-5-5" {
			p.Band = 9
		}
		if p.ModelSlug != "gemini-4-neon" {
			next = append(next, p)
		}
	}
	rows, _ := syncLadder(t, s, next)
	if got := rows["claude-opus-5-5/high"]; got.Band != 1 {
		t.Errorf("changed band not kept: %+v", got)
	}
	if got := rows["claude-opus-5-5/low"]; got.Band != 9 {
		t.Errorf("untouched band did not follow the ladder: %+v", got)
	}
	if rows["antigravity:gemini-4-neon/low"].Enabled || !rows["claude-haiku-5-5/low"].Enabled {
		t.Errorf("neon %+v, haiku %+v", rows["antigravity:gemini-4-neon/low"], rows["claude-haiku-5-5/low"])
	}
}

// Deleting a profile of one's own that took a default's place brings the default back.
func TestLadderFillsASlotTheUserGivesUp(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	own, err := s.SaveModelProfile(ctx, model.ModelProfile{Band: 2, Provider: "claude", ModelSlug: "claude-opus-5-5", Effort: "low", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	find := func() string {
		t.Helper()
		all, err := s.ListModelProfiles(ctx, ModelProfileFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != len(seedProfiles()) {
			t.Fatalf("%d profiles", len(all))
		}
		for _, p := range all {
			if p.Provider == "claude" && p.ModelSlug == "claude-opus-5-5" && p.Effort == "low" {
				return p.Source
			}
		}
		return ""
	}
	if got := find(); got != "user" {
		t.Fatalf("own profile: %q", got)
	}
	if err := s.DeleteModelProfile(ctx, own.ID); err != nil {
		t.Fatal(err)
	}
	if got := find(); got != "default" {
		t.Fatalf("after deleting it: %q", got)
	}
}
