package store

import (
	"context"
	"database/sql"
	"time"
)

// Followup is a phone message waiting for a busy session on this machine.
type Followup struct {
	Agent, SessionID, Prompt string
	CreatedAt                time.Time
}

func (s *Store) AddFollowup(ctx context.Context, f Followup) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO followups (agent, session, prompt, created_at) VALUES (?, ?, ?, ?)`,
		f.Agent, f.SessionID, f.Prompt, f.CreatedAt.Unix())
	return err
}

// Followups lists what is waiting, oldest first.
func (s *Store) Followups(ctx context.Context) ([]Followup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, session, prompt, created_at FROM followups ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return scanFollowups(rows)
}

func scanFollowups(rows *sql.Rows) ([]Followup, error) {
	defer rows.Close()
	var out []Followup
	for rows.Next() {
		var f Followup
		var at int64
		if err := rows.Scan(&f.Agent, &f.SessionID, &f.Prompt, &at); err != nil {
			return nil, err
		}
		f.CreatedAt = fromUnix(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// TakeFollowups removes and returns what waits for one session. Whoever takes
// a message delivers it: two callers never get the same one.
func (s *Store) TakeFollowups(ctx context.Context, agent, sessionID string) ([]Followup, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT agent, session, prompt, created_at FROM followups
		WHERE agent = ? AND session = ? ORDER BY id`, agent, sessionID)
	if err != nil {
		return nil, err
	}
	out, err := scanFollowups(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM followups WHERE agent = ? AND session = ?`, agent, sessionID); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}
