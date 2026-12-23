package bridge

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
