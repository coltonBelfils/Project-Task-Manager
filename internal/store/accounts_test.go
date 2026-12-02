package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
)

func newAccounts(t *testing.T) (*Accounts, model.User) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	acc := NewAccounts(conn)
	local, err := acc.UserByID(context.Background(), LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	if local.Handle != "local" || !local.IsAdmin {
		t.Fatalf("local user = %+v", local)
	}
	return acc, local
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if !isAppCode(err, code) {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestAccountsUserPolicy(t *testing.T) {
	ctx := context.Background()
	acc, admin := newAccounts(t)

	alice, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: " Alice ", DisplayName: "Alice A"})
	if err != nil {
		t.Fatal(err)
	}
	if alice.Handle != "alice" || alice.IsAdmin || alice.Disabled {
		t.Fatalf("alice = %+v", alice)
	}
	bob, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: "bob"})
	if err != nil {
		t.Fatal(err)
	}

	for _, h := range []string{"ALICE", "me", "local", "x", "1abc", "has space", strings.Repeat("a", 33)} {
		if _, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: h}); err == nil {
			t.Errorf("CreateUser(%q) succeeded", h)
		}
	}
	_, err = acc.CreateUser(ctx, admin, CreateUserInput{Handle: "alice"})
	wantCode(t, err, model.ErrCodeConflict)

	// Non-admins cannot create or list users, and cannot see that other users exist.
	_, err = acc.CreateUser(ctx, alice, CreateUserInput{Handle: "carol"})
	wantCode(t, err, model.ErrCodeAccessDenied)
	_, err = acc.ListUsers(ctx, alice)
	wantCode(t, err, model.ErrCodeAccessDenied)
	_, err = acc.GetUser(ctx, alice, "bob")
	wantCode(t, err, model.ErrCodeNotFound)
	_, err = acc.GetUser(ctx, alice, "nobody")
	wantCode(t, err, model.ErrCodeNotFound)
	if me, err := acc.GetUser(ctx, alice, "me"); err != nil || me.ID != alice.ID {
		t.Fatalf("GetUser(me) = %+v, %v", me, err)
	}

	// Self-service display name; admin-only flags.
	name := "Alice B"
	if u, err := acc.UpdateUser(ctx, alice, "me", UpdateUserInput{DisplayName: &name}); err != nil || u.DisplayName != name {
		t.Fatalf("self rename = %+v, %v", u, err)
	}
	yes := true
	_, err = acc.UpdateUser(ctx, alice, "me", UpdateUserInput{Admin: &yes})
	wantCode(t, err, model.ErrCodeAccessDenied)
	_, err = acc.UpdateUser(ctx, alice, "bob", UpdateUserInput{DisplayName: &name})
	wantCode(t, err, model.ErrCodeNotFound)

	// Admins cannot lock themselves out.
	no := false
	_, err = acc.UpdateUser(ctx, admin, "me", UpdateUserInput{Admin: &no})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = acc.UpdateUser(ctx, admin, "local", UpdateUserInput{Disabled: &yes})
	wantCode(t, err, model.ErrCodeValidation)

	// Admins can promote and disable others.
	if u, err := acc.UpdateUser(ctx, admin, "BOB", UpdateUserInput{Admin: &yes, Disabled: &yes}); err != nil || !u.IsAdmin || !u.Disabled || u.DisabledAt == "" {
		t.Fatalf("admin update bob = %+v, %v", u, err)
	}
	users, err := acc.ListUsers(ctx, admin)
	if err != nil || len(users) != 3 || users[0].ID != LocalUserID || users[2].ID != bob.ID {
		t.Fatalf("ListUsers = %+v, %v", users, err)
	}
	if u, err := acc.UpdateUser(ctx, admin, "bob", UpdateUserInput{Disabled: &no}); err != nil || u.Disabled {
		t.Fatalf("re-enable bob = %+v, %v", u, err)
	}
}

