package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"ptm/internal/model"
)

const (
	// EnrollTTL is how long a device-code enrollment request waits for approval/claim.
	EnrollTTL = 10 * time.Minute
	// EnrollPollIntervalSec tells ptm-link how often to poll.
	EnrollPollIntervalSec = 2
	// maxPendingEnrollments caps pending requests server-wide.
	maxPendingEnrollments = 10
	// maxEnrollPerIPWindow caps requests created from one client IP in enrollIPWindow.
	maxEnrollPerIPWindow = 5
	enrollIPWindow       = 5 * time.Minute
	enrollPruneAge       = 24 * time.Hour
	enrollCodeAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // unambiguous 32-char alphabet
)

// CreateEnrollmentInput holds metadata sent by a new machine requesting enrollment.
type CreateEnrollmentInput struct {
	Machine    string
	OS         string
	Arch       string
	ClientAddr string
}

// NormalizeEnrollCode normalizes a user-facing enrollment code (case/hyphen/space insensitive)
// to XXXX-XXXX using the unambiguous alphabet.
func NormalizeEnrollCode(raw string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' {
			continue
		}
		if !strings.ContainsRune(enrollCodeAlphabet, r) {
			return "", validationErr(fmt.Sprintf("invalid enrollment code %q", raw))
		}
		b.WriteRune(r)
	}
	s := b.String()
	if len(s) != 8 {
		return "", validationErr(fmt.Sprintf("invalid enrollment code %q (expected 8 characters like ABCD-EFGH)", raw))
	}
	return s[:4] + "-" + s[4:], nil
}

