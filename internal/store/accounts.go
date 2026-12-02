package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ptm/internal/model"
)

// Accounts manages users and API tokens. Unlike Store it is not scoped to one owner: every
// method that reads or changes an account takes the acting user and enforces the policy:
//
//   - admins can list, create and update users and manage anyone's tokens;
//   - other users can see themselves, change their own display name, and manage their own tokens;
//   - nobody can remove their own admin flag or disable themselves (no self-lockout);
//   - disabled users, and revoked or expired tokens, never authenticate.
//
// Lookups a user is not allowed to make fail as NOT_FOUND rather than FORBIDDEN where the
// difference would reveal whether another account exists.
type Accounts struct {
	db  *sql.DB
	now func() time.Time
}

// NewAccounts returns the account service for db.
func NewAccounts(db *sql.DB) *Accounts {
	return &Accounts{db: db, now: time.Now}
}

const (
	// TokenPrefix starts every ptm API token, so leaked tokens are recognizable.
	TokenPrefix = "ptm_"
	// tokenRandomBytes is the token's entropy: 32 bytes, 64 hex characters.
	tokenRandomBytes = 32
	// tokenDisplayPrefixLen is how much of a token is kept in clear to identify it.
	tokenDisplayPrefixLen = len(TokenPrefix) + 8
	// maxTokenLength bounds what Authenticate will hash.
	maxTokenLength = 256
	// lastUsedGranularity throttles last_used_at writes, so authentication is not a write
	// on every request.
	lastUsedGranularity = 15 * time.Minute
	// MeHandle refers to the acting user wherever a handle is accepted.
	MeHandle = "me"
)

var handlePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// reservedHandles cannot be used for new users: "me" is an alias for the acting user and
// "local" is the built-in local user.
var reservedHandles = map[string]bool{MeHandle: true, "local": true}

// GenerateToken returns a new random API token.
func GenerateToken() (string, error) {
	b := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return TokenPrefix + hex.EncodeToString(b), nil
}

// HashToken returns the lowercase SHA-256 hex digest under which a token is stored.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidTokenHash reports whether s is a lowercase SHA-256 hex digest.
func ValidTokenHash(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NormalizeHandle lowercases and validates a user handle.
func NormalizeHandle(handle string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(handle))
	if !handlePattern.MatchString(h) {
		return "", model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("invalid user handle %q", handle),
			"use 2-32 characters: a lowercase letter, then lowercase letters, digits, '-' or '_'")
	}
	return h, nil
}

func errUnauthorized() error {
	return model.NewAppError(model.ErrCodeUnauthorized, "invalid or expired API token", "")
}

func errAdminOnly() error {
	return model.NewAppError(model.ErrCodeAccessDenied, "this action requires an admin", "")
}

func errUserNotFound(handle string) error {
	return model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("user %q not found", handle), "")
}

func (a *Accounts) nowString() string {
	return a.now().UTC().Format(time.RFC3339Nano)
}

const userColumns = `id, handle, display_name, is_admin, COALESCE(disabled_at, ''), created_at, updated_at`

func scanUser(sc rowScanner) (model.User, error) {
	var u model.User
	var admin int
	if err := sc.Scan(&u.ID, &u.Handle, &u.DisplayName, &admin, &u.DisabledAt, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return model.User{}, err
	}
	u.IsAdmin = admin == 1
	u.Disabled = u.DisabledAt != ""
	return u, nil
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func userByIDTx(ctx context.Context, q queryRower, id int64) (model.User, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return model.User{}, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("user %d not found", id), "")
	}
	return u, err
}

