package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// LiveSession describes a locally running agent process discovered from its
// session state file (currently Claude Code's ~/.claude/sessions/<pid>.json).
type LiveSession struct {
	PID        int    `json:"pid"`
	SessionID  string `json:"sessionId"`
	Status     string `json:"status"`
	Entrypoint string `json:"entrypoint"`
}

// Busy reports whether the process is actively working (any non-idle status
// such as "busy", "shell", "thinking", etc.).
func (s LiveSession) Busy() bool {
	st := strings.TrimSpace(strings.ToLower(s.Status))
	return st != "" && st != "idle"
}

func findLiveSession(agent, sessionID string) (LiveSession, bool) {
	if agent != "claude" || sessionID == "" {
		return LiveSession{}, false
	}
	return findLiveClaudeSession(claudeSessionsDir(), sessionID, pidAlive)
}

func claudeSessionsDir() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

func findLiveClaudeSession(dir, sessionID string, alive func(int) bool) (LiveSession, bool) {
	if dir == "" || sessionID == "" {
		return LiveSession{}, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return LiveSession{}, false
	}
	var best LiveSession
	found := false
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var s LiveSession
		if err := json.Unmarshal(raw, &s); err != nil {
			continue
		}
		if s.SessionID != sessionID || s.PID <= 0 || !alive(s.PID) {
			continue
		}
		if !found || (!best.Busy() && s.Busy()) || (best.Busy() == s.Busy() && best.Entrypoint != "cli" && s.Entrypoint == "cli") {
			best = s
			found = true
		}
	}
	return best, found
}
