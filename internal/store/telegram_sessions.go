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