func userByHandleTx(ctx context.Context, q queryRower, handle string) (model.User, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE LOWER(handle) = LOWER(?)`, handle))
	if errors.Is(err, sql.ErrNoRows) {
		return model.User{}, errUserNotFound(handle)
	}
	return u, err
}

// UserByID returns a user without any policy check, for code that already authenticated
// the caller (such as the local CLI resolving the local user).
func (a *Accounts) UserByID(ctx context.Context, id int64) (model.User, error) {
	return userByIDTx(ctx, a.db, id)
}

// targetUser resolves handle ("me" or empty means the actor) to a user the actor may manage.
// Non-admins can only resolve themselves; any other handle is NOT_FOUND to them.
func (a *Accounts) targetUser(ctx context.Context, q queryRower, actor model.User, handle string) (model.User, error) {
	h := strings.TrimSpace(handle)
	if h == "" || strings.EqualFold(h, MeHandle) || strings.EqualFold(h, actor.Handle) {
		return userByIDTx(ctx, q, actor.ID)
	}
	if !actor.IsAdmin {
		return model.User{}, errUserNotFound(h)
	}
	return userByHandleTx(ctx, q, h)
}

// Authenticate resolves a bearer token to its active user. Any failure (unknown, malformed,
// revoked or expired token, disabled user) is the same UNAUTHORIZED error.
func (a *Accounts) Authenticate(ctx context.Context, token string) (model.User, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, TokenPrefix) || len(token) > maxTokenLength {
		return model.User{}, errUnauthorized()
	}
	var tokenID int64
	var expires, revoked, lastUsed string
	var userID int64
	err := a.db.QueryRowContext(ctx, `
		SELECT id, user_id, COALESCE(expires_at, ''), COALESCE(revoked_at, ''), COALESCE(last_used_at, '')
		FROM api_tokens WHERE token_hash = ?`, HashToken(token)).
		Scan(&tokenID, &userID, &expires, &revoked, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return model.User{}, errUnauthorized()
	}
	if err != nil {
		return model.User{}, err
	}
	now := a.now().UTC()
	if revoked != "" || expiredAt(expires, now) {
		return model.User{}, errUnauthorized()
	}
	user, err := userByIDTx(ctx, a.db, userID)
	if err != nil || user.Disabled {
		if err != nil && !isAppCode(err, model.ErrCodeNotFound) {
			return model.User{}, err
		}
		return model.User{}, errUnauthorized()
	}
	if t, perr := time.Parse(time.RFC3339Nano, lastUsed); lastUsed == "" || perr != nil || now.Sub(t) >= lastUsedGranularity {
		// Best effort: a failed bookkeeping write must not fail the request.
		_, _ = a.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`,
			now.Format(time.RFC3339Nano), tokenID)
	}
	return user, nil
}

func expiredAt(expires string, now time.Time) bool {
	if expires == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, expires)
	return err != nil || !now.Before(t)
}

func isAppCode(err error, code string) bool {
	var appErr *model.AppError
	return errors.As(err, &appErr) && appErr.Code == code
}

// GetUser returns a user the actor may see: themselves, or anyone for an admin.
func (a *Accounts) GetUser(ctx context.Context, actor model.User, handle string) (model.User, error) {
	return a.targetUser(ctx, a.db, actor, handle)
}

