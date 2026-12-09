package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// linkNoticeEvery is how often agents on a computer without ptm-link hear about it.
const linkNoticeEvery = 24 * time.Hour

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

// TakeLinkNotice reports whether an agent calling from addr should hear about ptm-link now:
// never once ptm-link has connected from there or the user declined it, and at most once a
// day otherwise. A true answer counts as telling them.
func (s *Store) TakeLinkNotice(ctx context.Context, addr string) (bool, error) {
	if addr = strings.TrimSpace(addr); addr == "" {
		return false, nil
	}
	show := false
	err := s.withTx(ctx, func(tx *Tx) error {
		var linked, noticed, declined sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT linked_at, noticed_at, declined_at FROM link_devices WHERE owner_id = ? AND addr = ?`,
			tx.userID, addr).Scan(&linked, &noticed, &declined)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if linked.Valid || declined.Valid || (noticed.Valid && !olderThan(noticed.String, linkNoticeEvery)) {
			return nil
		}
		show = true
		_, err = tx.ExecContext(ctx, `INSERT INTO link_devices(owner_id, addr, noticed_at) VALUES (?, ?, ?)
			ON CONFLICT(owner_id, addr) DO UPDATE SET noticed_at = excluded.noticed_at`, tx.userID, addr, nowUTC())
		return err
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