func generateEnrollCode() (string, error) {
	max := big.NewInt(int64(len(enrollCodeAlphabet)))
	var b strings.Builder
	for i := 0; i < 8; i++ {
		if i == 4 {
			b.WriteByte('-')
		}
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("generate enrollment code: %w", err)
		}
		b.WriteByte(enrollCodeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

func generatePollToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate poll token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

const enrollColumns = `e.id, e.user_code, e.machine, e.os, e.arch, e.client_addr, e.status, e.token_name,
	COALESCE(u.handle, ''), e.issued_token_id, e.created_at, e.expires_at, e.decided_at, e.claimed_at`

func scanEnrollment(sc rowScanner) (model.LinkEnrollment, error) {
	var e model.LinkEnrollment
	var issued sql.NullInt64
	if err := sc.Scan(&e.ID, &e.UserCode, &e.Machine, &e.OS, &e.Arch, &e.ClientAddr, &e.Status,
		&e.TokenName, &e.ApprovedBy, &issued, &e.CreatedAt, &e.ExpiresAt, &e.DecidedAt, &e.ClaimedAt); err != nil {
		return model.LinkEnrollment{}, err
	}
	if issued.Valid {
		v := issued.Int64
		e.IssuedTokenID = &v
	}
	return e, nil
}

func (a *Accounts) expireAndPruneEnrollmentsTx(ctx context.Context, tx *sql.Tx, now string, pruneBefore string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ? WHERE status IN (?, ?) AND expires_at <= ?`,
		model.EnrollExpired, model.EnrollPending, model.EnrollApproved, now); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM link_enrollments WHERE status NOT IN (?, ?) AND created_at < ?`,
		model.EnrollPending, model.EnrollApproved, pruneBefore)
	return err
}

// CreateEnrollment records a new pending device-code enrollment request. It never creates an
// API token: the token is minted only inside PollAndClaimEnrollment after an admin approves.
func (a *Accounts) CreateEnrollment(ctx context.Context, in CreateEnrollmentInput) (model.StartEnrollmentResult, error) {
	machine := cleanName(in.Machine, 128)
	if machine == "" {
		return model.StartEnrollmentResult{}, validationErr("machine name is required")
	}
	osName := cleanName(in.OS, 32)
	arch := cleanName(in.Arch, 32)
	addr := cleanName(in.ClientAddr, 64)

	nowTime := a.now().UTC()
	now := nowTime.Format(time.RFC3339Nano)
	expiresAt := nowTime.Add(EnrollTTL).Format(time.RFC3339Nano)
	ipSince := nowTime.Add(-enrollIPWindow).Format(time.RFC3339Nano)
	pruneBefore := nowTime.Add(-enrollPruneAge).Format(time.RFC3339Nano)

	pollToken, err := generatePollToken()
	if err != nil {
		return model.StartEnrollmentResult{}, err
	}
	pollHash := HashToken(pollToken)

	var out model.StartEnrollmentResult
	err = a.withTx(ctx, func(tx *sql.Tx) error {
		if err := a.expireAndPruneEnrollmentsTx(ctx, tx, now, pruneBefore); err != nil {
			return err
		}
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM link_enrollments WHERE status = ?`, model.EnrollPending).Scan(&pending); err != nil {
			return err
		}
		if pending >= maxPendingEnrollments {
			return model.NewAppError(model.ErrCodeConflict, "too many pending enrollment requests",
				"Approve or deny existing requests in the Web UI (or ask the server operator), then try again.")
		}
		if addr != "" {
			var recent int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM link_enrollments WHERE client_addr = ? AND created_at >= ?`, addr, ipSince).Scan(&recent); err != nil {
				return err
			}
			if recent >= maxEnrollPerIPWindow {
				return model.NewAppError(model.ErrCodeConflict, "too many enrollment requests from this address",
					"Wait a few minutes, or approve or deny an existing request in the Web UI.")
			}
		}
		var id int64
		var code string
		for attempt := 0; attempt < 5; attempt++ {
			code, err = generateEnrollCode()
			if err != nil {
				return err
			}
			res, ierr := tx.ExecContext(ctx, `INSERT INTO link_enrollments(user_code, poll_token_hash, machine, os, arch, client_addr, status, created_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, code, pollHash, machine, osName, arch, addr, model.EnrollPending, now, expiresAt)
			if ierr == nil {
				id, err = res.LastInsertId()
				if err != nil {
					return err
				}
				break
			}
			if !strings.Contains(ierr.Error(), "user_code") {
				return ierr
			}
		}
		if id == 0 {
			return errors.New("failed to allocate unique enrollment code")
		}
		out = model.StartEnrollmentResult{
			ID:              id,
			UserCode:        code,
			PollToken:       pollToken,
			Machine:         machine,
			ExpiresAt:       expiresAt,
			PollIntervalSec: EnrollPollIntervalSec,
		}
		return nil
	})
	return out, err
}

// ListPendingEnrollments returns unexpired pending enrollment requests, newest first (admin only).
func (a *Accounts) ListPendingEnrollments(ctx context.Context, actor model.User) ([]model.LinkEnrollment, error) {
	if !actor.IsAdmin {
		return nil, errAdminOnly()
	}
	nowTime := a.now().UTC()
	now := nowTime.Format(time.RFC3339Nano)
	pruneBefore := nowTime.Add(-enrollPruneAge).Format(time.RFC3339Nano)
	out := []model.LinkEnrollment{}
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		if err := a.expireAndPruneEnrollmentsTx(ctx, tx, now, pruneBefore); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+enrollColumns+`
			FROM link_enrollments e LEFT JOIN users u ON u.id = e.approved_by_user_id
			WHERE e.status = ? ORDER BY e.created_at DESC, e.id DESC`, model.EnrollPending)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanEnrollment(rows)
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

func resolveEnrollmentTx(ctx context.Context, tx *sql.Tx, ref string) (model.LinkEnrollment, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return model.LinkEnrollment{}, validationErr("enrollment code or ID is required")
	}
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil && id > 0 {
		e, err := scanEnrollment(tx.QueryRowContext(ctx, `SELECT `+enrollColumns+`
			FROM link_enrollments e LEFT JOIN users u ON u.id = e.approved_by_user_id WHERE e.id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return model.LinkEnrollment{}, notFoundErr(fmt.Sprintf("enrollment %d not found", id))
		}
		return e, err
	}
	code, err := NormalizeEnrollCode(ref)
	if err != nil {
		return model.LinkEnrollment{}, err
	}
	e, err := scanEnrollment(tx.QueryRowContext(ctx, `SELECT `+enrollColumns+`
		FROM link_enrollments e LEFT JOIN users u ON u.id = e.approved_by_user_id WHERE e.user_code = ?`, code))
	if errors.Is(err, sql.ErrNoRows) {
		return model.LinkEnrollment{}, notFoundErr(fmt.Sprintf("enrollment %s not found", code))
	}
	return e, err
}

// ApproveEnrollment marks a pending enrollment approved for targetHandle (default actor).
// No API token is minted until the waiting machine calls PollAndClaimEnrollment.
func (a *Accounts) ApproveEnrollment(ctx context.Context, actor model.User, ref, tokenName, targetHandle string) (model.LinkEnrollment, error) {
	if !actor.IsAdmin {
		return model.LinkEnrollment{}, errAdminOnly()
	}
	now := a.now().UTC().Format(time.RFC3339Nano)
	var out model.LinkEnrollment
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		e, err := resolveEnrollmentTx(ctx, tx, ref)
		if err != nil {
			return err
		}
		if e.Status == model.EnrollPending && e.ExpiresAt <= now {
			_, _ = tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ? WHERE id = ? AND status = ?`, model.EnrollExpired, e.ID, model.EnrollPending)
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s has expired", e.UserCode), "Re-run `ptm-link setup` on that computer to get a new code.")
		}
		if e.Status != model.EnrollPending {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s is already %s", e.UserCode, e.Status), "")
		}
		target, err := a.targetUser(ctx, tx, actor, targetHandle)
		if err != nil {
			return err
		}
		if target.Disabled {
			return validationErr(fmt.Sprintf("user %q is disabled", target.Handle))
		}
		label := cleanName(tokenName, 128)
		if label == "" {
			label = e.Machine
		}
		res, err := tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ?, approved_by_user_id = ?, token_name = ?, decided_at = ?
			WHERE id = ? AND status = ?`, model.EnrollApproved, target.ID, label, now, e.ID, model.EnrollPending)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s is no longer pending", e.UserCode), "")
		}
		out, err = resolveEnrollmentTx(ctx, tx, strconv.FormatInt(e.ID, 10))
		return err
	})
	return out, err
}