func TestAccountsTokens(t *testing.T) {
	ctx := context.Background()
	acc, admin := newAccounts(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	acc.now = func() time.Time { return now }

	alice, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: "bob"})
	if err != nil {
		t.Fatal(err)
	}

	tok, err := acc.CreateToken(ctx, alice, "me", CreateTokenInput{Name: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Token, TokenPrefix) || len(tok.Token) != len(TokenPrefix)+64 ||
		!strings.HasPrefix(tok.Token, tok.Prefix) || tok.UserHandle != "alice" || !tok.Active || tok.Name != "laptop" {
		t.Fatalf("token = %+v", tok)
	}
	// The plaintext is never stored.
	var stored int
	if err := acc.db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE token_hash = ? OR token_hash = ?`, tok.Token, HashToken(tok.Token)).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored = %d, %v", stored, err)
	}
	var plain int
	if err := acc.db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE token_hash = ?`, tok.Token).Scan(&plain); err != nil || plain != 0 {
		t.Fatalf("plaintext stored: %d, %v", plain, err)
	}

	u, err := acc.Authenticate(ctx, tok.Token)
	if err != nil || u.ID != alice.ID {
		t.Fatalf("Authenticate = %+v, %v", u, err)
	}
	for _, bad := range []string{"", "ptm_", "nope", tok.Token + "x", strings.ToUpper(tok.Token), "ptm_" + strings.Repeat("a", 300)} {
		_, err := acc.Authenticate(ctx, bad)
		wantCode(t, err, model.ErrCodeUnauthorized)
	}

	// last_used_at is written on first use and then only after the throttle interval.
	lastUsed := func() string {
		var s string
		_ = acc.db.QueryRow(`SELECT COALESCE(last_used_at, '') FROM api_tokens WHERE id = ?`, tok.ID).Scan(&s)
		return s
	}
	first := lastUsed()
	if first == "" {
		t.Fatal("last_used_at not recorded")
	}
	now = now.Add(time.Minute)
	_, _ = acc.Authenticate(ctx, tok.Token)
	if lastUsed() != first {
		t.Fatal("last_used_at rewritten within throttle interval")
	}
	now = now.Add(lastUsedGranularity)
	_, _ = acc.Authenticate(ctx, tok.Token)
	if lastUsed() == first {
		t.Fatal("last_used_at not refreshed after throttle interval")
	}

	// Users manage only their own tokens; admins manage anyone's.
	_, err = acc.CreateToken(ctx, alice, "bob", CreateTokenInput{})
	wantCode(t, err, model.ErrCodeNotFound)
	_, err = acc.ListTokens(ctx, bob, "alice")
	wantCode(t, err, model.ErrCodeNotFound)
	_, err = acc.RevokeToken(ctx, bob, "me", tok.Prefix)
	wantCode(t, err, model.ErrCodeNotFound)
	bobTok, err := acc.CreateToken(ctx, admin, "bob", CreateTokenInput{Name: "ci", TTL: time.Hour})
	if err != nil || bobTok.UserID != bob.ID || bobTok.ExpiresAt == "" {
		t.Fatalf("admin CreateToken for bob = %+v, %v", bobTok, err)
	}
	_, err = acc.CreateToken(ctx, admin, "bob", CreateTokenInput{TTL: -time.Second})
	wantCode(t, err, model.ErrCodeValidation)

	list, err := acc.ListTokens(ctx, alice, "")
	if err != nil || len(list) != 1 || list[0].ID != tok.ID {
		t.Fatalf("alice tokens = %+v, %v", list, err)
	}

	// Expiry.
	if _, err := acc.Authenticate(ctx, bobTok.Token); err != nil {
		t.Fatalf("bob token before expiry: %v", err)
	}
	now = now.Add(2 * time.Hour)
	_, err = acc.Authenticate(ctx, bobTok.Token)
	wantCode(t, err, model.ErrCodeUnauthorized)
	if l, _ := acc.ListTokens(ctx, admin, "bob"); len(l) != 1 || l[0].Active {
		t.Fatalf("expired token listed as %+v", l)
	}

	// Disabled users cannot authenticate or get new tokens; re-enabling restores access.
	yes, no := true, false
	if _, err := acc.UpdateUser(ctx, admin, "alice", UpdateUserInput{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	_, err = acc.Authenticate(ctx, tok.Token)
	wantCode(t, err, model.ErrCodeUnauthorized)
	_, err = acc.CreateToken(ctx, admin, "alice", CreateTokenInput{})
	wantCode(t, err, model.ErrCodeValidation)
	if _, err := acc.UpdateUser(ctx, admin, "alice", UpdateUserInput{Disabled: &no}); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Authenticate(ctx, tok.Token); err != nil {
		t.Fatalf("re-enabled alice: %v", err)
	}

	// Revocation by prefix and by ID; revoking twice is a no-op.
	r, err := acc.RevokeToken(ctx, alice, "me", tok.Prefix)
	if err != nil || r.Active || r.RevokedAt == "" {
		t.Fatalf("revoke = %+v, %v", r, err)
	}
	_, err = acc.Authenticate(ctx, tok.Token)
	wantCode(t, err, model.ErrCodeUnauthorized)
	again, err := acc.RevokeToken(ctx, admin, "alice", "1")
	if err != nil || again.RevokedAt != r.RevokedAt {
		t.Fatalf("second revoke = %+v, %v", again, err)
	}
	_, err = acc.RevokeToken(ctx, alice, "me", "")
	wantCode(t, err, model.ErrCodeValidation)
}

func TestEnsureBootstrapAdmin(t *testing.T) {
	ctx := context.Background()
	acc, admin := newAccounts(t)
	token, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	hash := HashToken(token)

	for _, bad := range []string{"", "abc", strings.Repeat("g", 64)} {
		_, err := acc.EnsureBootstrapAdmin(ctx, "admin", bad)
		wantCode(t, err, model.ErrCodeValidation)
	}
	_, err = acc.EnsureBootstrapAdmin(ctx, "me", hash)
	wantCode(t, err, model.ErrCodeValidation)

	u, err := acc.EnsureBootstrapAdmin(ctx, "admin", strings.ToUpper(hash))
	if err != nil || u.Handle != "admin" || !u.IsAdmin {
		t.Fatalf("bootstrap = %+v, %v", u, err)
	}
	if got, err := acc.Authenticate(ctx, token); err != nil || got.ID != u.ID {
		t.Fatalf("bootstrap token auth = %+v, %v", got, err)
	}
	// Idempotent.
	if again, err := acc.EnsureBootstrapAdmin(ctx, "admin", hash); err != nil || again.ID != u.ID {
		t.Fatalf("second bootstrap = %+v, %v", again, err)
	}
	if l, _ := acc.ListTokens(ctx, admin, "admin"); len(l) != 1 {
		t.Fatalf("bootstrap tokens = %+v", l)
	}

	// Operator changes stick: a revoked bootstrap token is not revived, and a demoted user
	// is not re-promoted.
	if _, err := acc.RevokeToken(ctx, admin, "admin", "bootstrap"); err == nil {
		t.Fatal("revoked by a non-existent prefix")
	}
	if _, err := acc.RevokeToken(ctx, u, "me", TokenPrefix+"bootstrap"); err != nil {
		t.Fatal(err)
	}
	no := false
	if _, err := acc.UpdateUser(ctx, admin, "admin", UpdateUserInput{Admin: &no}); err != nil {
		t.Fatal(err)
	}
	if again, err := acc.EnsureBootstrapAdmin(ctx, "admin", hash); err != nil || again.IsAdmin {
		t.Fatalf("bootstrap after demotion = %+v, %v", again, err)
	}
	_, err = acc.Authenticate(ctx, token)
	wantCode(t, err, model.ErrCodeUnauthorized)

	// The same digest cannot be claimed by another user.
	_, err = acc.EnsureBootstrapAdmin(ctx, "other", hash)
	wantCode(t, err, model.ErrCodeConflict)
	if _, err := acc.GetUser(ctx, admin, "other"); !isAppCode(err, model.ErrCodeNotFound) {
		t.Fatalf("failed bootstrap left user behind: %v", err)
	}

	// Bootstrapping the built-in local user gives it a token (the single-user migration path).
	tok2, _ := GenerateToken()
	if u, err := acc.EnsureBootstrapAdmin(ctx, "local", HashToken(tok2)); err != nil || u.ID != LocalUserID {
		t.Fatalf("bootstrap local = %+v, %v", u, err)
	}
	if got, err := acc.Authenticate(ctx, tok2); err != nil || got.ID != LocalUserID {
		t.Fatalf("local token auth = %+v, %v", got, err)
	}
}

func TestLocalUserCannotBeDeleted(t *testing.T) {
	acc, _ := newAccounts(t)
	if _, err := acc.db.Exec(`DELETE FROM users WHERE id = 1`); err == nil {
		t.Fatal("deleted the local user")
	}
}

func TestParseTTL(t *testing.T) {
	cases := map[string]time.Duration{"": 0, "30d": 30 * 24 * time.Hour, "90m": 90 * time.Minute, " 1h ": time.Hour}
	for in, want := range cases {
		if got, err := ParseTTL(in); err != nil || got != want {
			t.Errorf("ParseTTL(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"0d", "-1h", "abc", "1.5d", "99999d", "0s"} {
		if _, err := ParseTTL(in); err == nil {
			t.Errorf("ParseTTL(%q) succeeded", in)
		}
	}
}
