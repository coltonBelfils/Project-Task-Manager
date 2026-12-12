package store

import (
	"context"
	"encoding/json"
	"testing"

	"ptm/internal/model"
)

func TestTrainingProfilesNeedProjectOptIn(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	ds, err := s.GetDispatchSettings(ctx, "DSP")
	if err != nil || !ds.AllowTrainingFreeTiers {
		t.Fatalf("default allows training (PTM-351): %+v %v", ds, err)
	}
	if ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{AllowTrainingFreeTiers: ptr(false)}); err != nil || ds.AllowTrainingFreeTiers {
		t.Fatalf("opt out: %+v %v", ds, err)
	}
	p, err := s.SaveModelProfile(ctx, model.ModelProfile{Band: 2, Provider: "gemini", ModelSlug: "gemini-3.5-flash-lite",
		ExpenseTier: ptr(model.ExpenseFree), TrainsOnData: true, Enabled: true})
	if err != nil || !p.TrainsOnData || p.NonCommercialOnly || p.ZeroDataRetention {
		t.Fatalf("save: %+v %v", p, err)
	}
	run := func(state string) error { // cancelled once created: one active worker run per task
		r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Band: ptr(2),
			Provider: "gemini", Model: "gemini-3.5-flash-lite", State: state})
		if err == nil {
			_, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)})
		}
		return err
	}
	// Refused outright, even with the user's approval for cost.
	for _, state := range []string{"", model.RunAwaitingApproval} {
		if err := run(state); appCode(err) != model.ErrCodeGuardrailUserTask {
			t.Fatalf("state %q: want guardrail, got %v", state, err)
		}
	}
	if ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{AllowTrainingFreeTiers: ptr(true)}); err != nil || !ds.AllowTrainingFreeTiers {
		t.Fatalf("opt in: %+v %v", ds, err)
	}
	if err := run(""); err != nil {
		t.Fatalf("after opt-in: %v", err)
	}
	// Other patches keep the opt-in.
	if ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ConsultBand: ptr(5)}); err != nil || !ds.AllowTrainingFreeTiers {
		t.Fatalf("kept: %+v %v", ds, err)
	}

	// A project override without training lifts the block for that project only.
	if _, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{AllowTrainingFreeTiers: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Band: 2, Provider: "gemini", ModelSlug: "gemini-3.5-flash-lite",
		ExpenseTier: ptr(model.ExpenseFree), ZeroDataRetention: true, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := run(""); err != nil {
		t.Fatalf("project override: %v", err)
	}

	// Flags round-trip on update and contradictions are refused.
	p.NonCommercialOnly = true
	if p, err = s.SaveModelProfile(ctx, p); err != nil || !p.NonCommercialOnly || !p.TrainsOnData {
		t.Fatalf("update: %+v %v", p, err)
	}
	p.ZeroDataRetention = true
	if _, err := s.SaveModelProfile(ctx, p); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("trains+zdr: %v", err)
	}
}

func TestModelProfilesRejectSecrets(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	dispatchFixture(t, s)
	for _, c := range []struct {
		name string
		p    model.ModelProfile
	}{
		{"groq key in options", model.ModelProfile{Options: json.RawMessage(`{"key":"gsk_abcdefghijklmnopqrstuv"}`)}},
		{"nvidia key in capabilities", model.ModelProfile{Capabilities: json.RawMessage(`{"k":"nvapi-abcdefghijklmnopqrstuv"}`)}},
		{"openrouter key", model.ModelProfile{Options: json.RawMessage(`{"x":"sk-or-v1-abcdef0123456789"}`)}},
		{"google key", model.ModelProfile{Options: json.RawMessage(`{"x":"AIzaSyAbcdefghijklmnop1234"}`)}},
		{"api_key field", model.ModelProfile{Options: json.RawMessage(`{"api_key":"plainsecretvalue"}`)}},
		{"bearer header", model.ModelProfile{Options: json.RawMessage(`{"headers":{"Authorization":"Bearer abcdefgh12345"}}`)}},
		{"machine filter", model.ModelProfile{MachineFilter: "GROQ_API_KEY=whatever123"}},
	} {
		c.p.Band, c.p.Provider, c.p.ModelSlug = 2, "groq", "openai/gpt-oss-20b"
		if _, err := s.SaveModelProfile(ctx, c.p); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%s: want validation error, got %v", c.name, err)
		}
	}
	// Naming the variable is fine; only values are refused.
	if _, err := s.SaveModelProfile(ctx, model.ModelProfile{Band: 2, Provider: "groq", ModelSlug: "openai/gpt-oss-20b",
		Options: json.RawMessage(`{"key_env":"GROQ_API_KEY","base_url":"https://api.groq.com/openai/v1"}`)}); err != nil {
		t.Fatalf("key_env: %v", err)
	}
}

func TestCleanStatusNoteRedactsProviderKeys(t *testing.T) {
	for _, secret := range []string{
		"gsk_abcdefghijklmnopqrstuv", "nvapi-abcdefghijklmnopqrstuv", "sk-or-v1-abcdef0123456789",
		"AIzaSyAbcdefghijklmnop1234", "Bearer abcdefgh12345", "ghp_abcdefghijklmnopqrstuvwxyz",
	} {
		if got := cleanStatusNote("failed with " + secret + " oops"); got != "failed with [redacted] oops" {
			t.Fatalf("%s: %q", secret, got)
		}
	}
}

func TestCreateProjectTrainingChoice(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, c := range []struct {
		key   string
		allow *bool
		want  bool
	}{
		{"DEF", nil, true},
		{"YES", ptr(true), true},
		{"NO", ptr(false), false},
	} {
		if _, err := s.CreateProject(ctx, CreateProjectInput{Key: c.key, Name: c.key, AllowTrainingFreeTiers: c.allow}); err != nil {
			t.Fatal(err)
		}
		ds, err := s.GetDispatchSettings(ctx, c.key)
		if err != nil || ds.AllowTrainingFreeTiers != c.want {
			t.Fatalf("%s: %+v %v", c.key, ds, err)
		}
		if c.want == false && (ds.Default || ds.ApproveFromExpense != model.DefaultApproveFromExpense) {
			t.Fatalf("%s: other settings must stay default: %+v", c.key, ds)
		}
	}
}