// ListUsers lists every user. Admin only.
func (a *Accounts) ListUsers(ctx context.Context, actor model.User) ([]model.User, error) {
	if !actor.IsAdmin {
		return nil, errAdminOnly()
	}
	rows, err := a.db.QueryContext(ctx, `SELECT `+userColumns+` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateUserInput describes a new user.
type CreateUserInput struct {
	Handle      string
	DisplayName string
	Admin       bool
}

// CreateUser adds a user. Admin only.
func (a *Accounts) CreateUser(ctx context.Context, actor model.User, in CreateUserInput) (model.User, error) {
	if !actor.IsAdmin {
		return model.User{}, errAdminOnly()
	}
	handle, err := NormalizeHandle(in.Handle)
	if err != nil {
		return model.User{}, err
	}
	if reservedHandles[handle] {
		return model.User{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("user handle %q is reserved", handle), "")
	}
	return a.insertUser(ctx, a.db, handle, strings.TrimSpace(in.DisplayName), in.Admin)
}

type execQuerier interface {
	queryRower
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (a *Accounts) insertUser(ctx context.Context, q execQuerier, handle, displayName string, admin bool) (model.User, error) {
	if _, err := userByHandleTx(ctx, q, handle); err == nil {
		return model.User{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("user %q already exists", handle), "")
	} else if !isAppCode(err, model.ErrCodeNotFound) {
		return model.User{}, err
	}
	now := a.nowString()
	res, err := q.ExecContext(ctx, `
		INSERT INTO users(handle, display_name, is_admin, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		handle, displayName, boolInt(admin), now, now)
	if err != nil {
		return model.User{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return model.User{}, err
	}
	return userByIDTx(ctx, q, id)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpdateUserInput changes a user. Nil fields are left unchanged.
type UpdateUserInput struct {
	DisplayName *string
	Admin       *bool
	Disabled    *bool
}

// UpdateUser changes a user. Users may change their own display name; admin and disabled
// flags are admin only, and nobody can demote or disable themselves.
func (a *Accounts) UpdateUser(ctx context.Context, actor model.User, handle string, in UpdateUserInput) (model.User, error) {
	var out model.User
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		target, err := a.targetUser(ctx, tx, actor, handle)
		if err != nil {
			return err
		}
		self := target.ID == actor.ID
		if (in.Admin != nil || in.Disabled != nil) && !actor.IsAdmin {
			return errAdminOnly()
		}
		if self && ((in.Admin != nil && !*in.Admin) || (in.Disabled != nil && *in.Disabled)) {
			return model.NewAppError(model.ErrCodeValidation, "you cannot remove your own admin access or disable yourself",
				"ask another admin to do it")
		}
		now := a.nowString()
		if in.DisplayName != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET display_name = ?, updated_at = ? WHERE id = ?`,
				strings.TrimSpace(*in.DisplayName), now, target.ID); err != nil {
				return err
			}
		}
		if in.Admin != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET is_admin = ?, updated_at = ? WHERE id = ?`,
				boolInt(*in.Admin), now, target.ID); err != nil {
				return err
			}
		}
		if in.Disabled != nil && *in.Disabled != target.Disabled {
			var disabledAt any
			if *in.Disabled {
				disabledAt = now
			}
			if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled_at = ?, updated_at = ? WHERE id = ?`,
				disabledAt, now, target.ID); err != nil {
				return err
			}
		}
		out, err = userByIDTx(ctx, tx, target.ID)
		return err
	})
	return out, err
}

// CreateTokenInput describes a new API token.
type CreateTokenInput struct {
	Name string
	// TTL, when positive, makes the token expire that long after creation.
	TTL time.Duration
}

// CreateToken issues a token for the user named by handle ("me" for the actor). Users can
// create their own tokens; admins can create anyone's. The plaintext is returned only here.
func (a *Accounts) CreateToken(ctx context.Context, actor model.User, handle string, in CreateTokenInput) (model.NewAPIToken, error) {
	if in.TTL < 0 {
		return model.NewAPIToken{}, model.NewAppError(model.ErrCodeValidation, "token lifetime must be positive", "")
	}
	token, err := GenerateToken()
	if err != nil {
		return model.NewAPIToken{}, err
	}
	var out model.NewAPIToken
	err = a.withTx(ctx, func(tx *sql.Tx) error {
		target, err := a.targetUser(ctx, tx, actor, handle)
		if err != nil {
			return err
		}
		if target.Disabled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("user %q is disabled", target.Handle), "")
		}
		var expires any
		if in.TTL > 0 {
			expires = a.now().UTC().Add(in.TTL).Format(time.RFC3339Nano)
		}
		id, err := a.insertToken(ctx, tx, target.ID, strings.TrimSpace(in.Name), HashToken(token), token[:tokenDisplayPrefixLen], expires)
		if err != nil {
			return err
		}
		out.APIToken, err = tokenByIDTx(ctx, tx, id, a.now())
		return err
	})
	if err != nil {
		return model.NewAPIToken{}, err
	}
	out.Token = token
	return out, nil
}

func (a *Accounts) insertToken(ctx context.Context, q execQuerier, userID int64, name, hash, prefix string, expires any) (int64, error) {
	res, err := q.ExecContext(ctx, `
		INSERT INTO api_tokens(user_id, name, token_hash, token_prefix, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, userID, name, hash, prefix, a.nowString(), expires)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const tokenColumns = `t.id, t.user_id, u.handle, t.name, t.token_prefix, t.created_at,
	COALESCE(t.last_used_at, ''), COALESCE(t.expires_at, ''), COALESCE(t.revoked_at, '')`

func scanToken(sc rowScanner, now time.Time) (model.APIToken, error) {
	var t model.APIToken
	if err := sc.Scan(&t.ID, &t.UserID, &t.UserHandle, &t.Name, &t.Prefix, &t.CreatedAt,
		&t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt); err != nil {
		return model.APIToken{}, err
	}
	t.Active = t.RevokedAt == "" && !expiredAt(t.ExpiresAt, now.UTC())
	return t, nil
}

func tokenByIDTx(ctx context.Context, q queryRower, id int64, now time.Time) (model.APIToken, error) {
	return scanToken(q.QueryRowContext(ctx, `SELECT `+tokenColumns+`
		FROM api_tokens t JOIN users u ON u.id = t.user_id WHERE t.id = ?`, id), now)
}

// ListTokens lists the tokens of the user named by handle ("me" for the actor), newest
// first. Users see their own; admins can see anyone's.
func (a *Accounts) ListTokens(ctx context.Context, actor model.User, handle string) ([]model.APIToken, error) {
	target, err := a.targetUser(ctx, a.db, actor, handle)
	if err != nil {
		return nil, err
	}
	rows, err := a.db.QueryContext(ctx, `SELECT `+tokenColumns+`
		FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.user_id = ? ORDER BY t.id DESC`, target.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := a.now()
	out := []model.APIToken{}
	for rows.Next() {
		t, err := scanToken(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken revokes one of the named user's tokens, identified by its ID or its displayed
// prefix. Revoking an already revoked token is a no-op that returns it.
func (a *Accounts) RevokeToken(ctx context.Context, actor model.User, handle, ref string) (model.APIToken, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return model.APIToken{}, model.NewAppError(model.ErrCodeValidation, "token ID or prefix is required", "")
	}
	var out model.APIToken
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		target, err := a.targetUser(ctx, tx, actor, handle)
		if err != nil {
			return err
		}
		var id int64
		if n, perr := strconv.ParseInt(ref, 10, 64); perr == nil {
			err = tx.QueryRowContext(ctx, `SELECT id FROM api_tokens WHERE id = ? AND user_id = ?`, n, target.ID).Scan(&id)
		} else {
			var matches int
			err = tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0) FROM api_tokens WHERE token_prefix = ? AND user_id = ?`,
				ref, target.ID).Scan(&matches, &id)
			if err == nil && matches == 0 {
				err = sql.ErrNoRows
			} else if err == nil && matches > 1 {
				return model.NewAppError(model.ErrCodeValidation,
					fmt.Sprintf("token prefix %q matches %d tokens", ref, matches), "revoke it by ID")
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return model.NewAppError(model.ErrCodeNotFound,
				fmt.Sprintf("token %q not found for user %q", ref, target.Handle), "list tokens to see their IDs")
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			a.nowString(), id); err != nil {
			return err
		}
		out, err = tokenByIDTx(ctx, tx, id, a.now())
		return err
	})
	return out, err
}

// EnsureBootstrapAdmin makes a hosted deployment usable on first start without storing a
// plaintext token anywhere: if no user named handle exists, it is created as an admin, and a
// token with the given SHA-256 digest is registered for that user unless that digest is
// already known. It never changes an existing user's flags and never revives a revoked
// token, so an operator's later changes stick across restarts. It is safe to call on every
// start. It fails if the digest belongs to a different user.
func (a *Accounts) EnsureBootstrapAdmin(ctx context.Context, handle, tokenHash string) (model.User, error) {
	h, err := NormalizeHandle(handle)
	if err != nil {
		return model.User{}, err
	}
	if h == MeHandle {
		return model.User{}, model.NewAppError(model.ErrCodeValidation, `"me" cannot be a user handle`, "")
	}
	tokenHash = strings.ToLower(strings.TrimSpace(tokenHash))
	if !ValidTokenHash(tokenHash) {
		return model.User{}, model.NewAppError(model.ErrCodeValidation,
			"bootstrap token digest must be 64 hex characters (the SHA-256 of the token)", "")
	}
	var out model.User
	err = a.withTx(ctx, func(tx *sql.Tx) error {
		user, err := userByHandleTx(ctx, tx, h)
		if isAppCode(err, model.ErrCodeNotFound) {
			user, err = a.insertUser(ctx, tx, h, "", true)
		}
		if err != nil {
			return err
		}
		var owner int64
		err = tx.QueryRowContext(ctx, `SELECT user_id FROM api_tokens WHERE token_hash = ?`, tokenHash).Scan(&owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := a.insertToken(ctx, tx, user.ID, "bootstrap", tokenHash, TokenPrefix+"bootstrap", nil); err != nil {
				return err
			}
		case err != nil:
			return err
		case owner != user.ID:
			return model.NewAppError(model.ErrCodeConflict,
				fmt.Sprintf("the bootstrap token is registered to another user, not %q", h), "")
		}
		out = user
		return nil
	})
	return out, err
}

func (a *Accounts) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ParseTTL parses a token lifetime: a Go duration ("720h", "90m") or a whole number of days
// ("30d"). Empty means no expiry.
func ParseTTL(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	bad := model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid token lifetime %q", s),
		`use days like "30d" or a duration like "720h"`)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 || n > 3650 {
			return 0, bad
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, bad
	}
	return d, nil
}
