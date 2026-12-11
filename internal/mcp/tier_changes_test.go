package mcp

import (
	"context"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// seedPendingTierChange makes a pending move of the first model profile from its tier to one
// below, scoped to projectID (nil = a global profile).
func seedPendingTierChange(t *testing.T, st *store.Store, projectID any) (changeID, profileID int64, from int) {
	t.Helper()
	ctx := context.Background()
	if err := st.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	var owner int64
	if err := st.DB().QueryRowContext(ctx, `SELECT id, owner_id, expense_tier FROM model_profiles
		WHERE expense_tier >= 1 ORDER BY id LIMIT 1`).Scan(&profileID, &owner, &from); err != nil {
		t.Fatal(err)
	}
	res, err := st.DB().ExecContext(ctx, `INSERT INTO expense_tier_changes(owner_id, profile_id, project_id, provider,
		model_slug, effort, from_tier, to_tier, status, evidence_json, created_at)
		VALUES (?, ?, ?, 'claude', 'claude-opus-5-5', 'high', ?, ?, 'pending', '{"samples":9,"mean_cost_usd":0.2}', '2026-12-11T00:00:00Z')`,
		owner, profileID, projectID, from, from-1)
	if err != nil {
		t.Fatal(err)
	}
	changeID, _ = res.LastInsertId()
	return changeID, profileID, from
}

// A pending expense tier change reaches the user in ptm_next with its evidence; an agent
// cannot decide it alone, and the user's answer (by_user) is recorded and applied (PTM-368).
func TestPendingTierChangeOverMCP(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "mcp-agent"})
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "TC", "name": "Tiers"}, nil)
	id, profileID, from := seedPendingTierChange(t, st, nil)

	var next struct {
		PendingTierChanges []model.ExpenseTierChange `json:"pending_tier_changes"`
		Hint               string                    `json:"pending_tier_changes_hint"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "TC"}, &next)
	if len(next.PendingTierChanges) != 1 || next.PendingTierChanges[0].ID != id || next.Hint == "" ||
		!strings.Contains(string(next.PendingTierChanges[0].Evidence), `"samples":9`) {
		t.Fatalf("ptm_next pending_tier_changes %+v", next.PendingTierChanges)
	}

	// An agent alone may not approve or reject it.
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "approve": true}, model.ErrCodeForbidden)
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "approve": false}, model.ErrCodeForbidden)
	// by_user needs an explicit answer.
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "by_user": true}, model.ErrCodeValidation)
	if cs, _ := st.ListExpenseTierChanges(context.Background(), model.TierChangePending, 0); len(cs) != 1 {
		t.Fatalf("decided without the user: %+v", cs)
	}

	var out struct {
		TierChange model.ExpenseTierChange `json:"tier_change"`
	}
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "approve": true, "by_user": true}, &out)
	if out.TierChange.Status != model.TierChangeApproved {
		t.Fatalf("approve: %+v", out.TierChange)
	}
	var tier int
	if err := st.DB().QueryRow(`SELECT expense_tier FROM model_profiles WHERE id = ?`, profileID).Scan(&tier); err != nil || tier != from-1 {
		t.Fatalf("tier %d (%v), want %d", tier, err, from-1)
	}
	next.PendingTierChanges = nil
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "TC"}, &next)
	if len(next.PendingTierChanges) != 0 {
		t.Fatalf("still pending: %+v", next.PendingTierChanges)
	}
}

// The user rejects a pending change over MCP; a server whose actor is the user needs no by_user.
func TestRejectTierChangeAsUserActor(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerUser})
	id, profileID, from := seedPendingTierChange(t, st, nil)
	var out struct {
		TierChange model.ExpenseTierChange `json:"tier_change"`
	}
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "approve": false}, &out)
	if out.TierChange.Status != model.TierChangeRejected {
		t.Fatalf("reject: %+v", out.TierChange)
	}
	var tier int
	if err := st.DB().QueryRow(`SELECT expense_tier FROM model_profiles WHERE id = ?`, profileID).Scan(&tier); err != nil || tier != from {
		t.Fatalf("rejected move changed tier to %d (%v)", tier, err)
	}
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"tier_change": id, "approve": true}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"task": "X-1", "tier_change": id, "approve": true}, model.ErrCodeValidation)
}
