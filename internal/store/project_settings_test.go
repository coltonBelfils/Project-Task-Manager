package store

import (
	"context"
	"testing"

	"ptm/internal/model"
)

// PTM-981: the team and the dispatch settings share a row, but setting one leaves the other at
// its defaults.
func TestTeamAndDispatchSettingsDoNotTouchEachOther(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, key := range []string{"TEA", "DIS"} {
		if _, err := s.CreateProject(ctx, CreateProjectInput{Key: key, Name: key}); err != nil {
			t.Fatal(err)
		}
	}
	yes, pr := true, model.MergePR
	if err := s.SetTeamSettings(ctx, "TEA", &yes, nil, &pr, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	ds, err := s.GetDispatchSettings(ctx, "TEA")
	if err != nil {
		t.Fatal(err)
	}
	if want := model.DefaultDispatchSettings("TEA"); !ds.Default || ds.MaxFailovers != want.MaxFailovers || !ds.AllowTrainingFreeTiers || ds.UpdatedAt != "" {
		t.Errorf("dispatch settings of a project with team settings only: %+v", ds)
	}

	auto := model.DispatchAuto
	if _, err := s.UpdateDispatchSettings(ctx, "DIS", model.DispatchSettingsPatch{Mode: &auto}); err != nil {
		t.Fatal(err)
	}
	st, err := s.TeamStatus(ctx, "DIS")
	if err != nil {
		t.Fatal(err)
	}
	if strategy, err := s.MergeStrategy(ctx, "DIS"); err != nil || strategy != model.MergeDirect || !st.GitFlow || st.WakePaused {
		t.Errorf("team settings of a project with dispatch settings only: %q %+v %v", strategy, st, err)
	}

	if _, err := s.UpdateDispatchSettings(ctx, "TEA", model.DispatchSettingsPatch{Mode: &auto}); err != nil {
		t.Fatal(err)
	}
	if strategy, err := s.MergeStrategy(ctx, "TEA"); err != nil || strategy != model.MergePR {
		t.Errorf("dispatch settings changed the merge strategy: %q %v", strategy, err)
	}
}
