package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LiveSession describes a locally running agent process discovered from its
// session state file (Claude Code) or active process table (agy, codex).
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

type procInfo struct {
	PID  int
	Args string
}

func findLiveSession(agent, sessionID string) (LiveSession, bool) {
	if sessionID == "" {
		return LiveSession{}, false
	}
	switch agent {
	case "claude":
		return findLiveClaudeSession(claudeSessionsDir(), sessionID, pidAlive)
	case "agy":
		procs := listProcesses()
		if s, ok := findLiveProcessByArg(procs, "agy", sessionID); ok {
			return s, true
		}
		return findLiveAgyByTranscript(procs, agyStateDir(), sessionID, time.Now())
	case "codex":
		return findLiveProcessByArg(listProcesses(), "codex", sessionID)
	default:
		return LiveSession{}, false
	}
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

func agyStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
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

// findLiveProcessByArg matches a running agent process whose command line
// explicitly carries the session/conversation id (e.g. "agy --conversation <id>"
// or "codex exec resume <id>").
func findLiveProcessByArg(procs []procInfo, agent, sessionID string) (LiveSession, bool) {
	if agent == "" || sessionID == "" {
		return LiveSession{}, false
	}
	for _, p := range procs {
		if p.PID <= 0 || !strings.Contains(p.Args, sessionID) {
			continue
		}
		if matchesAgentCmd(p.Args, agent) {
			return LiveSession{PID: p.PID, SessionID: sessionID, Status: "busy", Entrypoint: "cli"}, true
		}
	}
	return LiveSession{}, false
}

// findLiveAgyByTranscript detects an interactive agy session (started without
// --conversation on its argv) when an agy process is running and this
// conversation's transcript was written within the last 30 seconds.
func findLiveAgyByTranscript(procs []procInfo, agyDir, sessionID string, now time.Time) (LiveSession, bool) {
	if agyDir == "" || sessionID == "" {
		return LiveSession{}, false
	}
	agyPID := 0
	for _, p := range procs {
		if p.PID > 0 && matchesAgentCmd(p.Args, "agy") {
			agyPID = p.PID
			break
		}
	}
	if agyPID == 0 {
		return LiveSession{}, false
	}
	candidates := []string{
		filepath.Join(agyDir, "brain", sessionID, ".system_generated", "logs", "transcript.jsonl"),
		filepath.Join(agyDir, "conversations", sessionID+".pb"),
	}
	for _, path := range candidates {
		if fi, err := os.Stat(path); err == nil && now.Sub(fi.ModTime()) <= 30*time.Second {
			return LiveSession{PID: agyPID, SessionID: sessionID, Status: "busy", Entrypoint: "cli"}, true
		}
	}
	return LiveSession{}, false
}

func matchesAgentCmd(args, agent string) bool {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return false
	}
	bin := filepath.Base(fields[0])
	if bin == agent {
		return true
	}
	// Wrapped invocation (e.g. node /path/to/codex ...).
	if len(fields) > 1 && filepath.Base(fields[1]) == agent {
		return true
	}
	return false
}
