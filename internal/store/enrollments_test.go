package store

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestEnrollmentLifecycleAndMintOnClaim(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "enroll.db"))
	acc := NewAccounts(conn)
	cur := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	acc.now = func() time.Time { return cur }
	ctx := context.Background()
	admin, err := acc.UserByID(ctx, LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: "bob"})
	if err != nil {
		t.Fatal(err)
	}

	start, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{
		Machine: "MacBookAir", OS: "darwin", Arch: "arm64", ClientAddr: "100.98.197.29",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(start.UserCode) != 9 || start.UserCode[4] != '-' || len(start.PollToken) != 64 {
		t.Fatalf("unexpected start = %+v", start)
	}

	// Non-admin cannot list, approve, or deny.
	if _, err := acc.ListPendingEnrollments(ctx, bob); err == nil {
		t.Fatal("bob listed pending enrollments")
	}
	if _, err := acc.ApproveEnrollment(ctx, bob, start.UserCode, "", ""); err == nil {
		t.Fatal("bob approved enrollment")
	}
	if _, err := acc.DenyEnrollment(ctx, bob, start.UserCode); err == nil {
		t.Fatal("bob denied enrollment")
	}

	pending, err := acc.ListPendingEnrollments(ctx, admin)
	if err != nil || len(pending) != 1 || pending[0].Machine != "MacBookAir" {
		t.Fatalf("pending = %+v, err = %v", pending, err)
	}

	// Poll before approval returns pending and no token.
	if p, err := acc.PollAndClaimEnrollment(ctx, start.PollToken); err != nil || p.Status != model.EnrollPending || p.Token != "" {
		t.Fatalf("pending poll = %+v, err = %v", p, err)
	}

	// Case- and hyphen-insensitive code lookup works.
	rawCode := strings.ToLower(strings.ReplaceAll(start.UserCode, "-", " "))
	approved, err := acc.ApproveEnrollment(ctx, admin, rawCode, "coltons-mba", "")
	if err != nil || approved.Status != model.EnrollApproved || approved.TokenName != "coltons-mba" {
		t.Fatalf("approved = %+v, err = %v", approved, err)
	}

	// Concurrent claims mint and return exactly one token.
	var wg sync.WaitGroup
	results := make(chan model.PollEnrollmentResult, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := acc.PollAndClaimEnrollment(ctx, start.PollToken); err == nil {
				results <- r
			}
		}()
	}
	wg.Wait()
	close(results)

	var minted string
	claimedCount := 0
	for r := range results {
		if r.Token != "" {
			if minted != "" {
				t.Fatalf("two tokens minted!")
			}
			minted = r.Token
		} else if r.Status == model.EnrollClaimed {
			claimedCount++
		}
	}
	if minted == "" || !strings.HasPrefix(minted, "ptm_") {
		t.Fatalf("no token minted (claimedCount=%d)", claimedCount)
	}
	// Plaintext token never exists in link_enrollments.
	var leaked int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM link_enrollments WHERE poll_token_hash = ? OR token_name = ? OR user_code = ?`, minted, minted, minted).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("plaintext token check failed: leaked=%d err=%v", leaked, err)
	}
	// Second poll returns claimed with empty token.
	if p, err := acc.PollAndClaimEnrollment(ctx, start.PollToken); err != nil || p.Status != model.EnrollClaimed || p.Token != "" {
		t.Fatalf("second poll = %+v, err = %v", p, err)
	}
	// Minted token authenticates as admin.
	if u, err := acc.Authenticate(ctx, minted); err != nil || u.ID != admin.ID {
		t.Fatalf("Authenticate minted token: user=%+v err=%v", u, err)
	}
}

func TestEnrollmentDenyExpireAndRateLimits(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "enroll-edge.db"))
	acc := NewAccounts(conn)
	cur := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	acc.now = func() time.Time { return cur }
	ctx := context.Background()
	admin, _ := acc.UserByID(ctx, LocalUserID)

	// Deny flow.
	s1, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "m1", ClientAddr: "10.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.DenyEnrollment(ctx, admin, s1.UserCode); err != nil {
		t.Fatal(err)
	}
	if p, err := acc.PollAndClaimEnrollment(ctx, s1.PollToken); err != nil || p.Status != model.EnrollDenied || p.Token != "" {
		t.Fatalf("denied poll = %+v, err = %v", p, err)
	}

	// Expiry flow.
	s2, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "m2", ClientAddr: "10.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(EnrollTTL + time.Second)
	if _, err := acc.ApproveEnrollment(ctx, admin, s2.UserCode, "", ""); err == nil {
		t.Fatal("expected error approving expired enrollment")
	}
	if p, err := acc.PollAndClaimEnrollment(ctx, s2.PollToken); err != nil || p.Status != model.EnrollExpired {
		t.Fatalf("expired poll = %+v, err = %v", p, err)
	}

	// Per-IP limit (5 per 5 min).
	for i := range maxEnrollPerIPWindow {
		if _, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "ip-host", ClientAddr: "10.0.0.9"}); err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
	}
	if _, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "ip-host", ClientAddr: "10.0.0.9"}); err == nil {
		t.Fatal("expected per-IP rate limit error")
	}
	// Global pending limit (10 total; already have 5 from 10.0.0.9).
	for i := range maxPendingEnrollments - maxEnrollPerIPWindow {
		if _, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "g-host", ClientAddr: "10.0.1." + string(rune('1'+i))}); err != nil {
			t.Fatalf("global request %d failed: %v", i, err)
		}
	}
	if _, err := acc.CreateEnrollment(ctx, CreateEnrollmentInput{Machine: "overflow", ClientAddr: "10.0.9.9"}); err == nil {
		t.Fatal("expected global pending limit error")
	}
}
