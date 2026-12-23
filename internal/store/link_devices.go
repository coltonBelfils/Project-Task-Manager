package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// maxLinkAddrs caps the addresses one ptm-link connection may report.
const maxLinkAddrs = 16

// LinkSeen records that ptm-link is connected from these addresses of the user's computer.
func (s *Store) LinkSeen(ctx context.Context, addrs []string) error {
	now := nowUTC()
	return s.withTx(ctx, func(tx *Tx) error {
		seen := map[string]bool{}
		for _, a := range addrs {
			if a = strings.TrimSpace(a); a == "" || seen[a] || len(seen) >= maxLinkAddrs {
				continue
			}
			seen[a] = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO link_devices(owner_id, addr, linked_at) VALUES (?, ?, ?)
				ON CONFLICT(owner_id, addr) DO UPDATE SET linked_at = excluded.linked_at`, tx.userID, a, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// LinkNoticeDue reports whether agents calling from addr should hear about ptm-link: until it
// has connected from there, or the user declined it there.
func (s *Store) LinkNoticeDue(ctx context.Context, addr string) (bool, error) {
	if addr = strings.TrimSpace(addr); addr == "" {
		return false, nil
	}
	show := false
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var linked, declined sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT linked_at, declined_at FROM link_devices WHERE owner_id = ? AND addr = ?`,
			tx.userID, addr).Scan(&linked, &declined)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		show = !linked.Valid && !declined.Valid
		return nil
	})
	return show, err
}

// DeclineLink stops the ptm-link notice for agents calling from addr. on undoes it.
func (s *Store) DeclineLink(ctx context.Context, addr string, declined bool) error {
	if addr = strings.TrimSpace(addr); addr == "" {
		return nil
	}
	var at any
	if declined {
		at = nowUTC()
	}
	return s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO link_devices(owner_id, addr, declined_at) VALUES (?, ?, ?)
			ON CONFLICT(owner_id, addr) DO UPDATE SET declined_at = excluded.declined_at`, tx.userID, addr, at)
		return err
	})
}

// LinkSeenAt is when ptm-link last connected from addr, or "" if it never has.
func (s *Store) LinkSeenAt(ctx context.Context, addr string) (string, error) {
	var at sql.NullString
	err := s.withReadTx(ctx, func(tx *Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT linked_at FROM link_devices WHERE owner_id = ? AND addr = ?`, tx.userID, strings.TrimSpace(addr)).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return at.String, err
}
