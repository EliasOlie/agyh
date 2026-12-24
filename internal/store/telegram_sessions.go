package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const maxTelegramMsgSessions = 2000

// SaveTelegramMsgSession persists a Telegram message_id -> session reference
// mapping so swipe-replies keep working after bridge restarts.
func (s *Store) SaveTelegramMsgSession(ctx context.Context, msgID int64, ref string) error {
	if msgID == 0 || ref == "" {
		return nil
	}
	now := time.Now().UnixNano()
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO telegram_msg_sessions (msg_id, session_ref, created_at) VALUES (?, ?, ?)`,
		msgID, ref, now); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM telegram_msg_sessions WHERE msg_id NOT IN (
			SELECT msg_id FROM telegram_msg_sessions ORDER BY created_at DESC, msg_id DESC LIMIT ?
		)`, maxTelegramMsgSessions)
	return err
}

// LookupTelegramMsgSession resolves a previously stored Telegram message_id.
func (s *Store) LookupTelegramMsgSession(ctx context.Context, msgID int64) (string, bool) {
	if msgID == 0 {
		return "", false
	}
	var ref string
	err := s.db.QueryRowContext(ctx,
		`SELECT session_ref FROM telegram_msg_sessions WHERE msg_id = ?`, msgID).Scan(&ref)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false
		}
		return "", false
	}
	return ref, ref != ""
}

// RecordTelegramSentFile tracks a file message sent by the Telegram bot so it
// can be auto-deleted after its TTL or cleaned up in bulk with /clean.
func (s *Store) RecordTelegramSentFile(ctx context.Context, msgID int64, kind string, sentAt, deleteAt time.Time) error {
	if msgID == 0 {
		return nil
	}
	if kind == "" {
		kind = "file"
	}
	delUnix := int64(0)
	if !deleteAt.IsZero() {
		delUnix = deleteAt.Unix()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO telegram_sent_files (msg_id, kind, sent_at, delete_at) VALUES (?, ?, ?, ?)`,
		msgID, kind, sentAt.Unix(), delUnix)
	return err
}

// DueTelegramDeletes returns file message IDs whose TTL has expired (and are
// still within Telegram's 48h deleteMessage window). Older expired records are
// pruned automatically.
func (s *Store) DueTelegramDeletes(ctx context.Context, now time.Time) ([]int64, error) {
	cutoff := now.Add(-47*time.Hour - 30*time.Minute).Unix()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM telegram_sent_files WHERE sent_at < ?`, cutoff)
	rows, err := s.db.QueryContext(ctx,
		`SELECT msg_id FROM telegram_sent_files WHERE delete_at > 0 AND delete_at <= ? ORDER BY delete_at ASC`,
		now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// RecentTelegramSentFiles returns tracked file message IDs sent on or after since.
func (s *Store) RecentTelegramSentFiles(ctx context.Context, since time.Time) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT msg_id FROM telegram_sent_files WHERE sent_at >= ? ORDER BY sent_at DESC`,
		since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// DeleteTelegramSentFileRecord removes a tracked file message from SQLite.
func (s *Store) DeleteTelegramSentFileRecord(ctx context.Context, msgID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_sent_files WHERE msg_id = ?`, msgID)
	return err
}