// DenyEnrollment marks a pending enrollment denied (admin only).
func (a *Accounts) DenyEnrollment(ctx context.Context, actor model.User, ref string) (model.LinkEnrollment, error) {
	if !actor.IsAdmin {
		return model.LinkEnrollment{}, errAdminOnly()
	}
	now := a.now().UTC().Format(time.RFC3339Nano)
	var out model.LinkEnrollment
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		e, err := resolveEnrollmentTx(ctx, tx, ref)
		if err != nil {
			return err
		}
		if e.Status == model.EnrollPending && e.ExpiresAt <= now {
			_, _ = tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ? WHERE id = ? AND status = ?`, model.EnrollExpired, e.ID, model.EnrollPending)
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s has expired", e.UserCode), "")
		}
		if e.Status != model.EnrollPending {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s is already %s", e.UserCode, e.Status), "")
		}
		res, err := tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ?, approved_by_user_id = ?, decided_at = ?
			WHERE id = ? AND status = ?`, model.EnrollDenied, actor.ID, now, e.ID, model.EnrollPending)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("enrollment %s is no longer pending", e.UserCode), "")
		}
		out, err = resolveEnrollmentTx(ctx, tx, strconv.FormatInt(e.ID, 10))
		return err
	})
	return out, err
}

// PollAndClaimEnrollment checks the status of the enrollment identified by pollToken. If it is
// approved and unexpired, it atomically mints a fresh API token, marks the enrollment claimed,
// and returns the plaintext token exactly once.
func (a *Accounts) PollAndClaimEnrollment(ctx context.Context, pollToken string) (model.PollEnrollmentResult, error) {
	pollToken = strings.TrimSpace(pollToken)
	if pollToken == "" || len(pollToken) > maxTokenLength {
		return model.PollEnrollmentResult{}, notFoundErr("enrollment not found")
	}
	hash := HashToken(pollToken)
	now := a.now().UTC().Format(time.RFC3339Nano)
	var out model.PollEnrollmentResult
	err := a.withTx(ctx, func(tx *sql.Tx) error {
		var id int64
		var status, tokenName, expiresAt string
		var targetUserID sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT id, status, approved_by_user_id, token_name, expires_at FROM link_enrollments WHERE poll_token_hash = ?`,
			hash).Scan(&id, &status, &targetUserID, &tokenName, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr("enrollment not found")
		}
		if err != nil {
			return err
		}
		if (status == model.EnrollPending || status == model.EnrollApproved) && expiresAt <= now {
			if _, err := tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ? WHERE id = ?`, model.EnrollExpired, id); err != nil {
				return err
			}
			out = model.PollEnrollmentResult{Status: model.EnrollExpired}
			return nil
		}
		if status != model.EnrollApproved {
			out = model.PollEnrollmentResult{Status: status, ExpiresAt: expiresAt}
			return nil
		}
		if !targetUserID.Valid {
			return model.NewAppError(model.ErrCodeConflict, "enrollment has no approving user", "")
		}
		target, err := userByIDTx(ctx, tx, targetUserID.Int64)
		if err != nil {
			return err
		}
		if target.Disabled {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("user %q is disabled", target.Handle), "")
		}
		tok, err := GenerateToken()
		if err != nil {
			return err
		}
		prefix := tok[:tokenDisplayPrefixLen]
		tokID, err := a.insertToken(ctx, tx, target.ID, tokenName, HashToken(tok), prefix, nil)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE link_enrollments SET status = ?, claimed_at = ?, issued_token_id = ?
			WHERE id = ? AND status = ?`, model.EnrollClaimed, now, tokID, id, model.EnrollApproved)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return model.NewAppError(model.ErrCodeConflict, "enrollment was already claimed", "")
		}
		out = model.PollEnrollmentResult{
			Status:    model.EnrollApproved,
			Token:     tok,
			Prefix:    prefix,
			Handle:    target.Handle,
			TokenName: tokenName,
		}
		return nil
	})
	return out, err
}
