package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/EliasOlie/agyh/internal/model"
)

// RememberPrompt records the first message of a session you are starting with
// agyh, so a headless run is not taken for one started by a program.
func (s *Store) RememberPrompt(ctx context.Context, agent, prompt string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO own_prompts (agent, hash) VALUES (?, ?)`, agent, promptHash(prompt))
	return err
}

func promptHash(prompt string) string {
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(prompt), " ")))
	return hex.EncodeToString(sum[:])
}

func (w *sessionWriter) startedByYou(ctx context.Context, agent string, msgs []model.Message) (bool, error) {
	for _, m := range msgs {
		if m.Role == "user" {
			var n int
			err := w.ownPrompt.QueryRowContext(ctx, agent, promptHash(m.Text)).Scan(&n)
			return n > 0, err
		}
	}
	return false, nil
}
