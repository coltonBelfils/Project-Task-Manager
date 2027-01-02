package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestLinkPendingApproveAndDenyLocal(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "link-cli.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	acc := store.NewAccounts(conn)
	ctx := context.Background()
	s1, err := acc.CreateEnrollment(ctx, store.CreateEnrollmentInput{Machine: "mba", OS: "darwin", Arch: "arm64", ClientAddr: "100.98.197.29"})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := acc.CreateEnrollment(ctx, store.CreateEnrollmentInput{Machine: "rogue", ClientAddr: "10.0.0.5"})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	code, listEnv, raw := runCLI(t, dbPath, "--json", "link", "pending")
	if code != 0 {
		t.Fatalf("pending failed (%d): %s", code, raw)
	}
	var list []model.LinkEnrollment
	if err := json.Unmarshal(listEnv.Data, &list); err != nil || len(list) != 2 {
		t.Fatalf("pending list = %s err=%v", raw, err)
	}

	if code, _, raw := runCLI(t, dbPath, "link", "approve", s1.UserCode, "--name", "coltons-mba"); code != 0 || !strings.Contains(raw, "Approved") {
		t.Fatalf("approve failed (%d): %s", code, raw)
	}
	if code, _, raw := runCLI(t, dbPath, "link", "deny", s2.UserCode); code != 0 || !strings.Contains(raw, "Denied") {
		t.Fatalf("deny failed (%d): %s", code, raw)
	}

	// Verify claim works on approved and denied stays denied.
	conn2, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	acc2 := store.NewAccounts(conn2)
	if p, err := acc2.PollAndClaimEnrollment(ctx, s1.PollToken); err != nil || p.Status != model.EnrollApproved || !strings.HasPrefix(p.Token, "ptm_") {
		t.Fatalf("claim s1 = %+v err=%v", p, err)
	}
	if p, err := acc2.PollAndClaimEnrollment(ctx, s2.PollToken); err != nil || p.Status != model.EnrollDenied {
		t.Fatalf("poll s2 = %+v err=%v", p, err)
	}
}
