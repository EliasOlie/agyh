package bridge

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindLiveClaudeSession(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Dead PID should be ignored even when busy.
	write("100.json", `{"pid":100,"sessionId":"sess-1","status":"busy","entrypoint":"cli"}`)
	// Idle live PID.
	write("200.json", `{"pid":200,"sessionId":"sess-1","status":"idle","entrypoint":"cli"}`)
	// Busy (shell) live PID should win over idle.
	write("300.json", `{"pid":300,"sessionId":"sess-1","status":"shell","entrypoint":"cli"}`)
	// Different session.
	write("400.json", `{"pid":400,"sessionId":"sess-2","status":"idle","entrypoint":"cli"}`)

	alive := func(pid int) bool { return pid >= 200 }

	s, ok := findLiveClaudeSession(dir, "sess-1", alive)
	if !ok || s.PID != 300 || !s.Busy() {
		t.Fatalf("sess-1: got (%+v, %v), want PID 300 busy", s, ok)
	}
	s2, ok := findLiveClaudeSession(dir, "sess-2", alive)
	if !ok || s2.PID != 400 || s2.Busy() {
		t.Fatalf("sess-2: got (%+v, %v), want PID 400 idle", s2, ok)
	}
	if _, ok := findLiveClaudeSession(dir, "sess-missing", alive); ok {
		t.Fatal("missing session must not match")
	}
}

func TestFollowupQueueHTTP(t *testing.T) {
	b, _, _, cfg := newBridge(t, 5)
	srv := httptest.NewServer(b.Handler())
	defer srv.Close()
	cfg.Bridge.Addr = strings.TrimPrefix(srv.URL, "http://")

	b.EnqueueFollowup("claude", "abc123", "Voz 1 ok")
	b.EnqueueFollowup("claude", "abc123", "Pode renderizar")

	client := NewClient(cfg)
	got, err := client.PopFollowup(context.Background(), "claude", "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Voz 1 ok\n\nPode renderizar" {
		t.Fatalf("PopFollowup = %q", got)
	}
	// Queue is drained after pop.
	got2, err := client.PopFollowup(context.Background(), "claude", "abc123")
	if err != nil || got2 != "" {
		t.Fatalf("second PopFollowup = (%q, %v), want empty", got2, err)
	}
}

func TestFindLiveAgyAndCodexSessions(t *testing.T) {
	procs := []procInfo{
		{PID: 501, Args: "/usr/local/bin/agy --conversation conv-123 -p hello"},
		{PID: 502, Args: "node /usr/bin/codex exec resume codex-999 fix"},
		{PID: 503, Args: "agy --dangerously-skip-permissions"},
	}

	if s, ok := findLiveProcessByArg(procs, "agy", "conv-123"); !ok || s.PID != 501 || !s.Busy() {
		t.Fatalf("agy by arg: got (%+v, %v)", s, ok)
	}
	if s, ok := findLiveProcessByArg(procs, "codex", "codex-999"); !ok || s.PID != 502 || !s.Busy() {
		t.Fatalf("codex by arg: got (%+v, %v)", s, ok)
	}
	if _, ok := findLiveProcessByArg(procs, "codex", "conv-123"); ok {
		t.Fatal("codex must not match an agy process")
	}

	// Interactive agy detected by recently modified transcript.
	agyDir := t.TempDir()
	trPath := filepath.Join(agyDir, "brain", "conv-live", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(trPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if s, ok := findLiveAgyByTranscript(procs, agyDir, "conv-live", now); !ok || !s.Busy() {
		t.Fatalf("agy by fresh transcript: got (%+v, %v)", s, ok)
	}
	if _, ok := findLiveAgyByTranscript(procs, agyDir, "conv-live", now.Add(2*time.Minute)); ok {
		t.Fatal("stale transcript must not be treated as live")
	}
}
